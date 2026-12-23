package valkey

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/valkey-io/valkey-go"
)

// ErrClosed is returned by every operation attempted after Close.
var ErrClosed = errors.New("valkey: storage is closed")

// Storage interface that is implemented by storage providers
type Storage struct {
	db        valkey.Client
	ownsDB    bool
	closeOnce sync.Once

	closed   atomic.Bool
	cacheTTL time.Duration
}

// NewFromConnection builds a Storage on an existing client, which stays the caller's to close,
// using context.Background() for the optional reset.
func NewFromConnection(conn valkey.Client, config ...Config) *Storage {
	return NewFromConnectionWithContext(context.Background(), conn, config...)
}

// NewFromConnectionWithContext builds a Storage on an existing client, which stays the caller's to
// close, using ctx for the optional reset. Only CacheTTL and Reset are read from the config; the
// connection settings come from the client, and nothing touches the network unless Reset is set.
// Reset empties the whole logical database the client points at, not just this storage's keys.
func NewFromConnectionWithContext(ctx context.Context, conn valkey.Client, config ...Config) *Storage {
	if conn == nil {
		panic("valkey: nil client")
	}

	return newStorage(ctx, conn, false, configDefault(config...))
}

// newStorage runs the optional reset and builds the store; db is released on failure only when this
// driver opened it.
func newStorage(ctx context.Context, db valkey.Client, ownsDB bool, cfg Config) *Storage {
	store := &Storage{
		db:       db,
		ownsDB:   ownsDB,
		cacheTTL: cfg.CacheTTL,
	}

	// Reset through the storage's own method rather than a second copy of the flush.
	if cfg.Reset {
		if err := store.ResetWithContext(ctx); err != nil {
			if ownsDB {
				db.Close()
			}
			panic(err)
		}
	}

	return store
}

// New creates a new valkey storage using context.Background() for initialization.
func New(config ...Config) *Storage {
	return NewWithContext(context.Background(), config...)
}

// NewWithContext creates a new valkey storage, using ctx for the initialization
// operations (connection test and optional reset).
func NewWithContext(ctx context.Context, config ...Config) *Storage {
	// Set default config
	cfg := configDefault(config...)

	// Create new valkey client
	var db valkey.Client

	// Parse the URL and update config values accordingly
	if cfg.URL != "" {
		// This will panic if parsing URL fails
		options := valkey.MustParseURL(cfg.URL)

		// Update the config values with the parsed URL values
		cfg.InitAddress = options.InitAddress
		cfg.Username = options.Username
		cfg.Password = options.Password
		cfg.SelectDB = options.SelectDB

		// Update ClientName if returned
		if cfg.ClientName == "" && options.ClientName != "" {
			cfg.ClientName = options.ClientName
		}

		// Update TLSConfig if returned
		if cfg.TLSConfig == nil && options.TLSConfig != nil {
			cfg.TLSConfig = options.TLSConfig
		}
	}

	// Update config values accordingly and start new Client
	db, err := valkey.NewClient(valkey.ClientOption{
		Username:            cfg.Username,
		Password:            cfg.Password,
		ClientName:          cfg.ClientName,
		SelectDB:            cfg.SelectDB,
		InitAddress:         cfg.InitAddress,
		TLSConfig:           cfg.TLSConfig,
		CacheSizeEachConn:   cfg.CacheSizeEachConn,
		RingScaleEachConn:   cfg.RingScaleEachConn,
		ReadBufferEachConn:  cfg.ReadBufferEachConn,
		WriteBufferEachConn: cfg.WriteBufferEachConn,
		BlockingPoolSize:    cfg.BlockingPoolSize,
		PipelineMultiplex:   cfg.PipelineMultiplex,
		DisableRetry:        cfg.DisableRetry,
		DisableCache:        cfg.DisableCache,
		AlwaysPipelining:    cfg.AlwaysPipelining,
	})
	if err != nil {
		panic(err)
	}

	// Test connection
	if err := db.Do(ctx, db.B().Ping().Build()).Error(); err != nil {
		db.Close()
		panic(err)
	}

	return newStorage(ctx, db, true, cfg)
}

// GetWithContext gets value by key with context
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}
	if len(key) <= 0 {
		return nil, nil
	}
	// Copy key when the client can still read it after the call returns: client-side caching
	// keeps it, and a command still queued when ctx ends is written later, by which time Fiber's
	// pooled buffers may be reused. A context that cannot end makes Do wait until the command is
	// answered or its connection is closed.
	if s.cacheTTL > 0 || ctx.Done() != nil {
		key = strings.Clone(key)
	}
	var res valkey.ValkeyResult
	if s.cacheTTL > 0 {
		res = s.db.DoCache(ctx, s.db.B().Get().Key(key).Cache(), s.cacheTTL)
	} else {
		res = s.db.Do(ctx, s.db.B().Get().Key(key).Build())
	}
	val, err := res.AsBytes()
	if err != nil && valkey.IsValkeyNil(err) {
		return nil, nil
	}
	if s.cacheTTL > 0 {
		// The cached reply backs every later Get of the key, so callers get a copy.
		val = bytes.Clone(val)
	}
	return val, err
}

// Get gets value by key
func (s *Storage) Get(key string) ([]byte, error) {
	return s.GetWithContext(context.Background(), key)
}

// SetWithContext sets key with value and expiration with context
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	if s.closed.Load() {
		return ErrClosed
	}
	if len(key) <= 0 || len(val) <= 0 {
		return nil
	}
	// Copy key and val: when the connection breaks or ctx ends, the client can still be reading the command after
	// Do returned, and the caller's buffers may be reused by that time.
	buf := setBuffers.Get().(*[]byte)
	data := slices.Grow((*buf)[:0], len(key)+len(val))
	data = append(append(data, key...), val...)
	args := valkey.BinaryString(data)

	cmd := s.db.B().Set().Key(args[:len(key)]).Value(args[len(key):])
	var err error
	if exp <= 0 {
		err = s.db.Do(ctx, cmd.Build()).Error()
	} else {
		err = s.db.Do(ctx, cmd.PxMilliseconds(expirationMilliseconds(exp)).Build()).Error()
	}

	// A command the server confirmed is not read again, except by a client of the caller's that keeps its commands.
	if err == nil && s.ownsDB && cap(data) <= maxPooledBuffer {
		*buf = data
		setBuffers.Put(buf)
	}
	return err
}

// maxPooledBuffer is the largest buffer Set keeps for the next call, so one large value does not stay in memory.
const maxPooledBuffer = 64 << 10

// setBuffers holds the buffers Set copies its key and value to.
var setBuffers = sync.Pool{New: func() any { return new([]byte) }}

// expirationMilliseconds converts exp for PX: EX truncates to seconds, and a Duration round trip overflowed int64.
func expirationMilliseconds(exp time.Duration) int64 {
	ms := int64(exp / time.Millisecond)
	if exp%time.Millisecond != 0 {
		ms++
	}
	return ms
}

// Set sets key with value and expiration
func (s *Storage) Set(key string, val []byte, exp time.Duration) error {
	return s.SetWithContext(context.Background(), key, val, exp)
}

// DeleteWithContext deletes key by key with context
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error {
	if s.closed.Load() {
		return ErrClosed
	}
	if len(key) <= 0 {
		return nil
	}
	// Copy key when ctx can end, as in GetWithContext.
	if ctx.Done() != nil {
		key = strings.Clone(key)
	}
	return s.db.Do(ctx, s.db.B().Del().Key(key).Build()).Error()
}

// Delete deletes key by key
func (s *Storage) Delete(key string) error {
	return s.DeleteWithContext(context.Background(), key)
}

// errIncrementExpiration is returned by IncrementWithContext for an expiration that is not positive.
var errIncrementExpiration = errors.New("valkey: increment needs a positive expiration")

// incrementLua adds ARGV[1] to the counter under KEYS[1] atomically. It creates a
// counter, or replaces a key without an expiry, with one SET that also sets the
// expiry ARGV[2] (ms), so a counter never exists without one; it creates none for
// a delta below 1. A credit, a delta below 0, applies only while the counter has
// at most ARGV[2] left and stays at 0 or above. It returns the count, read back as
// a string so it stays exact, and the milliseconds left. Apart from that SET, it
// is the script of the redis driver.
const incrementLua = `
local ttl = redis.call('PTTL', KEYS[1])
local delta = tonumber(ARGV[1])
if ttl < 0 then
  if delta < 1 then
    return {0, 0}
  end
  redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
  return {ARGV[1], tonumber(ARGV[2])}
end
if delta < 0 then
  -- The floor compares decimal text, which stays exact where a Lua number would round.
  local count = redis.call('GET', KEYS[1])
  local n = string.sub(ARGV[1], 2)
  if ttl > tonumber(ARGV[2]) or string.sub(count, 1, 1) == '-' or #count < #n or (#count == #n and count < n) then
    return {count, ttl}
  end
end
redis.call('INCRBY', KEYS[1], ARGV[1])
return {redis.call('GET', KEYS[1]), ttl}
`

// incrementScript sends EVAL with the script each time. It is not retryable, so the client sends it once:
// a reply lost on the way back is an error rather than a second run. It hashes nothing on the client,
// where NewLuaScript would hash it with SHA-1 when the package loads, which panics under
// GODEBUG=fips140=only, and it needs neither EVALSHA nor SCRIPT LOAD permission.
var incrementScript = valkey.NewLuaScriptNoSha(incrementLua)

// IncrementWithContext atomically adds delta to the counter under key and returns
// the new count and the time left until it expires (fiber.IncrementStorage). A
// missing counter starts at delta and expires after exp, which must be positive;
// a delta below 1 never starts one. A credit, a delta below 0, applies only to a
// counter with at most exp left, in whole milliseconds rounded up, whose count
// stays at 0 or above. The script is never retried, whatever DisableRetry says:
// when its reply is lost, the call returns an error and the increment may or may
// not have been applied, but never more than once. The exception is a client
// passed to NewFromConnection or NewFromConnectionWithContext with ConnLifetime
// set: when its connection expires before a slow reply arrives, it sends the
// script again. An empty key is ignored.
func (s *Storage) IncrementWithContext(ctx context.Context, key string, delta int64, exp time.Duration) (int64, time.Duration, error) {
	if s.closed.Load() {
		return 0, 0, ErrClosed
	}
	if len(key) == 0 {
		return 0, 0, nil
	}
	if exp <= 0 {
		return 0, 0, errIncrementExpiration
	}
	// Copy key when ctx can end, as in GetWithContext.
	if ctx.Done() != nil {
		key = strings.Clone(key)
	}
	// Rounded up, so a credit's bound never falls below the PTTL it is compared with.
	args := []string{strconv.FormatInt(delta, 10), strconv.FormatInt(expirationMilliseconds(exp), 10)}
	res, err := incrementScript.Exec(ctx, s.db, []string{key}, args).AsIntSlice()
	if err != nil {
		return 0, 0, err
	}
	if len(res) != 2 {
		return 0, 0, fmt.Errorf("valkey: unexpected increment reply %v", res)
	}
	// A counter given its expiry outside this driver can outlive the longest Duration: report that one.
	ttl := time.Duration(math.MaxInt64)
	if res[1] <= math.MaxInt64/int64(time.Millisecond) {
		ttl = time.Duration(res[1]) * time.Millisecond
	}
	return res[0], ttl, nil
}

// ResetWithContext resets all keys with context
func (s *Storage) ResetWithContext(ctx context.Context) error {
	if s.closed.Load() {
		return ErrClosed
	}
	// FLUSHDB carries no key, so in cluster mode it reaches whichever node the client picks and
	// leaves the other primaries holding their entries. Nodes() is the client's own view of the
	// cluster; for a standalone or sentinel client it is the single node, so this is one call.
	for _, node := range s.db.Nodes() {
		if err := node.Do(ctx, node.B().Flushdb().Build()).Error(); err != nil {
			return err
		}
	}

	return nil
}

// Reset resets all keys
func (s *Storage) Reset() error {
	return s.ResetWithContext(context.Background())
}

// Close the storage, and the client unless it came from NewFromConnection. Safe to call more than once; the client is closed on the first call only.
func (s *Storage) Close() error {
	s.closeOnce.Do(func() {
		s.closed.Store(true)

		if s.ownsDB {
			s.db.Close()
		}
	})
	return nil
}

// Return database client
func (s *Storage) Conn() valkey.Client {
	return s.db
}

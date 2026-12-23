package redis

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

// ErrClosed is returned by every operation attempted after Close.
var ErrClosed = errors.New("redis: storage is closed")

// Storage interface that is implemented by storage providers
type Storage struct {
	db      redis.UniversalClient
	ownsDB  bool
	closeMu sync.Mutex
	closed  atomic.Bool
}

// NewFromConnection builds a Storage on an existing client, which stays the caller's to close,
// using context.Background() for the initialization operations.
func NewFromConnection(conn redis.UniversalClient, config ...Config) *Storage {
	return NewFromConnectionWithContext(context.Background(), conn, config...)
}

// NewFromConnectionWithContext builds a Storage on an existing client, which stays the caller's
// to close, using ctx for the initialization operations (optional reset). Only Reset is read
// from the config; the connection settings come from the client. Reset flushes every database
// the client's nodes hold, not just this storage's keys.
func NewFromConnectionWithContext(ctx context.Context, conn redis.UniversalClient, config ...Config) *Storage {
	// The handle is an interface, so a nil *redis.Client arrives as a non-nil interface holding a
	// nil pointer; the kind check keeps non-pointer implementations of the interface working.
	if conn == nil {
		panic("redis: nil client")
	}
	if v := reflect.ValueOf(conn); v.Kind() == reflect.Pointer && v.IsNil() {
		panic("redis: nil client")
	}

	store := &Storage{
		db: conn,
	}

	// Reset through the storage's own method rather than a second copy of the flush.
	if cfg := configDefault(config...); cfg.Reset {
		if err := store.ResetWithContext(ctx); err != nil {
			panic(err)
		}
	}

	return store
}

// New creates a new Redis storage instance using context.Background() for initialization.
func New(config ...Config) *Storage {
	return NewWithContext(context.Background(), config...)
}

// NewWithContext creates a new Redis storage instance, using ctx for the
// initialization operations (connection test and optional reset).
func NewWithContext(ctx context.Context, config ...Config) *Storage {
	// Set default config
	cfg := configDefault(config...)

	// Create new redis universal client
	var db redis.UniversalClient

	// Parse the URL and update config values accordingly
	if cfg.URL != "" {
		options, err := redis.ParseURL(cfg.URL)
		if err != nil {
			panic(err)
		}

		// Update the config values with the parsed URL values
		cfg.Username = options.Username
		cfg.Password = options.Password
		cfg.Database = options.DB
		cfg.Addrs = []string{options.Addr}

		// If cfg.TLSConfig is not provided, and options returns one, use it.
		if cfg.TLSConfig == nil && options.TLSConfig != nil {
			cfg.TLSConfig = options.TLSConfig
		}
	} else if len(cfg.Addrs) == 0 {
		// Fallback to Host and Port values if Addrs is empty
		cfg.Addrs = []string{fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)}
	}

	// Create Universal Client
	opts := &redis.UniversalOptions{
		Addrs:            cfg.Addrs,
		MasterName:       cfg.MasterName,
		ClientName:       cfg.ClientName,
		SentinelUsername: cfg.SentinelUsername,
		SentinelPassword: cfg.SentinelPassword,
		DB:               cfg.Database,
		Username:         cfg.Username,
		Password:         cfg.Password,
		TLSConfig:        cfg.TLSConfig,
		PoolSize:         cfg.PoolSize,
		IsClusterMode:    cfg.IsClusterMode,
	}

	// go-redis drops DB when it builds a plain cluster client, so the storage would end up in database 0
	// without a word. Select it on every connection instead, as go-redis does for its sentinel-backed
	// cluster client: the server then either has that database or refuses it.
	if cfg.Database != 0 && cfg.MasterName == "" && (len(cfg.Addrs) > 1 || cfg.IsClusterMode) {
		database := cfg.Database
		opts.OnConnect = func(ctx context.Context, cn *redis.Conn) error {
			return cn.Select(ctx, database).Err()
		}
	}

	db = redis.NewUniversalClient(opts)

	closeOwned := func() { _ = db.Close() }

	if !cfg.SkipConnectionCheck {
		if err := db.Ping(ctx).Err(); err != nil {
			closeOwned()
			panic(err)
		}
	}

	// Reset is skipped alongside the connection check, which exists so New makes no network call, but logged rather than dropped in silence.
	switch {
	case cfg.Reset && cfg.SkipConnectionCheck:
		log.Println("redis: Reset skipped because SkipConnectionCheck is set; call Reset() once the storage is up to clear the database")
	case cfg.Reset:
		err := forEachNode(ctx, db, func(ctx context.Context, node redis.Cmdable) error {
			return node.FlushDB(ctx).Err()
		})
		if err != nil {
			closeOwned()
			panic(err)
		}
	}

	// Create new store
	return &Storage{
		db:     db,
		ownsDB: true,
	}
}

// GetWithContext retrieves the value associated with the given key using the provided context.
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}
	if len(key) <= 0 {
		return nil, nil
	}
	val, err := s.db.Get(ctx, key).Bytes()
	if err == redis.Nil {
		return nil, nil
	}
	return val, err
}

// Get value by key
func (s *Storage) Get(key string) ([]byte, error) {
	return s.GetWithContext(context.Background(), key)
}

// SetWithContext key with value with context
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	if s.closed.Load() {
		return ErrClosed
	}
	if len(key) <= 0 || len(val) <= 0 {
		return nil
	}
	// go-redis reads a negative expiration as KeepTTL, carrying the previous one over instead of clearing it.
	if exp < 0 {
		exp = 0
	}
	return s.db.Set(ctx, key, val, exp).Err()
}

// Set key with value
func (s *Storage) Set(key string, val []byte, exp time.Duration) error {
	return s.SetWithContext(context.Background(), key, val, exp)
}

// DeleteWithContext key by key with context
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error {
	if s.closed.Load() {
		return ErrClosed
	}
	if len(key) <= 0 {
		return nil
	}
	return s.db.Del(ctx, key).Err()
}

// Delete key by key
func (s *Storage) Delete(key string) error {
	return s.DeleteWithContext(context.Background(), key)
}

// errIncrementExpiration is returned by IncrementWithContext for an expiration that is not positive.
var errIncrementExpiration = errors.New("redis: increment needs a positive expiration")

// incrementLua adds ARGV[1] to the counter under KEYS[1] atomically. It creates a
// counter, or replaces a key without an expiry, with one SET that also sets the
// expiry ARGV[2] (ms), so a counter never exists without one; it creates none for
// a delta below 1. A credit, a delta below 0, applies only while the counter has
// at most ARGV[2] left and stays at 0 or above. It returns the count, read back as
// a string so it stays exact, and the milliseconds left. It goes out with EVAL each
// time: redis.NewScript would hash it when the package loads, which panics under
// GODEBUG=fips140=only.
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

// IncrementWithContext atomically adds delta to the counter under key and returns
// the new count and the time left until it expires (fiber.IncrementStorage). A
// missing counter starts at delta and expires after exp, which must be positive;
// a delta below 1 never starts one. A credit, a delta below 0, applies only to a
// counter with at most exp left, in whole milliseconds rounded up, whose count
// stays at 0 or above. go-redis retries a command whose reply is lost
// (MaxRetries, 3 by default), so such a credit can run again and give back more
// than one hit. An empty key is ignored.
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
	// Rounded up, so a credit's bound never falls below the PTTL it is compared with.
	ms := exp.Milliseconds()
	if exp%time.Millisecond != 0 {
		ms++
	}
	res, err := s.db.Eval(ctx, incrementLua, []string{key}, delta, ms).Int64Slice()
	if err != nil {
		return 0, 0, err
	}
	if len(res) != 2 {
		return 0, 0, fmt.Errorf("redis: unexpected increment reply %v", res)
	}
	// The milliseconds left can exceed the longest Duration: after the round-up above, or when the key got its
	// expiry outside this driver. Report the longest Duration then.
	ttl := time.Duration(math.MaxInt64)
	if res[1] <= math.MaxInt64/int64(time.Millisecond) {
		ttl = time.Duration(res[1]) * time.Millisecond
	}
	return res[0], ttl, nil
}

// ResetWithContext all keys with context
func (s *Storage) ResetWithContext(ctx context.Context) error {
	if s.closed.Load() {
		return ErrClosed
	}

	return s.forEachNode(ctx, func(ctx context.Context, node redis.Cmdable) error {
		return node.FlushDB(ctx).Err()
	})
}

// Reset all keys
func (s *Storage) Reset() error {
	return s.ResetWithContext(context.Background())
}

// Close the database unless the client came from NewFromConnection; later operations report ErrClosed either way.
func (s *Storage) Close() error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()

	if s.closed.Load() {
		return nil
	}

	// A borrowed client is not ours to close, but the storage still is.
	if !s.ownsDB {
		s.closed.Store(true)
		return nil
	}

	// Latched even on failure: the client's pools are already closed, so leaving the storage open would let later operations reach them instead of reporting ErrClosed.
	err := s.db.Close()
	s.closed.Store(true)

	return err
}

// Return database client
func (s *Storage) Conn() redis.UniversalClient {
	return s.db
}

// Return all the keys
func (s *Storage) Keys() ([][]byte, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}

	var (
		mu   sync.Mutex
		keys [][]byte
	)

	err := s.forEachNode(context.Background(), func(ctx context.Context, node redis.Cmdable) error {
		nodeKeys, err := scanKeys(ctx, node)
		if err != nil {
			return err
		}

		mu.Lock()
		defer mu.Unlock()
		keys = append(keys, nodeKeys...)

		return nil
	})
	if err != nil {
		return nil, err
	}

	if len(keys) == 0 {
		return nil, nil
	}

	return keys, nil
}

func (s *Storage) forEachNode(ctx context.Context, fn func(context.Context, redis.Cmdable) error) error {
	return forEachNode(ctx, s.db, fn)
}

// forEachNode runs fn against every master, since a cluster client scans one keyspace and sends a keyless command such as FLUSHDB to a single shard.
func forEachNode(ctx context.Context, db redis.UniversalClient, fn func(context.Context, redis.Cmdable) error) error {
	if cluster, ok := db.(*redis.ClusterClient); ok {
		return cluster.ForEachMaster(ctx, func(ctx context.Context, shard *redis.Client) error {
			return fn(ctx, shard)
		})
	}

	return fn(ctx, db)
}

// scanCount is how many keys the server looks at per SCAN. Each one is a round trip, so its default of 10 makes
// listing slow, while other clients wait for as long as one SCAN runs, which is well below a millisecond for this many.
const scanCount = 1000

// scanKeys walks one node's keyspace.
func scanKeys(ctx context.Context, client redis.Cmdable) ([][]byte, error) {
	var (
		keys   [][]byte
		cursor uint64
		err    error
	)

	for {
		var batch []string

		if batch, cursor, err = client.Scan(ctx, cursor, "*", scanCount).Result(); err != nil {
			return nil, err
		}

		for _, key := range batch {
			keys = append(keys, []byte(key))
		}

		if cursor == 0 {
			return keys, nil
		}
	}
}

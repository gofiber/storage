package memcache

import (
	"context"
	"math"
	"strings"
	"sync"
	"time"

	mc "github.com/bradfitz/gomemcache/memcache"
)

// Storage interface that is implemented by storage providers
type Storage struct {
	db    *mc.Client
	items *sync.Pool
	// slots holds one token per operation in flight, see New; nil puts no bound on a borrowed client.
	slots chan struct{}
}

// New creates a new storage
func New(config ...Config) *Storage {
	// Set default config
	cfg := configDefault(config...)

	// Split comma separated servers into slice
	serverList := strings.Split(strings.TrimSpace(cfg.Servers), ",")

	// Create db
	db := mc.New(serverList...)

	// Set options
	db.Timeout = cfg.timeout
	db.MaxIdleConns = cfg.MaxIdleConns

	// Ping database to ensure a connection has been made
	if err := db.Ping(); err != nil {
		panic(err)
	}

	// The client dials whenever no connection is idle and closes every connection that does not
	// fit back into its idle pool. More operations in flight than that pool holds would therefore
	// cost a dial and a close each, and every closed connection keeps its local port in TIME_WAIT,
	// until none is left to dial from. So the storage never has more in flight than the pool holds.
	return newStorage(db, cfg, cfg.MaxIdleConns)
}

// NewFromConnection builds a Storage on an existing client, which stays the caller's to manage.
// Only Reset is read from the config; connection settings stay with the caller's client. Reset
// flushes every entry on the servers the client points at, not just this storage's keys.
func NewFromConnection(db *mc.Client, config ...Config) *Storage {
	if db == nil {
		panic("memcache: nil client")
	}

	// The client's pool is the caller's to size, so its operations are not bounded here: a client left
	// at gomemcache's default of 2 idle connections would otherwise be limited to two at a time.
	return newStorage(db, configDefault(config...), 0)
}

// newStorage builds the storage; maxInFlight bounds its operations in flight, none if it is not positive.
func newStorage(db *mc.Client, cfg Config, maxInFlight int) *Storage {
	var slots chan struct{}
	if maxInFlight > 0 {
		slots = make(chan struct{}, maxInFlight)
	}

	store := &Storage{
		db: db,
		items: &sync.Pool{
			New: func() any {
				return new(mc.Item)
			},
		},
		slots: slots,
	}

	// Reset through the storage's own method rather than a second copy of the flush.
	if cfg.Reset {
		if err := store.Reset(); err != nil {
			panic(err)
		}
	}

	return store
}

// Get value by key
func (s *Storage) Get(key string) ([]byte, error) {
	return s.GetWithContext(context.Background(), key)
}

// GetWithContext gets value by key, aborting if ctx is done before the operation starts.
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(key) <= 0 {
		return nil, nil
	}
	if err := s.acquireSlot(ctx); err != nil {
		return nil, err
	}
	defer s.releaseSlot()

	item, err := s.db.Get(key)
	if err == mc.ErrCacheMiss {
		return nil, nil
	} else if err != nil {
		return nil, err
	}

	return item.Value, nil
}

// Set key with value
func (s *Storage) Set(key string, val []byte, exp time.Duration) error {
	return s.SetWithContext(context.Background(), key, val, exp)
}

// SetWithContext sets key with value, aborting if ctx is done before the operation starts.
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(key) <= 0 || len(val) <= 0 {
		return nil
	}
	if err := s.acquireSlot(ctx); err != nil {
		return err
	}
	defer s.releaseSlot()

	item := s.acquireItem()
	item.Key = key
	item.Value = val
	item.Expiration = expiration(exp)

	err := s.db.Set(item)

	s.releaseItem(item)

	return err
}

// memcachedRelativeExpirationLimit is memcached's 30 day cutoff, above which a value is an absolute stamp.
const memcachedRelativeExpirationLimit = 60 * 60 * 24 * 30

// expiration converts exp to what memcached expects: 0, rounded seconds below the limit, or a clamped Unix stamp above it.
func expiration(exp time.Duration) int32 {
	if exp <= 0 {
		return 0
	}

	secs := int64(exp / time.Second)
	if exp%time.Second != 0 {
		// Round up, since truncating would turn a sub-second expiration into no expiration at all.
		secs++
	}

	if secs > memcachedRelativeExpirationLimit {
		// Derive the stamp from the rounded seconds, not from exp, so the round-up is not undone.
		// The field is 32 bit, so MaxInt32 is the furthest future memcached can express.
		unix := time.Now().Unix() + secs
		return int32(min(unix, math.MaxInt32)) //nolint:gosec // clamped to the int32 range above
	}

	return int32(secs)
}

// Delete key by key
func (s *Storage) Delete(key string) error {
	return s.DeleteWithContext(context.Background(), key)
}

// DeleteWithContext deletes key by key, aborting if ctx is done before the operation starts.
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(key) <= 0 {
		return nil
	}
	if err := s.acquireSlot(ctx); err != nil {
		return err
	}
	defer s.releaseSlot()

	err := s.db.Delete(key)
	if err == mc.ErrCacheMiss {
		return nil
	}
	return err
}

// Reset all keys
func (s *Storage) Reset() error {
	return s.ResetWithContext(context.Background())
}

// ResetWithContext resets all keys, aborting if ctx is done before the operation starts.
func (s *Storage) ResetWithContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.acquireSlot(ctx); err != nil {
		return err
	}
	defer s.releaseSlot()

	return s.db.DeleteAll()
}

// Close the database
func (s *Storage) Close() error {
	return nil
}

// acquireSlot waits until the storage may start another operation, or until ctx is done.
func (s *Storage) acquireSlot(ctx context.Context) error {
	if s.slots == nil {
		return nil
	}
	select {
	case s.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// releaseSlot lets the next waiting operation start.
func (s *Storage) releaseSlot() {
	if s.slots != nil {
		<-s.slots
	}
}

// Acquire item from pool
func (s *Storage) acquireItem() *mc.Item {
	return s.items.Get().(*mc.Item)
}

// Release item back to pool
func (s *Storage) releaseItem(item *mc.Item) {
	if item != nil {
		item.Key = ""
		item.Value = nil
		item.Expiration = 0

		s.items.Put(item)
	}
}

// Return database client
func (s *Storage) Conn() *mc.Client {
	return s.db
}

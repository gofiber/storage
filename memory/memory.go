package memory

import (
	"context"
	"errors"
	"maps"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrClosed is returned after Close: a Set landing afterwards would never be reclaimed.
var ErrClosed = errors.New("memory: storage is closed")

var (
	// errIncrementExpiration is returned by IncrementWithContext for an expiration that is not positive.
	errIncrementExpiration = errors.New("memory: increment needs a positive expiration")
	// errNotCounter is returned by IncrementWithContext for a live value that is not an integer, as Redis does.
	errNotCounter = errors.New("memory: value is not an integer")
	// errCounterOverflow is returned by IncrementWithContext when the sum would leave int64, as Redis does.
	errCounterOverflow = errors.New("memory: increment or decrement would overflow")
)

// Storage interface that is implemented by storage providers
type Storage struct {
	mux        sync.RWMutex
	db         map[string]entry
	gcInterval time.Duration
	done       chan struct{}
	stopped    chan struct{}
	closeOnce  sync.Once

	closed atomic.Bool
}

type entry struct {
	data []byte

	// expiry is the Unix nanosecond the entry expires at, 0 meaning never.
	expiry int64
}

// expired reports whether e is past its expiration. The guard is repeated so the clock is read only for entries that have one.
func (e entry) expired() bool {
	return e.expiry != 0 && e.expiredAt(time.Now().UnixNano())
}

// expiredAt reports whether e is expired as of now in Unix nanoseconds, so sweeps read the clock once.
func (e entry) expiredAt(now int64) bool {
	return e.expiry != 0 && e.expiry <= now
}

// New creates a new memory storage
func New(config ...Config) *Storage {
	// Set default config
	cfg := configDefault(config...)

	// Create storage
	store := &Storage{
		db:         make(map[string]entry),
		gcInterval: cfg.GCInterval,
		done:       make(chan struct{}),
		stopped:    make(chan struct{}),
	}

	// Start garbage collector
	go store.gc()

	return store
}

// Get value by key
func (s *Storage) Get(key string) ([]byte, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}
	if len(key) <= 0 {
		return nil, nil
	}
	s.mux.RLock()
	v, ok := s.db[key]
	s.mux.RUnlock()
	if !ok || v.expired() {
		return nil, nil
	}

	return cloneBytes(v.data), nil
}

// GetWithContext gets value by key, aborting if ctx is already done.
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.Get(key)
}

// Set key with value
func (s *Storage) Set(key string, val []byte, exp time.Duration) error {
	if s.closed.Load() {
		return ErrClosed
	}
	if len(key) <= 0 || len(val) <= 0 {
		return nil
	}

	var expire int64

	// Copy key and value: Fiber's pooled buffers may be reused once the call returns.
	keyCopy := strings.Clone(key)
	valCopy := cloneBytes(val)

	// A negative expiration means none rather than a deadline in the past, as the other drivers read it.
	if exp > 0 {
		// Computed in nanoseconds so a deadline past the year 2262 saturates instead of wrapping negative.
		expire = time.Now().UnixNano()
		if int64(exp) > math.MaxInt64-expire {
			expire = math.MaxInt64
		} else {
			expire += int64(exp)
		}
	}

	e := entry{valCopy, expire}
	s.mux.Lock()
	defer s.mux.Unlock()

	// Re-checked under the lock: the check above can pass just before Close, leaving an entry nothing can reclaim.
	if s.closed.Load() {
		return ErrClosed
	}

	s.db[keyCopy] = e
	return nil
}

// IncrementWithContext atomically adds delta to the counter under key and returns
// the new count and the time left until it expires (fiber.IncrementStorage). A
// missing counter starts at delta and expires after exp, which must be positive;
// a delta below 1 never starts one. A credit, a delta below 0, applies only to a
// counter with at most exp left whose count stays at 0 or above. An empty key is
// ignored.
func (s *Storage) IncrementWithContext(ctx context.Context, key string, delta int64, exp time.Duration) (int64, time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if s.closed.Load() {
		return 0, 0, ErrClosed
	}
	if len(key) == 0 {
		return 0, 0, nil
	}
	if exp <= 0 {
		return 0, 0, errIncrementExpiration
	}

	s.mux.Lock()
	defer s.mux.Unlock()
	if s.closed.Load() {
		return 0, 0, ErrClosed
	}

	now := time.Now().UnixNano()
	// Only a live entry with an expiry is a counter; one without an expiry is replaced, as in Redis.
	if e, ok := s.db[key]; ok && e.expiry != 0 && !e.expiredAt(now) {
		count, err := strconv.ParseInt(string(e.data), 10, 64)
		if err != nil {
			return 0, 0, errNotCounter
		}
		left := time.Duration(e.expiry - now)
		// A credit that arrives after its window ended finds the next window's counter, with more time left.
		// count is checked first, so count+delta cannot overflow.
		if delta < 0 && (left > exp || count < 0 || count+delta < 0) {
			return count, left, nil
		}
		// Checked before adding, so an overflow leaves the count and its deadline as they were.
		if delta > 0 && count > math.MaxInt64-delta {
			return 0, 0, errCounterOverflow
		}
		count += delta
		// A string key is stored anew on assignment, so it is cloned as Set clones it.
		s.db[strings.Clone(key)] = entry{strconv.AppendInt(nil, count, 10), e.expiry}
		return count, left, nil
	}
	if delta < 1 {
		return 0, 0, nil
	}

	expiry := now + int64(exp)
	if int64(exp) > math.MaxInt64-now {
		expiry = math.MaxInt64
	}
	s.db[strings.Clone(key)] = entry{strconv.AppendInt(nil, delta, 10), expiry}
	// The lifetime of the stored deadline, which a clamp above may have shortened.
	return delta, time.Duration(expiry - now), nil
}

// SetWithContext sets value by key, aborting if ctx is already done.
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Set(key, val, exp)
}

// Delete key by key
func (s *Storage) Delete(key string) error {
	if len(key) <= 0 {
		return nil
	}
	s.mux.Lock()
	defer s.mux.Unlock()

	if s.closed.Load() {
		return ErrClosed
	}

	delete(s.db, key)
	return nil
}

// DeleteWithContext deletes key, aborting if ctx is already done.
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Delete(key)
}

// Reset all keys
func (s *Storage) Reset() error {
	if s.closed.Load() {
		return ErrClosed
	}
	ndb := make(map[string]entry)
	s.mux.Lock()
	defer s.mux.Unlock()

	if s.closed.Load() {
		return ErrClosed
	}

	s.db = ndb
	return nil
}

// ResetWithContext resets all keys, aborting if ctx is already done.
func (s *Storage) ResetWithContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Reset()
}

// Close the storage. Safe to call more than once; afterwards every operation returns ErrClosed.
func (s *Storage) Close() error {
	s.closeOnce.Do(func() {
		// Held only to publish the flag, so an operation either completes before this or sees the storage closed.
		s.mux.Lock()
		s.closed.Store(true)
		s.mux.Unlock()

		// Released before waiting: the collector takes the same lock, so holding it would deadlock the handshake.
		close(s.done)
		// Wait for the collector to return so it no longer touches the map.
		<-s.stopped
	})
	return nil
}

func (s *Storage) gc() {
	defer close(s.stopped)

	ticker := time.NewTicker(s.gcInterval)
	defer ticker.Stop()
	var expired []string

	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			now := time.Now().UnixNano()
			expired = expired[:0]
			s.mux.RLock()
			for id, v := range s.db {
				if v.expiredAt(now) {
					expired = append(expired, id)
				}
			}
			s.mux.RUnlock()
			s.mux.Lock()
			for i := range expired {
				if s.db[expired[i]].expiredAt(now) {
					delete(s.db, expired[i])
				}
			}
			s.mux.Unlock()
		}
	}
}

// Conn returns a copy of the stored entries; the live map raced the collector.
func (s *Storage) Conn() map[string]entry {
	s.mux.RLock()
	defer s.mux.RUnlock()

	return maps.Clone(s.db)
}

// Keys returns all the keys
func (s *Storage) Keys() ([][]byte, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}

	s.mux.RLock()
	defer s.mux.RUnlock()

	if len(s.db) == 0 {
		return nil, nil
	}

	now := time.Now().UnixNano()
	keys := make([][]byte, 0, len(s.db))
	for key, v := range s.db {
		if !v.expiredAt(now) {
			keys = append(keys, []byte(key))
		}
	}

	if len(keys) == 0 {
		return nil, nil
	}

	return keys, nil
}

// cloneBytes returns a copy of b sized exactly to it.
//
// bytes.Clone appends to an empty slice, so growslice rounds the capacity up to
// the next size class: a 3-byte value allocates 8. Get and Set are hot enough
// for that rounding, and the extra call, to show up.
func cloneBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	c := make([]byte, len(b))
	copy(c, b)
	return c
}

package memory

import (
	"context"
	"errors"
	"hash/maphash"
	"maps"
	"math"
	"math/bits"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

// ErrClosed is returned after Close: a Set landing afterwards would never be reclaimed.
var ErrClosed = errors.New("memory: storage is closed")

// ErrFull is returned for a new key when the storage already holds Config.MaxEntries entries that have not expired.
var ErrFull = errors.New("memory: storage is full")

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
	// shards split the keys by hash, so operations on different keys seldom wait for the same lock.
	// Their number is a power of two.
	shards     []shard
	seed       maphash.Seed
	gcInterval time.Duration
	done       chan struct{}
	stopped    chan struct{}
	closeOnce  sync.Once

	closed atomic.Bool

	// maxEntries is Config.MaxEntries. Without a limit, entries and the deadlines of the shards are unused.
	maxEntries int64
	// entries counts the entries of all the shards, expired ones included.
	entries atomic.Int64
}

// shardsPerCPU is how many shards New makes for each CPU, up to maxShards in all.
const (
	shardsPerCPU = 4
	maxShards    = 256
)

// shard is a part of the store with a lock of its own.
type shard struct {
	mux sync.RWMutex
	db  map[string]entry

	// deadlines orders the expirations of db, soonest first, so a full storage finds expired entries without a scan.
	deadlines deadlines
	// next is the soonest of deadlines, math.MaxInt64 if there is none, for reading without the lock.
	next atomic.Int64

	// Keeps the locks of two shards off one cache line, which their holders would otherwise contend for.
	_ [128 - (unsafe.Sizeof(sync.RWMutex{})+unsafe.Sizeof(map[string]entry(nil))+
		unsafe.Sizeof(deadlines(nil))+unsafe.Sizeof(atomic.Int64{}))%128]byte
}

// shardCount returns the number of shards for cpus CPUs.
func shardCount(cpus int) int {
	return min(1<<bits.Len(uint(cpus*shardsPerCPU-1)), maxShards)
}

// shard returns the shard key belongs to.
func (s *Storage) shard(key string) *shard {
	return &s.shards[maphash.String(s.seed, key)&uint64(len(s.shards)-1)]
}

// lockAll locks every shard for an operation on the whole store. Always in the same order, so two of them cannot deadlock.
func (s *Storage) lockAll() {
	for i := range s.shards {
		s.shards[i].mux.Lock()
	}
}

func (s *Storage) unlockAll() {
	for i := range s.shards {
		s.shards[i].mux.Unlock()
	}
}

// rLockAll is lockAll for reading, which gives a view of the whole store at one moment.
func (s *Storage) rLockAll() {
	for i := range s.shards {
		s.shards[i].mux.RLock()
	}
}

func (s *Storage) rUnlockAll() {
	for i := range s.shards {
		s.shards[i].mux.RUnlock()
	}
}

type entry struct {
	// data is never written to once stored: Get copies it after releasing the lock.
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
		shards:     make([]shard, shardCount(runtime.GOMAXPROCS(0))),
		seed:       maphash.MakeSeed(),
		gcInterval: cfg.GCInterval,
		done:       make(chan struct{}),
		stopped:    make(chan struct{}),
		maxEntries: int64(cfg.MaxEntries),
	}
	for i := range store.shards {
		store.shards[i].reset()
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
	sh := s.shard(key)
	sh.mux.RLock()
	v, ok := sh.db[key]
	sh.mux.RUnlock()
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
	keyCopy, valCopy := own(key, val)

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
	sh := s.shard(key)
	for {
		if err := s.set(sh, keyCopy, e); err != ErrFull || !s.reclaim() {
			return err
		}
	}
}

// set is the part of Set that holds the lock of sh.
func (s *Storage) set(sh *shard, key string, e entry) error {
	sh.mux.Lock()
	defer sh.mux.Unlock()

	// Re-checked under the lock: the check above can pass just before Close, leaving an entry nothing can reclaim.
	if s.closed.Load() {
		return ErrClosed
	}

	return s.store(sh, key, e)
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

	sh := s.shard(key)
	for {
		count, left, err := s.increment(sh, key, delta, exp)
		if err != ErrFull || !s.reclaim() {
			return count, left, err
		}
	}
}

// increment is the part of IncrementWithContext that holds the lock of sh.
func (s *Storage) increment(sh *shard, key string, delta int64, exp time.Duration) (int64, time.Duration, error) {
	sh.mux.Lock()
	defer sh.mux.Unlock()
	if s.closed.Load() {
		return 0, 0, ErrClosed
	}

	// Holds the count until own copies it.
	var digits [20]byte

	now := time.Now().UnixNano()
	// Only a live entry with an expiry is a counter; one without an expiry is replaced, as in Redis.
	if e, ok := sh.db[key]; ok && e.expiry != 0 && !e.expiredAt(now) {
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
		// A string key is stored anew on assignment, so it is copied as Set copies it.
		keyCopy, data := own(key, strconv.AppendInt(digits[:0], count, 10))
		sh.db[keyCopy] = entry{data, e.expiry}
		return count, left, nil
	}
	if delta < 1 {
		return 0, 0, nil
	}

	expiry := now + int64(exp)
	if int64(exp) > math.MaxInt64-now {
		expiry = math.MaxInt64
	}
	keyCopy, data := own(key, strconv.AppendInt(digits[:0], delta, 10))
	if err := s.store(sh, keyCopy, entry{data, expiry}); err != nil {
		return 0, 0, err
	}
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
	sh := s.shard(key)
	sh.mux.Lock()
	defer sh.mux.Unlock()

	if s.closed.Load() {
		return ErrClosed
	}

	if s.maxEntries == 0 {
		delete(sh.db, key)
		return nil
	}
	if _, ok := sh.db[key]; ok {
		delete(sh.db, key)
		s.entries.Add(-1)
		sh.dropStale()
	}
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
	s.lockAll()
	defer s.unlockAll()

	if s.closed.Load() {
		return ErrClosed
	}

	for i := range s.shards {
		s.shards[i].reset()
	}
	s.entries.Store(0)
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
		s.lockAll()
		s.closed.Store(true)
		s.unlockAll()

		// Released before waiting: the collector takes the same locks, so holding them would deadlock the handshake.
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
			for i := range s.shards {
				if s.maxEntries > 0 {
					s.expire(&s.shards[i], now)
					continue
				}
				expired = s.shards[i].collect(now, expired)
			}
		}
	}
}

// collect deletes the entries expired as of now. It gathers their keys in expired, which it returns empty for the next shard.
func (sh *shard) collect(now int64, expired []string) []string {
	sh.mux.RLock()
	for id, v := range sh.db {
		if v.expiredAt(now) {
			expired = append(expired, id)
		}
	}
	sh.mux.RUnlock()
	if len(expired) == 0 {
		return expired
	}

	sh.mux.Lock()
	for _, id := range expired {
		if sh.db[id].expiredAt(now) {
			delete(sh.db, id)
		}
	}
	sh.mux.Unlock()

	// Cleared, or the keys deleted here would stay in memory until a later sweep overwrites them.
	clear(expired)
	return expired[:0]
}

// Conn returns a copy of the stored entries; the live map raced the collector.
func (s *Storage) Conn() map[string]entry {
	s.rLockAll()
	defer s.rUnlockAll()

	db := make(map[string]entry, s.lenLocked())
	for i := range s.shards {
		maps.Copy(db, s.shards[i].db)
	}
	return db
}

// Keys returns all the keys
func (s *Storage) Keys() ([][]byte, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}

	s.rLockAll()
	defer s.rUnlockAll()

	n := s.lenLocked()
	if n == 0 {
		return nil, nil
	}

	now := time.Now().UnixNano()
	keys := make([][]byte, 0, n)
	for i := range s.shards {
		for key, v := range s.shards[i].db {
			if !v.expiredAt(now) {
				keys = append(keys, []byte(key))
			}
		}
	}

	if len(keys) == 0 {
		return nil, nil
	}

	return keys, nil
}

// lenLocked returns the number of entries, expired ones included. Callers hold every shard's lock.
func (s *Storage) lenLocked() int {
	var n int
	for i := range s.shards {
		n += len(s.shards[i].db)
	}
	return n
}

// maxJoined is the most bytes own puts in one allocation. Above it the allocator's size classes grow so far apart
// that joining a value the size of one to its key could waste a quarter of the memory.
const maxJoined = 512

// own returns copies of key and val for the store to keep, in a single allocation when they are small.
func own(key string, val []byte) (string, []byte) {
	if len(key)+len(val) > maxJoined {
		return strings.Clone(key), cloneBytes(val)
	}
	buf := make([]byte, len(key)+len(val))
	copy(buf, key)
	copy(buf[len(key):], val)
	// Nothing writes to buf from here on, as a string's bytes require.
	return unsafe.String(unsafe.SliceData(buf), len(key)), buf[len(key):]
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

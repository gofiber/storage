package pebble

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/gofiber/utils/v2"
)

// resetBatchSize bounds the deletions Reset buffers, so a large database need not fit in memory.
const resetBatchSize = 1000

// collectBatchSize bounds the expired keys one pass holds before deleting them.
const collectBatchSize = 1000

// collectScanLimit bounds one pass, so the read lock is not held across a whole keyspace.
const collectScanLimit = 10000

// collectLockBudget bounds one hold of the exclusive lock while expired keys are re-read and deleted.
// A re-read decodes the whole entry, which takes milliseconds for a large value, and every Get, Set
// and Delete waits for as long as the lock is held.
const collectLockBudget = 5 * time.Millisecond

// ErrClosed is returned after Close, since Pebble panics when a closed database is used.
var ErrClosed = errors.New("pebble: storage is closed")

// ErrUnknownEnvelope is returned for an entry written by a newer version of this driver.
var ErrUnknownEnvelope = errors.New("pebble: entry was written by a newer version of this driver")

// ErrCorruptEnvelope is returned for an entry in this driver's framing that is cut short.
var ErrCorruptEnvelope = errors.New("pebble: entry is missing its value")

// An entry is stored as envelopeMagic, envelopeVersion, its deadline in Unix seconds as a big-endian uint64, 0
// meaning none, and the value. Earlier versions stored CacheType as JSON, which is still read: it opens with a
// brace, never with the NUL of the magic.
const (
	envelopeMagic     = "\x00FS"
	envelopeVersion   = 1
	envelopeHeaderLen = len(envelopeMagic) + 1 + 8
)

type Storage struct {
	db           *pebble.DB
	ownsDB       bool
	writeOptions *pebble.WriteOptions
	gcInterval   time.Duration
	done         chan struct{}
	stopped      chan struct{}
	stopOnce     sync.Once

	// shared carries everything belonging to the database rather than to one storage: the
	// write-order lock, the collector's cursor, and whether the database itself is closed.
	shared *dbState

	// closed latches this storage alone, guarded by shared.life like dbClosed.
	closed bool
}

// dbState is the per-database coordination shared by every storage built on one handle.
// Splitting it across storages would let one storage's collector delete a key another just
// refreshed, resume a sweep into a keyspace another storage just reset, or — since Pebble
// panics rather than errors on a closed database — reach a handle a sibling already closed.
type dbState struct {
	// life keeps operations off a database Close is tearing down, across every storage on the
	// handle: each call into the database holds it for reading and Close holds it for writing.
	// Taken before mu, and separate from it so a Get or Delete does not wait on the collector.
	life sync.RWMutex

	// mu orders the collector's delete against writers, so a key a Set just refreshed survives,
	// keeps Reset apart from both, and guards the collector's cursor.
	mu sync.RWMutex

	refs int

	// dbClosed reports that the database itself was closed, by whichever storage owned it.
	// Read under life, so an operation either completes before the close or sees this flag.
	dbClosed bool

	// gcCursor and gcEpoch are shared: a Reset by any storage on the handle must rewind
	// every collector sweeping that same keyspace, not only its own.
	gcCursor []byte
	gcEpoch  uint64
}

var (
	dbStatesMu sync.Mutex
	dbStates   = map[*pebble.DB]*dbState{}
)

// acquireDBState hands out the database's shared state, creating it for the first storage.
func acquireDBState(db *pebble.DB) *dbState {
	dbStatesMu.Lock()
	defer dbStatesMu.Unlock()

	st := dbStates[db]
	if st == nil {
		st = &dbState{}
		dbStates[db] = st
	}
	st.refs++

	return st
}

// releaseDBState lets go of the database's shared state, dropping it with the last storage.
func releaseDBState(db *pebble.DB) {
	dbStatesMu.Lock()
	defer dbStatesMu.Unlock()

	st := dbStates[db]
	if st == nil {
		return
	}
	if st.refs--; st.refs == 0 {
		delete(dbStates, db)
	}
}

// isClosedLocked reports whether this storage, or the database under it, has been closed.
// Callers hold shared.life, so the answer cannot go stale before they use the database.
func (s *Storage) isClosedLocked() bool {
	return s.closed || s.shared.dbClosed
}

// CacheType is the JSON entry earlier versions of this driver stored. It is still read, but no longer written.
type CacheType struct {
	Data    []byte `json:"data"`
	Created int64  `json:"created"`
	Expires int64  `json:"expires"`
}

func New(config ...Config) *Storage {
	cfg := configDefault(config...)

	if !isValid(cfg.Path) {
		panic(errors.New("invalid filepath"))
	}

	db, err := pebble.Open(cfg.Path, &pebble.Options{})
	if err != nil {
		panic(err)
	}

	return newStorage(db, true, cfg)
}

// NewFromConnection creates a storage on an already open database, which stays the caller's to close.
// Pebble takes a directory lock, so sharing the open handle is the way to back a storage with a
// database the application already uses. Only the WriteOptions and GCInterval options are read.
//
// The storage treats the whole keyspace as its own: keys are not namespaced, Reset deletes every key
// in the database, and the background collector scans all of them — reclaiming any value that decodes
// as an entry whose deadline passed. Keep application data out of a database backing this storage.
//
// Storages built on the same database share one write-order lock, so each one's collector
// coordinates with the others' writes the same way it does with its own.
func NewFromConnection(db *pebble.DB, config ...Config) *Storage {
	if db == nil {
		panic("pebble: nil database")
	}

	return newStorage(db, false, configDefault(config...))
}

// newStorage starts the collector on db; db is closed only when this driver opened it.
func newStorage(db *pebble.DB, ownsDB bool, cfg Config) *Storage {
	store := &Storage{
		db:           db,
		ownsDB:       ownsDB,
		writeOptions: cfg.WriteOptions,
		gcInterval:   cfg.GCInterval,
		shared:       acquireDBState(db),
		done:         make(chan struct{}),
		stopped:      make(chan struct{}),
	}

	go store.gc()

	return store
}

// gc reclaims expired entries in the background: without compare-and-delete, deleting from Get could drop a concurrent Set.
func (s *Storage) gc() {
	defer close(s.stopped)

	// Pebble panics rather than errors on a closed database. The shared latch covers every
	// close this driver performs, but a caller may close a borrowed handle directly without
	// closing the storages on it; recovering keeps that mistake from killing the process.
	defer func() {
		_ = recover()
	}()

	ticker := time.NewTicker(s.gcInterval)
	defer ticker.Stop()

	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			s.collect()
		}
	}
}

// collect deletes expired entries, re-reading candidates under the exclusive lock since Pebble has no compare-and-delete.
func (s *Storage) collect() {
	after, epoch := s.loadCursor()

	// No cap per sweep, which would cap what one GCInterval reclaims; locks are released after every pass.
	for {
		candidates, last, reachedEnd := s.expiredCandidates(after)
		if len(candidates) > 0 && !s.deleteIfStillExpired(candidates) {
			s.storeCursor(after, epoch)
			return
		}
		if reachedEnd {
			s.storeCursor(nil, epoch)
			return
		}
		after = last

		// Give up promptly when Close is waiting rather than finishing the sweep.
		select {
		case <-s.done:
			s.storeCursor(after, epoch)
			return
		default:
		}
	}
}

// loadCursor reports where the next sweep resumes, with the epoch that position belongs to.
func (s *Storage) loadCursor() ([]byte, uint64) {
	s.shared.mu.RLock()
	defer s.shared.mu.RUnlock()

	return s.shared.gcCursor, s.shared.gcEpoch
}

// storeCursor records where the next sweep resumes, unless a Reset rewound the cursor meanwhile.
func (s *Storage) storeCursor(cursor []byte, epoch uint64) {
	s.shared.mu.Lock()
	defer s.shared.mu.Unlock()

	if s.shared.gcEpoch != epoch {
		return
	}

	s.shared.gcCursor = cursor
}

// expiredCandidates lists keys a snapshot shows expired after the given key, capped so the read lock never spans a whole keyspace.
func (s *Storage) expiredCandidates(after []byte) (candidates [][]byte, last []byte, reachedEnd bool) {
	s.shared.life.RLock()
	defer s.shared.life.RUnlock()

	s.shared.mu.RLock()
	defer s.shared.mu.RUnlock()

	if s.isClosedLocked() {
		return nil, nil, true
	}

	iter, err := s.db.NewIter(nil)
	if err != nil {
		return nil, nil, true
	}
	defer func() {
		_ = iter.Close()
	}()

	var valid bool
	if after == nil {
		valid = iter.First()
	} else {
		// SeekGE lands on the key itself, which the previous batch examined, so step past it.
		valid = iter.SeekGE(after)
		if valid && bytes.Equal(iter.Key(), after) {
			valid = iter.Next()
		}
	}

	candidates = make([][]byte, 0, collectBatchSize)
	now := time.Now().Unix()

	for examined := 0; valid; examined++ {
		key := iter.Key()

		if expired(iter.Value(), now) {
			candidates = append(candidates, bytes.Clone(key))
		}

		if len(candidates) == collectBatchSize || examined+1 == collectScanLimit {
			return candidates, bytes.Clone(key), false
		}

		valid = iter.Next()
		if !valid {
			return candidates, bytes.Clone(key), true
		}
	}

	return candidates, last, true
}

// deleteIfStillExpired re-reads each key, deletes the still-expired ones and reports whether to continue.
// The lock is given up whenever collectLockBudget is spent, so other operations wait for one hold and not for the whole batch.
func (s *Storage) deleteIfStillExpired(keys [][]byte) bool {
	for len(keys) > 0 {
		handled, ok := s.deleteWithinBudget(keys)
		if !ok {
			return false
		}
		keys = keys[handled:]
	}

	return true
}

// deleteWithinBudget takes the exclusive lock once and works through keys until collectLockBudget is spent,
// reporting how many it handled and whether to continue. Each key is re-read and deleted under the same hold,
// so one a Set refreshed in between is still kept.
func (s *Storage) deleteWithinBudget(keys [][]byte) (handled int, ok bool) {
	s.shared.life.RLock()
	defer s.shared.life.RUnlock()

	s.shared.mu.Lock()
	defer s.shared.mu.Unlock()

	if s.isClosedLocked() {
		return 0, false
	}

	batch := s.db.NewBatch()
	defer func() {
		_ = batch.Close()
	}()

	start := time.Now()
	now := start.Unix()
	for _, key := range keys {
		// Always one key, however long its read takes, so the sweep advances.
		if handled > 0 && time.Since(start) >= collectLockBudget {
			break
		}
		handled++

		value, closer, err := s.db.Get(key)
		if err != nil {
			continue
		}
		stillExpired := expired(value, now)
		if err := closer.Close(); err != nil {
			return handled, false
		}
		if !stillExpired {
			continue
		}
		if err := batch.Delete(key, nil); err != nil {
			return handled, false
		}
	}

	if batch.Empty() {
		return handled, true
	}

	return handled, batch.Commit(s.writeOptions) == nil
}

// putEnvelope writes the entry of val to dst, which is envelopeHeaderLen bytes longer than val.
func putEnvelope(dst, val []byte, expires int64) {
	n := copy(dst, envelopeMagic)
	dst[n] = envelopeVersion
	binary.BigEndian.PutUint64(dst[n+1:], uint64(expires)) //nolint:gosec // converted back by openEnvelope
	copy(dst[envelopeHeaderLen:], val)
}

// openEnvelope returns the value and deadline of an entry in this driver's framing. The value points into data.
// framed is false for any other entry, which is JSON.
func openEnvelope(data []byte) (val []byte, expires int64, framed bool, err error) {
	if !bytes.HasPrefix(data, []byte(envelopeMagic)) {
		return nil, 0, false, nil
	}
	if len(data) > len(envelopeMagic) && data[len(envelopeMagic)] != envelopeVersion {
		return nil, 0, true, ErrUnknownEnvelope
	}
	// Set stores no empty value, so an entry that ends with its header lost it.
	if len(data) <= envelopeHeaderLen {
		return nil, 0, true, ErrCorruptEnvelope
	}
	expires = int64(binary.BigEndian.Uint64(data[len(envelopeMagic)+1:])) //nolint:gosec // converted by putEnvelope
	return data[envelopeHeaderLen:], expires, true, nil
}

// decode returns the value and deadline of an entry. The value is a copy: data is only valid until Pebble's closer is closed.
func decode(data []byte) ([]byte, int64, error) {
	val, expires, framed, err := openEnvelope(data)
	if err != nil {
		return nil, 0, err
	}
	if framed {
		return utils.CopyBytes(val), expires, nil
	}

	var cache CacheType
	if err := json.Unmarshal(data, &cache); err != nil {
		return nil, 0, err
	}
	return cache.Data, cache.Expires, nil
}

// expired reports whether a value is past its expiration; an undecodable one counts as not expired so Get can report it instead.
// Only the expiry is decoded: the collector walks every key, and pulling in Data would base64-decode and copy each payload for nothing.
func expired(value []byte, now int64) bool {
	if _, expires, framed, err := openEnvelope(value); framed {
		return err == nil && isExpired(expires, now)
	}

	var cache struct {
		Expires int64 `json:"expires"`
	}
	if err := json.Unmarshal(value, &cache); err != nil {
		return false
	}
	return isExpired(cache.Expires, now)
}

func isExpired(expires, now int64) bool {
	return expires > 0 && expires <= now
}

// Get retrieves the value by key.
func (s *Storage) Get(key string) ([]byte, error) {
	if len(key) <= 0 {
		return nil, nil
	}
	s.shared.life.RLock()
	defer s.shared.life.RUnlock()

	if s.isClosedLocked() {
		return nil, ErrClosed
	}

	// Pebble only reads the key, and lets go of it once closer is closed.
	data, closer, err := s.db.Get(utils.UnsafeBytes(key))
	if err != nil {
		if errors.Is(err, pebble.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}

	// data is only valid until closer is closed, so decode it first.
	val, expires, err := decode(data)
	// Report both when both fail: the decode error says the entry is corrupt, the more useful of the two.
	if closeErr := closer.Close(); closeErr != nil {
		return nil, errors.Join(err, closeErr)
	}
	if err != nil {
		return nil, err
	}

	if isExpired(expires, time.Now().Unix()) {
		// Not deleted here: without compare-and-delete that would drop a value a concurrent Set wrote.
		return nil, nil
	}

	return val, nil
}

// GetWithContext retrieves value by key, aborting if ctx is already done.
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.Get(key)
}

// Set stores the given value with optional expiration
func (s *Storage) Set(key string, val []byte, exp time.Duration) error {
	if len(key) <= 0 || len(val) <= 0 {
		return nil
	}

	var expires int64
	if exp > 0 {
		// Round the one-second deadline up, so nothing expires early.
		deadline := time.Now().Add(exp)
		expires = deadline.Unix()
		if deadline.Nanosecond() != 0 {
			expires++
		}
	}

	s.shared.life.RLock()
	defer s.shared.life.RUnlock()

	if s.isClosedLocked() {
		return ErrClosed
	}

	// Ordered against the collector, whose delete would otherwise drop the entry this refreshes.
	s.shared.mu.RLock()
	defer s.shared.mu.RUnlock()

	return s.put(key, val, expires)
}

// put stores the entry of val. It is written straight into the batch, where db.Set would copy it from a buffer of its own.
func (s *Storage) put(key string, val []byte, expires int64) error {
	batch := s.db.NewBatch()
	op := batch.SetDeferred(len(key), envelopeHeaderLen+len(val))
	copy(op.Key, key)
	putEnvelope(op.Value, val, expires)
	if err := op.Finish(); err != nil {
		return errors.Join(err, batch.Close())
	}
	if err := batch.Commit(s.writeOptions); err != nil {
		// Not closed, as db.Set does not either: Pebble may still hold a batch that failed to commit.
		return err
	}
	return batch.Close()
}

// SetWithContext sets value by key, aborting if ctx is already done.
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Set(key, val, exp)
}

// Delete removes a value by key
func (s *Storage) Delete(key string) error {
	if len(key) <= 0 {
		return nil
	}

	s.shared.life.RLock()
	defer s.shared.life.RUnlock()

	if s.isClosedLocked() {
		return ErrClosed
	}

	return s.db.Delete(utils.UnsafeBytes(key), s.writeOptions)
}

// DeleteWithContext deletes key, aborting if ctx is already done.
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Delete(key)
}

func (s *Storage) Reset() (err error) {
	s.shared.life.RLock()
	defer s.shared.life.RUnlock()

	// Exclusive: a Set holding the read lock alongside this would be erased part way through.
	s.shared.mu.Lock()
	defer s.shared.mu.Unlock()

	// Checked before the cursor is touched: a closed storage has no business rewinding the collector.
	if s.isClosedLocked() {
		return ErrClosed
	}

	// The keys the cursor points at are about to be gone; the epoch stops a running sweep writing it back.
	s.shared.gcCursor = nil
	s.shared.gcEpoch++

	iter, iterErr := s.db.NewIter(nil)
	if iterErr != nil {
		return iterErr
	}
	defer func() {
		// Pebble folds child iterator teardown failures into Close's error, which Error never sees.
		if closeErr := iter.Close(); err == nil {
			err = closeErr
		}
	}()

	batch := s.db.NewBatch()
	defer func() {
		if closeErr := batch.Close(); err == nil {
			err = closeErr
		}
	}()

	// Commit in bounded chunks so memory does not scale with the key count; a larger reset is therefore not atomic.
	commit := func() error {
		if batch.Empty() {
			return nil
		}
		if err := batch.Commit(s.writeOptions); err != nil {
			return err
		}
		batch.Reset()
		return nil
	}

	for iter.First(); iter.Valid(); iter.Next() {
		if err := batch.Delete(iter.Key(), nil); err != nil {
			return err
		}
		if batch.Count() < resetBatchSize {
			continue
		}
		if err := commit(); err != nil {
			return err
		}
	}

	// Flush what is queued before reporting an iteration failure: earlier chunks are already committed.
	iterErr = iter.Error()
	if err := commit(); err != nil {
		return err
	}

	return iterErr
}

// ResetWithContext resets storage, aborting if ctx is already done.
func (s *Storage) ResetWithContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Reset()
}

// Close closes the database unless it came from NewFromConnection. Safe to call more than once; only the first call closes and reports.
func (s *Storage) Close() error {
	s.stopOnce.Do(func() {
		close(s.done)
		// Wait for the collector to return so it no longer writes to a database being closed.
		<-s.stopped
	})

	// Waits for the calls in flight, a sibling's collector included, and holds off later ones
	// until the latches are set: Pebble panics in a call that reaches a closed database.
	s.shared.life.Lock()
	defer s.shared.life.Unlock()

	if s.closed {
		return nil
	}
	s.closed = true

	if !s.ownsDB {
		releaseDBState(s.db)
		return nil
	}

	// Latched under the same lock every operation takes, so a sibling on this handle reports
	// ErrClosed instead of reaching a closed database, which Pebble answers with a panic.
	// Pebble closes regardless of error and panics on a second call, so record it either way.
	s.shared.dbClosed = true
	err := s.db.Close()

	// Released last: dropping the entry any earlier would let a storage built on this handle
	// meanwhile register a fresh one, which carries no record of the database being closed.
	releaseDBState(s.db)

	return err
}

// Conn returns the database client
func (s *Storage) Conn() *pebble.DB {
	return s.db
}

func isValid(fp string) bool {
	if _, err := os.Stat(fp); err == nil {
		return true
	}

	var d []byte
	err := os.WriteFile(fp, d, 0o600)
	if err != nil {
		return false
	}

	err = os.Remove(fp)
	return err == nil
}

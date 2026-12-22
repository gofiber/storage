package badger

import (
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/gofiber/utils/v2"
)

// ErrClosed is returned by every operation attempted after Close.
var ErrClosed = errors.New("badger: storage is closed")

// ErrValueUnreadable is returned by Get when Badger holds the key but cannot read its value from the value log.
var ErrValueUnreadable = errors.New("badger: value could not be read from the value log")

// getAttempts bounds the lookups of a Get whose value-log file a rewrite removes before it is read.
const getAttempts = 3

// maxFlattenWindow caps how long Flatten runs alongside the storage's own writes before they wait for it.
const maxFlattenWindow = 10 * time.Second

// discardLogger drops Badger's messages. Badger calls its logger without a nil check when a value-log read
// fails, so New opens no database with a nil one.
type discardLogger struct{}

func (discardLogger) Errorf(string, ...any)   {}
func (discardLogger) Warningf(string, ...any) {}
func (discardLogger) Infof(string, ...any)    {}
func (discardLogger) Debugf(string, ...any)   {}

// flushKey gives DropPrefix, Badger's only on-demand memtable flush, a prefix to act on. The leading NUL
// keeps it clear of application keys: anything stored under this prefix is dropped by the next flush.
var flushKey = []byte("\x00fiber-storage:badger:flush")

// lowKey and highKey are deleted at each flush; their tombstones span the key space.
var (
	lowKey  = []byte("\x00fiber-storage:badger:lo")
	highKey = []byte("\xff\xff\xff\xfffiber-storage:badger:hi")
)

// Storage interface that is implemented by storage providers
type Storage struct {
	db         *badger.DB
	ownsDB     bool
	gcInterval time.Duration
	done       chan struct{}
	stopped    chan struct{}
	stopOnce   sync.Once
	closed     atomic.Bool

	// flattenWindow is how long Flatten runs alongside the storage's own writes: GCInterval, at most maxFlattenWindow.
	flattenWindow time.Duration

	vlogThreshold int64
	vlogFileSize  int64
	// vlogWritten counts the bytes of values Badger kept in the value log since the collector last flushed.
	vlogWritten atomic.Int64
	// flushing is held exclusively while Badger refuses writes, in a flush or Reset's DropAll, and while a Flatten
	// that new tables would keep from ending finishes, so the storage's own writes wait.
	flushing sync.RWMutex
	// inUse is held by each Get, Set and Delete from before its closed check, and exclusively by Close, as Badger
	// panics when closed under a running transaction, and by Reset, as DropAll is not safe under reads either. It
	// is apart from flushing so that reads do not wait for a flush, and the collector does not take it, so a
	// value-log rewrite does not stall reads. The locks are taken in the order collecting, inUse, flushing.
	inUse sync.RWMutex
	// collecting keeps Reset's DropAll apart from Flatten and value-log rewrites, which it breaks, without stopping writes.
	collecting sync.Mutex
}

// New creates a new memory storage
func New(config ...Config) *Storage {
	// Set default config
	cfg := configDefault(config...)

	// Set options
	opt := cfg.BadgerOptions
	if opt.Logger == nil {
		opt = opt.WithLogger(discardLogger{})
	}

	// Open database
	db, err := badger.Open(opt)
	if err != nil {
		panic(err)
	}

	return newStorage(db, true, cfg)
}

// NewFromConnection creates a storage on an already open database, which stays the caller's to close.
// Only the Reset and GCInterval options are read; Badger allows a single writer per directory, so
// sharing the open handle is the way to back a storage with a database the application already uses.
//
// Keys are not namespaced: Reset — the config option here and the method later — runs DropAll on the
// shared database, deleting every key the application stored in it, not just this storage's entries.
func NewFromConnection(db *badger.DB, config ...Config) *Storage {
	if db == nil {
		panic("badger: nil database")
	}

	return newStorage(db, false, configDefault(config...))
}

// newStorage starts the collector on db; db is released only when this driver opened it.
func newStorage(db *badger.DB, ownsDB bool, cfg Config) *Storage {
	// Create storage
	store := &Storage{
		db:         db,
		ownsDB:     ownsDB,
		gcInterval: cfg.GCInterval,
		done:       make(chan struct{}),
		stopped:    make(chan struct{}),

		flattenWindow: min(cfg.GCInterval, maxFlattenWindow),

		vlogThreshold: db.Opts().ValueThreshold,
		vlogFileSize:  db.Opts().ValueLogFileSize,
	}

	// Reset through the storage's own method rather than a second copy of the drop, before the
	// collector starts so it cannot sweep a database being emptied.
	if cfg.Reset {
		if err := store.Reset(); err != nil {
			// Release the database, and with it the directory lock, rather than leaking both on the way out.
			if ownsDB {
				_ = db.Close()
			}
			panic(err)
		}
	}

	// With VLogPercentile Badger lowers the threshold on its own, so every value counts.
	if db.Opts().VLogPercentile > 0 {
		store.vlogThreshold = 0
	}

	// Space an earlier process left in the value log is only counted by a flush, so the first collection makes one.
	if files, _ := filepath.Glob(filepath.Join(db.Opts().ValueDir, "*.vlog")); len(files) > 1 {
		store.vlogWritten.Store(store.vlogFileSize)
	}

	// Start garbage collector
	go store.gc()

	return store
}

// emptyRecordSize returns the length of the value-log record of an empty value under item's key and expiration:
// a header of meta and user meta and the varint lengths of key, value and expiration, the key with its 8-byte
// timestamp, and a CRC32. A value of a byte or more makes the record longer.
func emptyRecordSize(item *badger.Item) int64 {
	var buf [binary.MaxVarintLen64]byte
	klen := uint64(item.KeySize()) + 8
	header := 2 + binary.PutUvarint(buf[:], klen) + binary.PutUvarint(buf[:], 0) + binary.PutUvarint(buf[:], item.ExpiresAt())
	return int64(header) + int64(klen) + crc32.Size
}

// Get value by key
func (s *Storage) Get(key string) ([]byte, error) {
	s.inUse.RLock()
	defer s.inUse.RUnlock()
	if s.isClosed() {
		return nil, ErrClosed
	}
	if len(key) <= 0 {
		return nil, nil
	}
	var data []byte
	var unread bool
	view := func(txn *badger.Txn) error {
		// Badger only reads the key, and the item that refers to it does not outlive the transaction.
		item, err := txn.Get(utils.UnsafeBytes(key))
		if err != nil {
			return err
		}
		// item.Value() is only valid within the transaction.
		// We can either copy it ourselves or use the ValueCopy() method.
		// TODO: Benchmark if it's faster to copy + close tx,
		// or to keep the tx open until unmarshalling is done.
		data, err = item.ValueCopy(nil)
		// Badger only logs a failed value-log read, returning no value and no error. An entry is larger than
		// the value-log record of an empty value only if it has a value: inline it counts its key and value,
		// in the value log its whole record. ValueSize would not do, as it guesses the record's header and
		// puts a value of a byte or so at zero or below.
		unread = err == nil && len(data) == 0 && item.EstimatedSize() > emptyRecordSize(item)
		return err
	}
	err := s.db.View(view)
	// A value-log rewrite deletes its file under a Get that has looked the key up but not yet read the value. It
	// writes the entries back first, so the next lookup finds the value in its new place.
	for attempt := 1; unread && err == nil && attempt < getAttempts; attempt++ {
		err = s.db.View(view)
	}
	// If no value was found return false
	if errors.Is(err, badger.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if unread {
		return nil, ErrValueUnreadable
	}
	return data, nil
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
	s.inUse.RLock()
	defer s.inUse.RUnlock()
	if s.isClosed() {
		return ErrClosed
	}
	// Ain't Nobody Got Time For That
	if len(key) <= 0 || len(val) <= 0 {
		return nil
	}

	entry := badger.NewEntry(utils.UnsafeBytes(key), val)
	if exp > 0 {
		// WithTTL truncates the deadline to a whole second, so set the rounded up one instead.
		deadline := time.Now().Add(exp)
		secs := deadline.Unix()
		if deadline.Nanosecond() != 0 {
			secs++
		}
		entry.ExpiresAt = uint64(secs) //nolint:gosec // a deadline is never negative
	}
	s.flushing.RLock()
	defer s.flushing.RUnlock()
	if err := s.db.Update(func(tx *badger.Txn) error {
		return tx.SetEntry(entry)
	}); err != nil {
		return err
	}
	if int64(len(val)) >= s.vlogThreshold {
		s.vlogWritten.Add(int64(len(val)))
	}
	return nil
}

// SetWithContext sets key with value, aborting if ctx is already done.
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Set(key, val, exp)
}

// Delete key by key
func (s *Storage) Delete(key string) error {
	s.inUse.RLock()
	defer s.inUse.RUnlock()
	if s.isClosed() {
		return ErrClosed
	}
	// Ain't Nobody Got Time For That
	if len(key) <= 0 {
		return nil
	}
	s.flushing.RLock()
	defer s.flushing.RUnlock()
	return s.db.Update(func(tx *badger.Txn) error {
		return tx.Delete(utils.UnsafeBytes(key))
	})
}

// DeleteWithContext deletes key by key, aborting if ctx is already done.
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Delete(key)
}

// Reset all keys
func (s *Storage) Reset() error {
	s.collecting.Lock()
	defer s.collecting.Unlock()
	// Checked under the lock Close takes, as Close may latch while Reset waits for the collector.
	if s.isClosed() {
		return ErrClosed
	}
	// DropAll deletes the value-log files and numbers the new ones from 1 again, so a Get between its lookup and
	// its read would find no value, or another key's: the running calls finish first and later ones wait.
	s.inUse.Lock()
	defer s.inUse.Unlock()
	s.flushing.Lock()
	defer s.flushing.Unlock()
	return s.db.DropAll()
}

// isClosed reports whether Close ran; a borrowed database stays open, so the latch is the only signal.
func (s *Storage) isClosed() bool {
	return s.closed.Load()
}

// ResetWithContext resets all keys, aborting if ctx is already done.
func (s *Storage) ResetWithContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Reset()
}

// Close the database once unless it came from NewFromConnection, waiting for the collector: RunValueLogGC and Flatten take no context, so a running step completes first.
// A Get, Set or Delete already running completes as well; one that starts later returns ErrClosed. A Flatten that
// is running holds the storage's writes back meanwhile, as new tables on level 0 would keep it from ending.
// Safe to call more than once; a failed close is reported once.
func (s *Storage) Close() error {
	s.stopOnce.Do(func() {
		close(s.done)
		<-s.stopped
	})

	// A Reset holding the lock finishes its DropAll before the latch.
	s.collecting.Lock()
	defer s.collecting.Unlock()

	// A Get, Set or Delete past the latch finishes before the database goes; later ones see the latch. Taken after
	// collecting, which no operation holding inUse waits for.
	s.inUse.Lock()
	defer s.inUse.Unlock()

	// Idempotent: only the first Close tears anything down.
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}

	if !s.ownsDB {
		return nil
	}

	// Latched even on failure: Badger's own sync.Once already tore the database down, so a retry would report a success that never happened.
	err := s.db.Close()
	return err
}

func (s *Storage) gc() {
	defer close(s.stopped)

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

// collect runs value-log GC. Badger only rewrites files a compaction has counted and large values alone never fill
// the memtable, so after a file's worth of them it is flushed, except on a shared database whose writes would fail.
func (s *Storage) collect() {
	if !errors.Is(s.runValueLogGC(), badger.ErrNoRewrite) || !s.ownsDB ||
		s.vlogWritten.Load() < s.vlogFileSize {
		return
	}
	// Compactions keep every entry newer than an open transaction, so until this one is discarded the deletions of
	// the flushes below, and any written meanwhile, stay in place whatever level they are compacted into.
	pin := s.db.NewTransaction(false)
	err := s.flush()
	if err != nil || s.stopping() {
		pin.Discard()
		return
	}
	// Badger drops an expired entry, and counts its value-log space, only in a compaction into the last level.
	err = s.flatten()
	if err == nil && s.stranded() {
		// With the last level empty Badger compacts level 0 straight into it, dropping deletions and expired
		// entries as obsolete while the values they hide sit on the level Flatten stopped at. A second flush
		// puts its pinned deletions there, so Flatten goes on, and Close waits rather than leave the levels so.
		if err = s.flush(); err == nil {
			err = s.flatten()
		}
	}
	pin.Discard()
	if err != nil {
		// Retried at the next collection instead of after another file's worth of large values.
		s.vlogWritten.Add(s.vlogFileSize)
	}
	_ = s.runValueLogGC()
}

// flatten runs Flatten, which returns once a single level holds data, whichever level that is. While writes
// arrive it may never get there, as every memtable they fill puts a table on level 0 again and Flatten starts
// over from the uppermost level, so after flattenWindow, or once Close waits, the storage's own writes wait for it.
func (s *Storage) flatten() error {
	s.collecting.Lock()
	defer s.collecting.Unlock()

	result := make(chan error, 1)
	go func() { result <- s.db.Flatten(1) }()

	window := time.NewTimer(s.flattenWindow)
	defer window.Stop()
	select {
	case err := <-result:
		return err
	case <-window.C:
	case <-s.done:
	}
	// Taken after collecting, as Reset does; the writes already running finish first.
	s.flushing.Lock()
	defer s.flushing.Unlock()
	return <-result
}

// stranded reports whether data is left on a level between level 0 and an empty last level.
func (s *Storage) stranded() bool {
	levels := s.db.Levels()
	last := len(levels) - 1
	if last < 0 || levels[last].NumTables > 0 {
		return false
	}
	for i := 1; i < last; i++ {
		if levels[i].NumTables > 0 {
			return true
		}
	}
	return false
}

// stopping reports whether Close is waiting for the collector.
func (s *Storage) stopping() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// runValueLogGC repeats RunValueLogGC, which rewrites at most one file per call, until it has nothing left or Close waits.
func (s *Storage) runValueLogGC() error {
	for !s.stopping() {
		s.collecting.Lock()
		err := s.db.RunValueLogGC(0.7)
		s.collecting.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

// flush moves the memtable to level 0 and compacts it, which DropPrefix does only for a prefix that exists.
func (s *Storage) flush() error {
	s.flushing.Lock()
	defer s.flushing.Unlock()
	if err := s.db.Update(func(tx *badger.Txn) error {
		// Spanning the key space makes the compaction take in every base-level table, not only those next to
		// the latest keys, or values that went down while live would never be counted once they expire.
		if err := tx.Delete(lowKey); err != nil {
			return err
		}
		if err := tx.Delete(highKey); err != nil {
			return err
		}
		return tx.Set(flushKey, nil)
	}); err != nil {
		return err
	}
	if err := s.db.DropPrefix(flushKey); err != nil {
		return err
	}
	// Under the exclusive lock no Set is between its write and its count, so nothing is lost.
	s.vlogWritten.Store(0)
	return nil
}

// Return database client
func (s *Storage) Conn() *badger.DB {
	return s.db
}

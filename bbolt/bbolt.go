package bbolt

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofiber/utils/v2"
	"go.etcd.io/bbolt"
)

// ErrBucketNotFound is returned when the bucket is missing, having been dropped outside this driver.
var ErrBucketNotFound = errors.New("bbolt: bucket not found")

// ErrReadOnly is returned by every write attempted on a storage opened with Config.ReadOnly.
var ErrReadOnly = errors.New("bbolt: storage is read-only")

// ErrClosed is returned by every operation attempted after Close.
var ErrClosed = errors.New("bbolt: storage is closed")

// collectScanLimit bounds the entries one collector transaction covers, so writers never wait for a whole bucket.
const collectScanLimit = 1000

// Storage interface that is implemented by storage providers
type Storage struct {
	conn      *bbolt.DB
	bucket    string
	readOnly  bool
	ownsConn  bool
	closed    atomic.Bool
	done      chan struct{}
	collector sync.WaitGroup
}

// New creates a new storage
func New(config ...Config) *Storage {
	// Set default config
	cfg := configDefault(config...)

	conn, err := bbolt.Open(cfg.Database, 0o666, &bbolt.Options{
		Timeout:  cfg.Timeout,
		ReadOnly: cfg.ReadOnly,
		// By default every commit writes the whole free list to the file. It has an entry for each page that deleted
		// entries left behind and the file never shrinks, so each Set would pay for everything deleted so far.
		// It is rebuilt when the database is opened instead, and kept as a hashmap as updating the array is linear too.
		NoFreelistSync: true,
		FreelistType:   bbolt.FreelistMapType,
	})
	if err != nil {
		panic(err)
	}

	return newStorage(conn, true, cfg)
}

// NewFromConnection creates a storage on an already open database, which stays the caller's to close.
// bbolt takes an exclusive lock on its file, so sharing the open handle is the way to back a storage
// with a database the application already uses. Only the Bucket, Reset, ReadOnly and GCInterval options are
// read, and a read-only handle makes the storage read-only whatever Config.ReadOnly says.
// Do not call the storage, Close included, inside a transaction of your own: the background deletion may be waiting
// for it, and the call then blocks forever.
func NewFromConnection(conn *bbolt.DB, config ...Config) *Storage {
	if conn == nil {
		panic("bbolt: nil database")
	}

	return newStorage(conn, false, configDefault(config...))
}

// newStorage prepares the bucket on conn; conn is released only when this driver opened it.
func newStorage(conn *bbolt.DB, ownsConn bool, cfg Config) *Storage {
	// Release the file, and with it the OS lock, rather than leaking both when a later step fails.
	closeOwned := func() {
		if ownsConn {
			_ = conn.Close()
		}
	}

	// A read-only handle forces a read-only storage; Config.ReadOnly can only add to that.
	cfg.ReadOnly = cfg.ReadOnly || conn.IsReadOnly()

	// A read-only database cannot open a write transaction, so New panicked; check the bucket instead.
	if cfg.ReadOnly {
		// Resetting means writing, so the two options contradict each other rather than one being ignored.
		if cfg.Reset {
			closeOwned()
			panic(errors.New("bbolt: Reset cannot be used with ReadOnly"))
		}

		if err := checkBucket(cfg, conn); err != nil {
			closeOwned()
			panic(err)
		}
	} else {
		// Reset bucket if field selected
		if cfg.Reset {
			if err := removeBucket(cfg, conn); err != nil {
				closeOwned()
				panic(err)
			}
		}

		// Create bucket if not exists
		if err := createBucket(cfg, conn); err != nil {
			closeOwned()
			panic(err)
		}
	}

	store := &Storage{
		conn:     conn,
		bucket:   cfg.Bucket,
		readOnly: cfg.ReadOnly,
		ownsConn: ownsConn,
		done:     make(chan struct{}),
	}

	if !store.readOnly {
		store.collector.Go(func() { store.gc(cfg.GCInterval) })
	}

	return store
}

// gc deletes expired entries in the background until Close.
func (s *Storage) gc(interval time.Duration) {
	ticker := time.NewTicker(interval)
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

// collect sweeps the bucket once. A pass that fails ends the sweep, the next tick starts over.
func (s *Storage) collect() {
	var from []byte
	for {
		expired, next, err := s.expiredKeys(from)
		if err != nil {
			return
		}
		// A write transaction syncs the file even when it changes nothing, so only start one with work to do.
		if len(expired) > 0 && s.deleteExpired(expired) != nil {
			return
		}
		if next == nil {
			return
		}
		from = next

		select {
		case <-s.done:
			return
		default:
		}
	}
}

// expiredKeys scans up to collectScanLimit entries starting at from; next is nil once the end was reached.
func (s *Storage) expiredKeys(from []byte) (keys [][]byte, next []byte, err error) {
	err = s.conn.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(utils.UnsafeBytes(s.bucket))
		if b == nil {
			return ErrBucketNotFound
		}

		now := time.Now()
		scanned := 0
		c := b.Cursor()
		for k, v := c.Seek(from); k != nil; k, v = c.Next() {
			if scanned == collectScanLimit {
				next = cloneBytes(k)
				return nil
			}
			scanned++

			if _, expired := decodeEntry(v, now); expired {
				keys = append(keys, cloneBytes(k))
			}
		}

		return nil
	})

	return keys, next, err
}

// deleteExpired reads each entry again, since a Set may have replaced it after the scan.
func (s *Storage) deleteExpired(keys [][]byte) error {
	return s.conn.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(utils.UnsafeBytes(s.bucket))
		if b == nil {
			return ErrBucketNotFound
		}

		now := time.Now()
		for _, key := range keys {
			if _, expired := decodeEntry(b.Get(key), now); !expired {
				continue
			}
			if err := b.Delete(key); err != nil {
				return err
			}
		}

		return nil
	})
}

// Get value by key
func (s *Storage) Get(key string) ([]byte, error) {
	if s.isClosed() {
		return nil, ErrClosed
	}
	if len(key) <= 0 {
		return nil, nil
	}

	var value []byte

	err := s.conn.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(utils.UnsafeBytes(s.bucket))
		if b == nil {
			return ErrBucketNotFound
		}

		// Get points into the memory-mapped file and is valid only for the transaction, so copy it.
		v := b.Get(utils.UnsafeBytes(key))
		if v == nil {
			return nil
		}
		// The collector deletes it: a Get must not wait for the write lock.
		data, expired := decodeEntry(v, time.Now())
		if expired {
			return nil
		}
		value = cloneBytes(data)

		return nil
	})
	if err != nil {
		return nil, err
	}

	return value, nil
}

// GetWithContext gets value by key, aborting if ctx is already done.
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.Get(key)
}

// Set key with value. The entry expires after exp, or never if exp is not positive.
func (s *Storage) Set(key string, value []byte, exp time.Duration) error {
	if s.isClosed() {
		return ErrClosed
	}
	if len(key) <= 0 || len(value) <= 0 {
		return nil
	}

	if s.readOnly {
		return ErrReadOnly
	}

	entry := encodeEntry(value, exp)

	return s.conn.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(utils.UnsafeBytes(s.bucket))
		if b == nil {
			return ErrBucketNotFound
		}
		return b.Put(utils.UnsafeBytes(key), entry)
	})
}

// SetWithContext sets key with value, aborting if ctx is already done.
func (s *Storage) SetWithContext(ctx context.Context, key string, value []byte, exp time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Set(key, value, exp)
}

// Delete entry by key
func (s *Storage) Delete(key string) error {
	if s.isClosed() {
		return ErrClosed
	}
	if len(key) <= 0 {
		return nil
	}

	if s.readOnly {
		return ErrReadOnly
	}

	return s.conn.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(utils.UnsafeBytes(s.bucket))
		if b == nil {
			return ErrBucketNotFound
		}
		return b.Delete(utils.UnsafeBytes(key))
	})
}

// DeleteWithContext deletes key by key, aborting if ctx is already done.
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Delete(key)
}

// Reset all entries
func (s *Storage) Reset() error {
	if s.isClosed() {
		return ErrClosed
	}
	if s.readOnly {
		return ErrReadOnly
	}

	return s.conn.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(utils.UnsafeBytes(s.bucket))
		if b == nil {
			return ErrBucketNotFound
		}

		// Delete through the cursor: dropping the bucket would also reset the sequence counter callers reach through Conn.
		c := b.Cursor()
		for k, _ := c.First(); k != nil; k, _ = c.Next() {
			if err := c.Delete(); err != nil {
				return err
			}
		}

		return nil
	})
}

// ResetWithContext resets all entries, aborting if ctx is already done.
func (s *Storage) ResetWithContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Reset()
}

// isClosed reports whether Close ran; a borrowed database stays open, so the latch is the only signal.
func (s *Storage) isClosed() bool {
	return s.closed.Load()
}

// Close the database unless it came from NewFromConnection. Safe to call more than once; a failed close is reported once.
func (s *Storage) Close() error {
	// Idempotent: only the first Close tears anything down.
	first := s.closed.CompareAndSwap(false, true)
	if first {
		close(s.done)
	}

	// Every caller waits, so the storage no longer uses a database that is closed next.
	s.collector.Wait()

	if !first || !s.ownsConn {
		return nil
	}

	// Latched even on failure: bbolt clears its opened flag first, so a retry would report a success that never happened.
	err := s.conn.Close()
	return err
}

// Conn returns the database client
func (s *Storage) Conn() *bbolt.DB {
	return s.conn
}

// cloneBytes returns a copy of b sized exactly to it. bytes.Clone appends to an
// empty slice, so growslice rounds the capacity up to the next size class.
func cloneBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	c := make([]byte, len(b))
	copy(c, b)
	return c
}

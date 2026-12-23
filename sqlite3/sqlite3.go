package sqlite3

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sqlite3driver "github.com/mattn/go-sqlite3"
	"golang.org/x/sync/semaphore"
)

// ErrClosed is returned by every operation attempted after Close.
var ErrClosed = errors.New("sqlite3: storage is closed")

// Storage interface that is implemented by storage providers
type Storage struct {
	db         *sql.DB
	ownsDB     bool
	gcInterval time.Duration
	done       chan struct{}
	stopped    chan struct{}
	stopOnce   sync.Once
	closed     atomic.Bool

	// SQLite has one write lock per file and waiters poll for it unfairly, so statements queue here
	// instead, first come first served: a write takes all of it, a read one unit.
	queue *semaphore.Weighted
	// In WAL mode a read never waits for the writer, so Get skips the queue.
	walReads bool
	// Unless the connections share a cache (cache=shared): those lock tables among themselves in every journal
	// mode. Only SQLITE_LOCKED_SHAREDCACHE tells, so the first one sets sharedCache and Get queues from then on.
	// A Get outside the queue holds unqueued shared, so whoever takes it exclusively has waited for those under way.
	unqueued    sync.RWMutex
	sharedCache atomic.Bool

	sqlSelect string
	sqlInsert string
	sqlDelete string
	sqlReset  string
	sqlGC     string
}

var (
	dropQuery = `DROP TABLE IF EXISTS %s;`
	initQuery = []string{
		`CREATE TABLE IF NOT EXISTS %s (
			k  VARCHAR(64) PRIMARY KEY NOT NULL DEFAULT '',
			v  BLOB NOT NULL,
			e  BIGINT NOT NULL DEFAULT '0'
		);`,
	}
	// Counts the table's indexes that lead with e, whatever their name: earlier versions called the index e.
	// A partial index cannot serve the collector's delete, so it does not count.
	expiryIndexQuery = `SELECT COUNT(*) FROM pragma_index_list(?) AS l, pragma_index_info(l.name) AS i
		WHERE l.partial = 0 AND i.seqno = 0 AND i.name = 'e';`
	// SQLite names indexes per database file, not per table, so the name carries the table's.
	createExpiryIndexQuery = `CREATE INDEX IF NOT EXISTS idx_%[1]s_e ON %[1]s (e);`
)

// New creates a new storage
func New(config ...Config) *Storage {
	// Set default config
	cfg := configDefault(config...)

	// Create db
	db, err := sql.Open("sqlite3", withStmtCache(cfg.Database))
	if err != nil {
		panic(err)
	}

	// Set database options
	db.SetMaxOpenConns(cfg.MaxOpenConns)
	db.SetMaxIdleConns(cfg.MaxIdleConns)
	db.SetConnMaxLifetime(cfg.ConnMaxLifetime)

	return newStorage(db, true, cfg)
}

// stmtCacheParam makes go-sqlite3 keep the prepared statements of each connection. Without it every call compiles
// its SQL again, about half the time of a Get. The storage uses four, the rest is room for statements sent through Conn.
const stmtCacheParam = "_stmt_cache_size=8"

// withStmtCache adds stmtCacheParam to dsn. A size dsn sets itself is kept: go-sqlite3 reads the first one. A dsn
// that starts with a question mark is a file name without parameters to go-sqlite3, so it stays as it is.
func withStmtCache(dsn string) string {
	switch strings.IndexByte(dsn, '?') {
	case -1:
		return dsn + "?" + stmtCacheParam
	case 0:
		return dsn
	default:
		return dsn + "&" + stmtCacheParam
	}
}

// NewFromConnection creates a new storage on an existing database handle, which stays the caller's to close.
func NewFromConnection(db *sql.DB, config ...Config) *Storage {
	if db == nil {
		panic("sqlite3: nil database handle")
	}

	return newStorage(db, false, configDefault(config...))
}

// newStorage prepares the table on db and starts the collector; db is released only when this driver opened it.
// validTableName matches the identifiers this driver interpolates into its statements: the table
// name reaches SQL as text rather than as a bound parameter, which no driver supports for
// identifiers, so anything outside this shape is refused instead of being quoted and hoped for.
var validTableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// validateTableName rejects a table name that could carry SQL of its own.
func validateTableName(table string) error {
	if !validTableName.MatchString(table) {
		return fmt.Errorf("sqlite3: invalid table name %q: only letters, digits and underscores are allowed, and it may not start with a digit", table)
	}

	return nil
}

func newStorage(db *sql.DB, ownsDB bool, cfg Config) *Storage {
	closeOwned := func() {
		if ownsDB {
			_ = db.Close()
		}
	}

	// Checked before any statement is built: the table name is interpolated into every one of
	// them, and with Reset set the first of those statements drops a table.
	if err := validateTableName(cfg.Table); err != nil {
		closeOwned()
		panic(err)
	}

	// Ping database
	if err := db.Ping(); err != nil {
		closeOwned()
		panic(err)
	}

	// Drop table if set to true
	if cfg.Reset {
		if _, err := db.Exec(fmt.Sprintf(dropQuery, cfg.Table)); err != nil {
			closeOwned()
			panic(err)
		}
	}

	// Init database queries
	for _, query := range initQuery {
		if _, err := db.Exec(fmt.Sprintf(query, cfg.Table)); err != nil {
			closeOwned()
			panic(err)
		}
	}

	// Garbage collection deletes by e, so without an index on it every run reads the whole table.
	var indexes int
	if err := db.QueryRow(expiryIndexQuery, cfg.Table).Scan(&indexes); err != nil {
		closeOwned()
		panic(err)
	}
	if indexes == 0 {
		if _, err := db.Exec(fmt.Sprintf(createExpiryIndexQuery, cfg.Table)); err != nil {
			closeOwned()
			panic(err)
		}
	}

	var journalMode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&journalMode); err != nil {
		closeOwned()
		panic(err)
	}

	// Create storage
	store := &Storage{
		queue:      semaphore.NewWeighted(writeWeight),
		walReads:   journalMode == "wal",
		db:         db,
		ownsDB:     ownsDB,
		gcInterval: cfg.GCInterval,
		done:       make(chan struct{}),
		stopped:    make(chan struct{}),
		sqlSelect:  fmt.Sprintf(`SELECT v, e FROM %s WHERE k=?;`, cfg.Table),
		sqlInsert:  fmt.Sprintf("INSERT OR REPLACE INTO %s (k, v, e) VALUES (?,?,?)", cfg.Table),
		sqlDelete:  fmt.Sprintf("DELETE FROM %s WHERE k=?", cfg.Table),
		sqlReset:   fmt.Sprintf("DELETE FROM %s;", cfg.Table),
		sqlGC:      fmt.Sprintf("DELETE FROM %s WHERE e <= ? AND e != 0", cfg.Table),
	}

	// Start garbage collector
	go store.gcTicker()

	return store
}

// GetWithContext gets value by key with context
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	if s.isClosed() {
		return nil, ErrClosed
	}
	if len(key) <= 0 {
		return nil, nil
	}
	// Add db response to data
	var (
		data       = []byte{}
		exp  int64 = 0
	)
	skipped := s.skipQueue()
	if !skipped {
		if err := s.queue.Acquire(ctx, 1); err != nil {
			return nil, err
		}
		// Released after Scan: the read lock on the file is held until the row is consumed.
		defer s.queue.Release(1)
	}
	err := s.db.QueryRowContext(ctx, s.sqlSelect, key).Scan(&data, &exp)
	if skipped {
		s.unqueued.RUnlock()
		if isSharedCacheLock(err) {
			// A write holds the table: wait for it in the queue, as every later read will.
			if err := s.queueReads(ctx); err != nil {
				return nil, err
			}
			return s.GetWithContext(ctx, key)
		}
	}
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	// If the expiration time has already passed, then return nil
	if exp != 0 && exp <= time.Now().Unix() {
		return nil, nil
	}

	return data, nil
}

// Get gets value by key
func (s *Storage) Get(key string) ([]byte, error) {
	return s.GetWithContext(context.Background(), key)
}

// SetWithContext sets key with value and expiration time with context
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	if s.isClosed() {
		return ErrClosed
	}
	// Ain't Nobody Got Time For That
	if len(key) <= 0 || len(val) <= 0 {
		return nil
	}
	var expSeconds int64
	if exp > 0 {
		// Round the one-second deadline up: truncating expires early, and a sub-second expiration would be stored as past.
		deadline := time.Now().Add(exp)
		expSeconds = deadline.Unix()
		if deadline.Nanosecond() != 0 {
			expSeconds++
		}
	}
	return s.write(ctx, s.sqlInsert, key, val, expSeconds)
}

// Set sets key with value and expiration time
func (s *Storage) Set(key string, val []byte, exp time.Duration) error {
	return s.SetWithContext(context.Background(), key, val, exp)
}

// DeleteWithContext deletes entry by key with context
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error {
	if s.isClosed() {
		return ErrClosed
	}
	// Ain't Nobody Got Time For That
	if len(key) <= 0 {
		return nil
	}
	return s.write(ctx, s.sqlDelete, key)
}

// Delete deletes entry by key
func (s *Storage) Delete(key string) error {
	return s.DeleteWithContext(context.Background(), key)
}

// ResetWithContext all entries, including unexpired ones with context
func (s *Storage) ResetWithContext(ctx context.Context) error {
	if s.isClosed() {
		return ErrClosed
	}
	return s.write(ctx, s.sqlReset)
}

// writeWeight is the whole queue, so a write runs alone.
const writeWeight = math.MaxInt64

// write runs query once the statements queued before it are done.
func (s *Storage) write(ctx context.Context, query string, args ...any) error {
	if err := s.queue.Acquire(ctx, writeWeight); err != nil {
		return err
	}
	defer s.queue.Release(writeWeight)
	_, err := s.db.ExecContext(ctx, query, args...)
	if s.walReads && isSharedCacheLock(err) {
		// A read outside the queue holds the table: run again once those are done, with the later ones queued behind.
		if err := s.queueReads(ctx); err != nil {
			return err
		}
		_, err = s.db.ExecContext(ctx, query, args...)
	}
	return err
}

// skipQueue reports whether a read may run outside the queue; if so, the caller holds unqueued shared and
// releases it once the row is consumed.
func (s *Storage) skipQueue() bool {
	if !s.walReads || s.sharedCache.Load() {
		return false
	}
	s.unqueued.RLock()
	// queueReads sets the flag before it takes the lock, so a read that got the lock after that queues instead.
	if s.sharedCache.Load() {
		s.unqueued.RUnlock()
		return false
	}
	return true
}

// queueReads ends the skipping for good and returns once the reads that were outside the queue are done, or with
// ctx's error if it ends first: those reads go on, and the next caller waits for them again.
func (s *Storage) queueReads(ctx context.Context) error {
	s.sharedCache.Store(true)
	drained := make(chan struct{})
	go func() {
		// Taking the lock exclusively waits for the reads that hold it shared; it ends when the slowest one does.
		s.unqueued.Lock()
		s.unqueued.Unlock() //nolint:staticcheck // the empty critical section is the wait
		close(drained)
	}()
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// isSharedCacheLock reports SQLITE_LOCKED_SHAREDCACHE, the conflict between connections that share a cache:
// unlike SQLITE_BUSY it is returned at once, without the busy timeout.
func isSharedCacheLock(err error) bool {
	sqliteErr, ok := errors.AsType[sqlite3driver.Error](err)
	return ok && sqliteErr.ExtendedCode == sqlite3driver.ErrLockedSharedCache
}

// Reset all entries, including unexpired ones
func (s *Storage) Reset() error {
	return s.ResetWithContext(context.Background())
}

// isClosed reports whether Close ran; a borrowed handle stays open, so the latch is the only signal.
func (s *Storage) isClosed() bool {
	return s.closed.Load()
}

// Close stops the collector and closes the database unless it came from NewFromConnection; safe to call more than once, and a failed close is reported once.
func (s *Storage) Close() error {
	s.stopOnce.Do(func() {
		close(s.done)
		<-s.stopped
	})

	// Idempotent: only the first Close tears anything down.
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}

	if !s.ownsDB {
		return nil
	}

	// Latched even on failure: database/sql marks itself closed first, so a retry would report a success that never happened.
	err := s.db.Close()
	return err
}

// gcTicker starts the gc ticker
func (s *Storage) gcTicker() {
	defer close(s.stopped)

	// A sweep is abandoned on Close, so a stalled query cannot hold Close open indefinitely.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-s.done
		cancel()
	}()

	ticker := time.NewTicker(s.gcInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case t := <-ticker.C:
			s.gc(ctx, t)
		}
	}
}

// gc deletes all expired entries
func (s *Storage) gc(ctx context.Context, t time.Time) {
	_ = s.write(ctx, s.sqlGC, t.Unix())
}

// Return database client
func (s *Storage) Conn() *sql.DB {
	return s.db
}

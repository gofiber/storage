package surrealdb

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/surrealdb/surrealdb.go"
	"github.com/surrealdb/surrealdb.go/pkg/models"
)

// ErrClosed is returned by every operation attempted after Close.
var ErrClosed = errors.New("surrealdb: storage is closed")

// ErrInvalidKey is returned by Set for a key a record ID cannot hold.
var ErrInvalidKey = errors.New("surrealdb: key must be valid UTF-8")

// errPageRefused ends a pass in which every record of a full page was being written, as reading it again would
// find the same records and the pages after it would stay.
var errPageRefused = errors.New("surrealdb: every record of a page was being written")

// Storage interface that is implemented by storage providers
type Storage struct {
	db       *surrealdb.DB
	ownsDB   bool
	table    string
	stopGC   chan struct{}
	stopped  chan struct{}
	interval time.Duration
	stopOnce sync.Once
	// closeMu serialises Close alone; operations read the latch atomically.
	closeMu sync.Mutex
	closed  atomic.Bool
	// stopStatus ends the sign-in after a reconnect, on a client New opened.
	stopStatus func()
	// statusGen counts the client's status events, so that each one ends the sign-in retries of the one before.
	statusGen atomic.Uint64
}

// model represents a key-value storage record used in SurrealDB.
type model struct {
	Key  string `json:"key"`
	Body []byte `json:"body"`
	Exp  int64  `json:"exp"`
}

// closeTimeout bounds the cleanup close performed when initialization fails.
const closeTimeout = 10 * time.Second

const (
	// conflictAttempts bounds how often a write that keeps losing to concurrent transactions is sent.
	conflictAttempts = 10
	// conflictBackoff bounds the wait after the first conflict; the bound doubles up to conflictMaxBackoff.
	conflictBackoff    = 5 * time.Millisecond
	conflictMaxBackoff = 500 * time.Millisecond
)

const (
	// pageSize bounds how many records the collector and Reset read at a time and delete in one statement.
	// SurrealDB refuses a statement as a whole when a record it deletes is written meanwhile; such a page is split in
	// half and each half sent again, down to the record being written.
	pageSize = 1000
	// gcMaxPages bounds how many pages one sweep deletes; what is left waits for the next one.
	gcMaxPages = 100
)

// The statements of the collector, which checks the expiry again on delete so that a record refreshed in between
// stays, and of Reset. The table is bound through type::table, not spliced: a name needing escaping silently
// stopped cleanup.
const (
	expiredIDsQuery    = "SELECT VALUE id FROM type::table($table) WHERE exp != 0 AND exp <= $now LIMIT $limit"
	deleteExpiredQuery = "DELETE $ids WHERE exp != 0 AND exp <= $now RETURN NONE"
	allIDsQuery        = "SELECT VALUE id FROM type::table($table) LIMIT $limit"
	deleteIDsQuery     = "DELETE $ids RETURN NONE"
)

// maxReconnectDelay caps the client's backoff between attempts to restore a lost connection.
const maxReconnectDelay = 10 * time.Second

// callTimeout bounds an operation whose context has no deadline; it is the client's own limit for a response.
// A variable only so that tests can shorten it.
var callTimeout = 30 * time.Second

// signInRetryDelay is the first wait between attempts to sign in again after a reconnect; it doubles up to
// maxReconnectDelay. A variable only so that tests can shorten it.
var signInRetryDelay = 100 * time.Millisecond

// withCallTimeout gives ctx a deadline if it has none: while the client reconnects, a request waits for as long as its context allows.
func withCallTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, callTimeout)
}

// New creates a new SurrealDB storage instance using context.Background() for initialization.
func New(config ...Config) *Storage {
	return NewWithContext(context.Background(), config...)
}

// NewWithContext creates a new SurrealDB storage instance, using ctx for the
// initialization operations (connect, namespace selection, and authentication).
func NewWithContext(ctx context.Context, config ...Config) *Storage {
	cfg := configDefault(config...)
	ctx, cancel := withCallTimeout(ctx)
	defer cancel()

	// Never give up on a lost connection: by default the client closes for good after five failed attempts,
	// about a minute, and the storage would then fail until the application restarts.
	db, err := surrealdb.FromEndpointURLStringWithOptions(ctx, cfg.ConnectionString,
		surrealdb.WithReconnectAttempts(0),
		surrealdb.WithReconnectDelay(surrealdb.DefaultReconnectMinDelay, maxReconnectDelay),
	)
	if err != nil {
		panic(err)
	}

	// Release the connection rather than leak it, on a bounded context of its own: the caller's may be what failed.
	closeOwned := func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()
		_ = db.Close(closeCtx)
	}

	authData := &surrealdb.Auth{
		Username: cfg.Username,
		Password: cfg.Password,
	}

	namespace, database := cfg.Namespace, cfg.Database
	if err := signIn(ctx, db, authData, namespace, database); err != nil {
		closeOwned()
		panic(err)
	}

	storage := newStorage(db, true, cfg)
	// On a new connection the client restores the session with the token of this sign-in, and leaves it signed
	// out once that token has expired, so every later call would be refused; it reports what it could not restore.
	// The sign-in is repeated then, until it succeeds, and calls made before that are refused.
	storage.stopStatus = db.OnStatus(func(ev surrealdb.StatusEvent) {
		gen := storage.statusGen.Add(1)
		if ev.Status != surrealdb.StatusConnected || ev.Err == nil {
			return
		}
		go storage.signInAgain(gen, func(ctx context.Context) error {
			return signIn(ctx, db, authData, namespace, database)
		})
	})
	return storage
}

// signInAgain signs in after a reconnect, and tries again with backoff while that fails: the client reports a
// failed restore once, and stays connected without a session. It stops once an attempt succeeds, a later status
// event supersedes gen, or the storage closes.
func (s *Storage) signInAgain(gen uint64, signIn func(context.Context) error) {
	delay := signInRetryDelay
	for {
		if s.isClosed() || s.statusGen.Load() != gen {
			return
		}
		ctx, cancel := withCallTimeout(context.Background())
		err := signIn(ctx)
		cancel()
		if err == nil || errors.Is(err, surrealdb.ErrClientClosed) {
			return
		}
		log.Printf("surrealdb: signing in again after a reconnect failed: %v", err)

		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-s.stopGC:
			timer.Stop()
			return
		}
		delay = min(2*delay, maxReconnectDelay)
	}
}

// signIn signs in on db and selects the namespace and database.
func signIn(ctx context.Context, db *surrealdb.DB, authData *surrealdb.Auth, namespace, database string) error {
	token, err := db.SignIn(ctx, authData)
	if err != nil {
		return err
	}
	if err := db.Authenticate(ctx, token); err != nil {
		return err
	}
	return db.Use(ctx, namespace, database)
}

// NewFromConnection creates a SurrealDB storage on an existing client, which stays the caller's to close.
// The namespace, database and authentication are the caller's to set up; only DefaultTable and GCInterval are read.
func NewFromConnection(db *surrealdb.DB, config ...Config) *Storage {
	if db == nil {
		panic("surrealdb: nil client")
	}

	return newStorage(db, false, configDefault(config...))
}

func newStorage(db *surrealdb.DB, ownsDB bool, cfg Config) *Storage {
	storage := &Storage{
		db:       db,
		ownsDB:   ownsDB,
		table:    cfg.DefaultTable,
		stopGC:   make(chan struct{}),
		stopped:  make(chan struct{}),
		interval: cfg.GCInterval,
	}

	go storage.gc()
	return storage
}

// GetWithContext returns the value by key, using ctx for the query.
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	if s.isClosed() {
		return nil, ErrClosed
	}
	// The storage interface documents an empty key as ignored without error.
	if len(key) == 0 {
		return nil, nil
	}
	// Nothing can be stored under such a key, so it is a miss.
	if !isValidKey(key) {
		return nil, nil
	}

	ctx, cancel := withCallTimeout(ctx)
	defer cancel()

	recordID := models.NewRecordID(s.table, key)
	m, err := surrealdb.Select[model](ctx, s.db, recordID)
	if err != nil {
		if isTableNotFoundError(err, s.table) {
			return nil, nil
		}
		return nil, err
	}

	// Check if record exists
	if m == nil {
		return nil, nil
	}

	if m.Exp > 0 && time.Now().Unix() >= m.Exp {
		// Not deleted here: that would drop a value a concurrent Set wrote; the collector reclaims it.
		return nil, nil
	}

	return m.Body, nil
}

// Get returns the value by key
func (s *Storage) Get(key string) ([]byte, error) {
	return s.GetWithContext(context.Background(), key)
}

// SetWithContext sets a value by key with optional expiration, using ctx for the query.
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	if s.isClosed() {
		return ErrClosed
	}
	if len(key) == 0 || len(val) == 0 {
		return nil
	}
	if !isValidKey(key) {
		return ErrInvalidKey
	}

	var expiresAt int64
	if exp > 0 {
		// Round the one-second deadline up: truncating expires early, and a sub-second expiration would be stored as past.
		deadline := time.Now().Add(exp)
		expiresAt = deadline.Unix()
		if deadline.Nanosecond() != 0 {
			expiresAt++
		}
	}

	ctx, cancel := withCallTimeout(ctx)
	defer cancel()

	return s.retryConflict(ctx, func() error {
		_, err := surrealdb.Upsert[model](ctx, s.db, models.NewRecordID(s.table, key), &model{
			Key:  key,
			Body: val,
			Exp:  expiresAt,
		})
		return err
	})
}

// Set sets a value by key with optional expiration
func (s *Storage) Set(key string, val []byte, exp time.Duration) error {
	return s.SetWithContext(context.Background(), key, val, exp)
}

// DeleteWithContext removes a key from storage, using ctx for the query.
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error {
	if s.isClosed() {
		return ErrClosed
	}
	// Nothing can be stored under an invalid key, so there is nothing to delete.
	if len(key) == 0 || !isValidKey(key) {
		return nil
	}

	ctx, cancel := withCallTimeout(ctx)
	defer cancel()

	return s.retryConflict(ctx, func() error {
		_, err := surrealdb.Delete[model](ctx, s.db, models.NewRecordID(s.table, key))
		return err
	})
}

// Delete removes a key from storage
func (s *Storage) Delete(key string) error {
	return s.DeleteWithContext(context.Background(), key)
}

// ResetWithContext clears all keys in the storage table, using ctx for the query.
func (s *Storage) ResetWithContext(ctx context.Context) error {
	if s.isClosed() {
		return ErrClosed
	}
	// A page at a time, as the collector deletes, rather than one statement over the table, which SurrealDB refuses
	// whenever a record in it is written meanwhile and which steady writes kept refused past every retry. Records
	// written while it runs may stay, and a reader can see the table part way through. Without a deadline of the
	// caller's, the whole reset gets the one that bounded that single statement: while writes keep refilling the
	// table, the pages would otherwise go on.
	ctx, cancel := withCallTimeout(ctx)
	defer cancel()
	err := s.deletePages(ctx, allIDsQuery, deleteIDsQuery, nil, 0)
	// SurrealDB 3 reports a table no write has created yet as missing, and there is nothing in it to clear.
	if isTableNotFoundError(err, s.table) {
		return nil
	}
	return err
}

// Reset clears all keys in the storage table
func (s *Storage) Reset() error {
	return s.ResetWithContext(context.Background())
}

// isClosed reports whether Close ran; a borrowed connection stays open, so the latch is the only signal.
func (s *Storage) isClosed() bool {
	return s.closed.Load()
}

// Close stops GC, and closes the DB connection unless it came from NewFromConnection
func (s *Storage) Close() error {
	s.stopOnce.Do(func() {
		close(s.stopGC)
		<-s.stopped
	})

	s.closeMu.Lock()
	defer s.closeMu.Unlock()

	// Idempotent: only the first Close tears anything down.
	if s.closed.Load() {
		return nil
	}

	if !s.ownsDB {
		s.closed.Store(true)
		return nil
	}

	if s.stopStatus != nil {
		s.stopStatus()
	}

	// Bounded so a stuck connection cannot hang the caller: the interface gives Close no context.
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()

	if err := s.db.Close(ctx); err != nil {
		return err
	}

	s.closed.Store(true)
	return nil
}

// Conn returns the underlying SurrealDB client
func (s *Storage) Conn() *surrealdb.DB {
	return s.db
}

// List returns all stored keys and values as JSON
func (s *Storage) List() ([]byte, error) {
	if s.isClosed() {
		return nil, ErrClosed
	}

	ctx, cancel := withCallTimeout(context.Background())
	defer cancel()

	records, err := surrealdb.Select[[]model, models.Table](ctx, s.db, models.Table(s.table))
	if err != nil {
		if isTableNotFoundError(err, s.table) {
			return json.Marshal(map[string][]byte{})
		}
		return nil, err
	}

	if records == nil {
		return json.Marshal(map[string][]byte{})
	}

	data := make(map[string][]byte, len(*records))
	now := time.Now().Unix()

	for _, item := range *records {
		// Skip expired records without deleting, matching the collector's comparison exactly so the two never disagree.
		if item.Exp > 0 && now >= item.Exp {
			continue
		}
		data[item.Key] = item.Body
	}

	return json.Marshal(data)
}

// isValidKey reports whether a record ID can hold key. The client sends it as CBOR text without checking that it is
// UTF-8, and the server answers a request it cannot parse without its ID, so the call would wait out its context.
func isValidKey(key string) bool {
	return utf8.ValidString(key)
}

func isTableNotFoundError(err error, table string) bool {
	if err == nil {
		return false
	}

	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "table") || !strings.Contains(msg, "does not exist") {
		return false
	}

	return table == "" || strings.Contains(msg, strings.ToLower(table))
}

// retryConflict sends write again while SurrealDB refuses its commit because of a concurrent transaction. A refused
// transaction had no effect, and the driver's writes do not depend on what they replace. A write is not sent again
// once the storage is closed, as a borrowed connection would still carry it.
func (s *Storage) retryConflict(ctx context.Context, write func() error) error {
	backoff := conflictBackoff
	for attempt := 1; ; attempt++ {
		err := write()
		if attempt == conflictAttempts || !isConflictError(err) {
			return err
		}

		// A random wait, so that the writers that collided do not collide again.
		timer := time.NewTimer(rand.N(backoff))
		backoff = min(2*backoff, conflictMaxBackoff)
		select {
		case <-timer.C:
		case <-ctx.Done():
			// The refusal is what the caller has to know: the write was not stored.
			timer.Stop()
			return err
		}
		// The timer can win the select against a context that ended meanwhile.
		if ctx.Err() != nil {
			return err
		}
		if s.isClosed() {
			return ErrClosed
		}
	}
}

// isConflictError reports whether the server refused a commit that can be retried.
// SurrealDB 3 says so in a structured error, SurrealDB 2 in the message alone.
func isConflictError(err error) bool {
	if err == nil {
		return false
	}

	return surrealdb.IsTransactionConflict(err) || strings.Contains(err.Error(), "This transaction can be retried")
}

// gc runs periodic cleanup of expired keys
func (s *Storage) gc() {
	defer close(s.stopped)

	// A sweep is abandoned on Close, so a stalled query cannot hold Close open indefinitely.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-s.stopGC
		cancel()
	}()

	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			s.cleanupExpired(ctx)
		case <-s.stopGC:
			return
		}
	}
}

// cleanupExpired deletes the records expired when the sweep starts. SurrealDB refuses a statement as a whole when a
// record it deletes is written meanwhile, so one statement over the table let a client that keeps refreshing its own
// expired keys stop the collection for everyone; the records are deleted a page at a time instead.
func (s *Storage) cleanupExpired(ctx context.Context) {
	vars := map[string]any{"now": time.Now().Unix()}
	if err := s.deletePages(ctx, expiredIDsQuery, deleteExpiredQuery, vars, gcMaxPages); err != nil {
		s.logCleanupError(err)
	}
}

// deletePages reads the IDs selectQuery lists a page at a time and deletes each page with deleteQuery, both with
// vars bound, until a page is short or maxPages pages are done, unless zero. A full page of which nothing could be
// deleted ends it with errPageRefused.
// Without a deadline on ctx each statement gets a call timeout of its own, so the whole may take longer.
func (s *Storage) deletePages(ctx context.Context, selectQuery, deleteQuery string, vars map[string]any, maxPages int) error {
	for page := 0; maxPages == 0 || page < maxPages; page++ {
		ids, err := s.pageIDs(ctx, selectQuery, vars)
		if err != nil {
			return err
		}
		deleted, err := s.deleteIDs(ctx, deleteQuery, ids, vars)
		if err != nil {
			return err
		}
		if len(ids) < pageSize {
			return nil
		}
		if deleted == 0 {
			return errPageRefused
		}
	}
	return nil
}

// pageIDs reads the IDs of up to pageSize records that query lists.
func (s *Storage) pageIDs(ctx context.Context, query string, vars map[string]any) ([]models.RecordID, error) {
	ctx, cancel := withCallTimeout(ctx)
	defer cancel()

	params := map[string]any{"table": s.table, "limit": pageSize}
	maps.Copy(params, vars)
	res, err := surrealdb.Query[[]models.RecordID](ctx, s.db, query, params)
	if err != nil || res == nil || len(*res) == 0 {
		return nil, err
	}
	return (*res)[0].Result, nil
}

// deleteIDs deletes the records of ids with query, and returns how many it asked to delete in statements that went
// through. SurrealDB refuses the statement when one of its records is written meanwhile; each half is then sent on
// its own, down to that record, which is left: the write has made it live again, or removed it.
func (s *Storage) deleteIDs(ctx context.Context, query string, ids []models.RecordID, vars map[string]any) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}

	params := map[string]any{"ids": ids}
	maps.Copy(params, vars)
	callCtx, cancel := withCallTimeout(ctx)
	_, err := surrealdb.Query[any](callCtx, s.db, query, params)
	cancel()
	switch {
	case err == nil:
		return len(ids), nil
	case !isConflictError(err):
		return 0, err
	case len(ids) == 1:
		return 0, nil
	}

	half := len(ids) / 2
	first, err := s.deleteIDs(ctx, query, ids[:half], vars)
	if err != nil {
		return first, err
	}
	second, err := s.deleteIDs(ctx, query, ids[half:], vars)
	return first + second, err
}

// logCleanupError logs a failed sweep. Close cancels the sweep's context to abandon it, an ordinary shutdown, and
// SurrealDB 3 reports a table no write has created yet as missing, which leaves nothing to sweep.
func (s *Storage) logCleanupError(err error) {
	if errors.Is(err, context.Canceled) || isTableNotFoundError(err, s.table) {
		return
	}
	log.Printf("surrealdb: expiry cleanup failed: %v", err)
}

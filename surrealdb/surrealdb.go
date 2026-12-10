package surrealdb

import (
	"context"
	"encoding/json"
	"errors"
	"log"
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

// maxReconnectDelay caps the client's backoff between attempts to restore a lost connection.
const maxReconnectDelay = 10 * time.Second

// callTimeout bounds an operation whose context has no deadline; it is the client's own limit for a response.
const callTimeout = 30 * time.Second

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

	token, err := db.SignIn(ctx, authData)
	if err != nil {
		closeOwned()
		panic(err)
	}

	if err = db.Authenticate(ctx, token); err != nil {
		closeOwned()
		panic(err)
	}

	if err = db.Use(ctx, cfg.Namespace, cfg.Database); err != nil {
		closeOwned()
		panic(err)
	}

	// On a new connection the client restores the session with the token of this sign-in, and leaves it signed
	// out once that token has expired, so every later call would be refused; it reports what it could not restore.
	stopStatus := db.OnStatus(func(ev surrealdb.StatusEvent) {
		if ev.Status == surrealdb.StatusConnected && ev.Err != nil {
			signInAgain(db, authData, cfg.Namespace, cfg.Database)
		}
	})

	storage := newStorage(db, true, cfg)
	storage.stopStatus = stopStatus
	return storage
}

// signInAgain repeats the sign-in of NewWithContext on a connection the client could not restore the session on.
// Calls made in between are refused.
func signInAgain(db *surrealdb.DB, authData *surrealdb.Auth, namespace, database string) {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()

	token, err := db.SignIn(ctx, authData)
	if err == nil {
		err = db.Authenticate(ctx, token)
	}
	if err == nil {
		err = db.Use(ctx, namespace, database)
	}
	if err != nil && !errors.Is(err, surrealdb.ErrClientClosed) {
		log.Printf("surrealdb: signing in again after a reconnect failed: %v", err)
	}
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
	ctx, cancel := withCallTimeout(ctx)
	defer cancel()

	err := s.retryConflict(ctx, func() error {
		// A statement rather than the delete method, which answers with every record it removed: the whole table,
		// values included.
		_, err := surrealdb.Query[any](
			ctx,
			s.db,
			"DELETE type::table($table) RETURN NONE",
			map[string]any{"table": s.table},
		)
		return err
	})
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

// cleanupExpired deletes expired keys server-side: select-then-delete costs a round trip per key and could drop a refreshed record.
func (s *Storage) cleanupExpired(ctx context.Context) {
	ctx, cancel := withCallTimeout(ctx)
	defer cancel()

	// The table is bound through type::table, not spliced: a name needing escaping silently stopped cleanup.
	if _, err := surrealdb.Query[any](
		ctx,
		s.db,
		"DELETE type::table($table) WHERE exp != 0 AND exp <= $now",
		map[string]any{"table": s.table, "now": time.Now().Unix()},
	); err != nil {
		// Close cancels ctx to abandon a sweep, so this is an ordinary shutdown rather than a cleanup failure.
		if errors.Is(err, context.Canceled) {
			return
		}
		log.Printf("surrealdb: expiry cleanup failed: %v", err)
	}
}

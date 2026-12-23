package cassandra

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gocql/gocql"
)

var (
	// Deprecated: Get reports a miss as nil, nil per the storage interface; kept so callers still compile.
	ErrNotFound = fmt.Errorf("key not found")
	// Deprecated: Get reports an expired entry as a miss, nil, nil; kept so callers still compile.
	ErrKeyExpired = fmt.Errorf("key expired")
)

// ErrClosed is returned by every operation attempted after Close; a borrowed session stays open, so the latch is the only signal.
var ErrClosed = errors.New("cassandra: storage is closed")

// ErrInvalidKey is returned by Set for a key the text key column cannot store.
var ErrInvalidKey = errors.New("cassandra: key must be valid UTF-8 and at most 65535 bytes long")

// maxKeyLen is the largest partition key Cassandra accepts.
const maxKeyLen = 65535

// Storage represents a Cassandra storage implementation
type Storage struct {
	closed      atomic.Bool
	cluster     *gocql.ClusterConfig
	session     *gocql.Session
	keyspace    string
	table       string
	ownsSession bool

	// gocql prepares a statement once per text, so these stay the same on every call.
	cqlSelect    string
	cqlInsert    string
	cqlInsertTTL string
	cqlDelete    string
}

// newStorage returns a storage for the table, without a session yet.
func newStorage(keyspace, table string) *Storage {
	name := keyspace + "." + table
	insert := "INSERT INTO " + name + " (key,value,expires_at) VALUES (?,?,?)"
	return &Storage{
		keyspace:  keyspace,
		table:     table,
		cqlSelect: "SELECT value,expires_at FROM " + name + " WHERE key=?",
		// Not a TTL of 0, which would override a default TTL set on the table.
		cqlInsert:    insert,
		cqlInsertTTL: insert + " USING TTL ?",
		cqlDelete:    "DELETE FROM " + name + " WHERE key=?",
	}
}

// isValidKey reports whether the text key column can hold key; Cassandra answers any other with an error, a lookup included.
func isValidKey(key string) bool {
	return key != "" && len(key) <= maxKeyLen && utf8.ValidString(key)
}

// validateIdentifier checks if an identifier is valid
func validateIdentifier(name, identifierType string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("invalid %s name: cannot be empty", identifierType)
	}

	// Check for invalid characters
	if strings.ContainsAny(name, " \t\n\r\f\v") {
		return "", fmt.Errorf("invalid %s name: cannot contain whitespace", identifierType)
	}

	// Check for SQL injection attempts and special characters
	if strings.ContainsAny(name, ";'\"-.") {
		return "", fmt.Errorf("invalid %s name: cannot contain special characters", identifierType)
	}

	// Check for unicode characters
	for _, r := range name {
		if r > unicode.MaxASCII {
			return "", fmt.Errorf("invalid %s name: cannot contain unicode characters", identifierType)
		}
	}

	// Only allow alphanumeric characters and underscores
	for _, r := range name {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
			return "", fmt.Errorf("invalid %s name: can only contain letters, numbers, and underscores", identifierType)
		}
	}

	return name, nil
}

// validatedConfig applies the defaults and validates the identifiers every constructor interpolates
// into its statements.
func validatedConfig(cnfg Config) (cfg Config, keyspace, table string, err error) {
	cfg = configDefault(cnfg)

	keyspace, err = validateIdentifier(cfg.Keyspace, "keyspace")
	if err != nil {
		return Config{}, "", "", err
	}
	table, err = validateIdentifier(cfg.Table, "table")
	if err != nil {
		return Config{}, "", "", err
	}

	return cfg, keyspace, table, nil
}

// New creates a new Cassandra storage instance
func New(cnfg Config) (*Storage, error) {
	cfg, keyspace, table, err := validatedConfig(cnfg)
	if err != nil {
		return nil, err
	}

	// Create cluster config
	cluster := gocql.NewCluster(cfg.Hosts...)

	// Safe check for SSL options
	if cfg.SslOpts != nil {
		cluster.SslOpts = cfg.SslOpts
	}

	cluster.Consistency = cfg.Consistency
	cluster.ConnectTimeout = cfg.ConnectTimeout
	cluster.RetryPolicy = &gocql.SimpleRetryPolicy{NumRetries: cfg.MaxRetries}
	cluster.PoolConfig = poolConfig(cfg)

	// Create storage instance
	storage := newStorage(keyspace, table)
	storage.cluster = cluster
	storage.ownsSession = true

	// Initialize keyspace
	if err := storage.createOrVerifyKeySpace(cfg.Reset); err != nil {
		return nil, fmt.Errorf("cassandra storage init: %w", err)
	}

	return storage, nil
}

// poolConfig returns the pool configuration for the session New opens. gocql does not support one host
// selection policy in several sessions, so the default policy is built afresh for each storage rather
// than taken from ConfigDefault; a policy the caller configured is used as given.
func poolConfig(cfg Config) gocql.PoolConfig {
	var pool gocql.PoolConfig
	if cfg.PoolConfig != nil {
		pool = *cfg.PoolConfig
	}
	if pool.HostSelectionPolicy == nil || pool.HostSelectionPolicy == defaultHostSelectionPolicy {
		pool.HostSelectionPolicy = gocql.TokenAwareHostPolicy(gocql.RoundRobinHostPolicy())
	}
	return pool
}

// NewFromConnection creates a Cassandra storage on an existing session, which stays the caller's to close.
// The keyspace has to exist already; only the table is created. Only the Keyspace, Table and Reset options
// are read: Consistency, ConnectTimeout, MaxRetries, PoolConfig and SslOpts shape a cluster this driver
// would build itself, so on a borrowed session they are fixed by the session and ignored here.
func NewFromConnection(session *gocql.Session, cnfg Config) (*Storage, error) {
	if session == nil {
		return nil, errors.New("cassandra: session cannot be nil")
	}

	cfg, keyspace, table, err := validatedConfig(cnfg)
	if err != nil {
		return nil, err
	}

	storage := newStorage(keyspace, table)
	storage.session = session

	// Only this storage's own table is dropped: the keyspace is the caller's, and schema_info is a
	// name this driver never creates, so dropping it here could only take out someone else's table.
	if cfg.Reset {
		if err := storage.dropDataTable(); err != nil {
			return nil, fmt.Errorf("cassandra storage init: %w", err)
		}
	}

	if err := storage.createDataTable(); err != nil {
		return nil, fmt.Errorf("cassandra storage init: %w", err)
	}

	return storage, nil
}

// createOrVerifyKeySpace ensures the keyspace and table exist with proper keyspace
func (s *Storage) createOrVerifyKeySpace(reset bool) error {
	// Clone the original cluster config and set system keyspace. The clone gets a host selection
	// policy of its own, as gocql cannot share the cluster's with a second session.
	systemCluster := *s.cluster
	systemCluster.Keyspace = "system"
	systemCluster.PoolConfig = gocql.PoolConfig{
		HostSelectionPolicy: gocql.TokenAwareHostPolicy(gocql.RoundRobinHostPolicy()),
	}

	// Connect to the system keyspace
	systemSession, err := systemCluster.CreateSession()
	if err != nil {
		return fmt.Errorf("failed to connect to system keyspace: %w", err)
	}
	defer systemSession.Close()

	// Create keyspace if not exists
	err = s.ensureKeyspace(systemSession)
	if err != nil {
		return fmt.Errorf("failed to ensure keyspace exists: %w", err)
	}

	// Now connect to our keyspace
	s.cluster.Keyspace = s.keyspace
	session, err := s.cluster.CreateSession()
	if err != nil {
		return fmt.Errorf("failed to connect to keyspace %s: %w", s.keyspace, err)
	}
	s.session = session

	// New returns nil when this fails, so nothing can close the session afterwards; release it here.
	closeOwned := func() {
		session.Close()
		s.session = nil
	}

	// Drop the data table if reset is requested; as in NewFromConnection, nothing else in the keyspace is ours
	if reset {
		if err := s.dropDataTable(); err != nil {
			closeOwned()
			return err
		}
	}

	// Create data table if necessary
	if err := s.createDataTable(); err != nil {
		closeOwned()
		return err
	}

	return nil
}

// ensureKeyspace creates the keyspace if it doesn't exist
func (s *Storage) ensureKeyspace(systemSession *gocql.Session) error {
	// Check if keyspace exists
	var count int
	if err := systemSession.Query(
		"SELECT COUNT(*) FROM system_schema.keyspaces WHERE keyspace_name = ?",
		s.keyspace,
	).Scan(&count); err != nil {
		return err
	}

	// Create keyspace if it doesn't exist
	if count == 0 {
		query := fmt.Sprintf(
			"CREATE KEYSPACE %s WITH REPLICATION = {'class': 'SimpleStrategy', 'replication_factor': 1}",
			s.keyspace,
		)
		if err := systemSession.Query(query).Exec(); err != nil {
			return err
		}
	}

	return nil
}

// createDataTable creates the data table for key-value storage
func (s *Storage) createDataTable() error {
	// Create table with proper escaping
	query := fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS %s.%s (
			key text PRIMARY KEY,
			value blob,
			expires_at timestamp
		)
	`, s.keyspace, s.table)

	return s.exec(context.Background(), query)
}

// dropDataTable drops the key-value table alone, leaving the rest of the keyspace untouched.
func (s *Storage) dropDataTable() error {
	query := fmt.Sprintf("DROP TABLE IF EXISTS %s.%s", s.keyspace, s.table)
	return s.exec(context.Background(), query)
}

// exec runs a statement that returns no rows.
func (s *Storage) exec(ctx context.Context, stmt string, args ...any) error {
	query := s.session.Query(stmt, args...).WithContext(ctx)
	defer query.Release()
	return query.Exec()
}

// maxTTLSeconds is the largest TTL Cassandra accepts, 20 years, which also fits a 32 bit int.
const maxTTLSeconds = 20 * 365 * 24 * 60 * 60

// ttlSeconds rounds d up to whole seconds: a TTL of 0 means "no TTL", so truncating would disable expiry.
func ttlSeconds(d time.Duration) int {
	// Computed as int64 and clamped: int is 32 bit on some builds, and Cassandra rejects more anyway.
	secs := int64(d / time.Second)
	if d%time.Second != 0 {
		secs++
	}
	return int(min(secs, maxTTLSeconds))
}

// SetWithContext stores a key-value pair with optional expiration with context support
func (s *Storage) SetWithContext(ctx context.Context, key string, value []byte, exp time.Duration) error {
	if s.closed.Load() {
		return ErrClosed
	}
	// An empty key or value is ignored; the key is a bound parameter, so validating it only rejected ordinary keys.
	if len(key) == 0 || len(value) == 0 {
		return nil
	}
	// Refused here is only what Cassandra refuses for the text column: bytes that are not UTF-8, or too many.
	if !isValidKey(key) {
		return ErrInvalidKey
	}

	// An expiration at or below zero means none, so the configured default is not substituted here.
	if exp <= 0 {
		return s.exec(ctx, s.cqlInsert, key, value, nil)
	}

	// Derive both from the clamped TTL, so the column and Cassandra's own expiry cannot disagree.
	ttl := ttlSeconds(exp)
	expiresAt := time.Now().Add(time.Duration(ttl) * time.Second)
	return s.exec(ctx, s.cqlInsertTTL, key, value, expiresAt, ttl)
}

// Set stores a key-value pair with optional expiration
func (s *Storage) Set(key string, value []byte, exp time.Duration) error {
	return s.SetWithContext(context.Background(), key, value, exp)
}

// GetWithContext retrieves a value by key with context support.
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}
	// A key the column cannot hold was never stored, so it is a miss rather than the server's error.
	if !isValidKey(key) {
		return nil, nil
	}
	query := s.session.Query(s.cqlSelect, key).WithContext(ctx)
	defer query.Release()

	var (
		value     []byte
		expiresAt time.Time
	)
	if err := query.Scan(&value, &expiresAt); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}

	// Check if the key has expired
	if !expiresAt.IsZero() && time.Now().After(expiresAt) {
		// Not deleted here: that would drop a concurrent Set, and the TTL reclaims the row anyway.
		return nil, nil
	}

	return value, nil
}

// Get retrieves a value by key.
func (s *Storage) Get(key string) ([]byte, error) {
	return s.GetWithContext(context.Background(), key)
}

// DeleteWithContext removes a key from storage with context support.
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error {
	if s.closed.Load() {
		return ErrClosed
	}
	if !isValidKey(key) {
		return nil
	}
	return s.exec(ctx, s.cqlDelete, key)
}

// Delete removes a key from storage.
func (s *Storage) Delete(key string) error {
	// Use the context-free version
	return s.DeleteWithContext(context.Background(), key)
}

// ResetWithContext clears all keys from storage with context support.
func (s *Storage) ResetWithContext(ctx context.Context) error {
	if s.closed.Load() {
		return ErrClosed
	}
	// Use direct TRUNCATE query with proper escaping
	query := fmt.Sprintf("TRUNCATE TABLE %s.%s", s.keyspace, s.table)
	return s.exec(ctx, query)
}

// Reset clears all keys from storage.
func (s *Storage) Reset() error {
	// Use the context-free version
	return s.ResetWithContext(context.Background())
}

// Conn returns the underlying gocql session.
func (s *Storage) Conn() *gocql.Session {
	return s.session
}

// Close closes the session once unless it came from NewFromConnection; gocql panics on a double close. The error satisfies storage.Storage and is always nil.
func (s *Storage) Close() error {
	// One CAS carries both facts the close needs: that the storage is now closed, and that this
	// is the call that gets to close the session, which gocql answers with a panic if done twice.
	if s.closed.CompareAndSwap(false, true) && s.session != nil && s.ownsSession {
		s.session.Close()
	}

	return nil
}

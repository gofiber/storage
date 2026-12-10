package scylladb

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

// ErrClosed is returned by every operation attempted after Close; a borrowed session stays open, so the latch is the only signal.
var ErrClosed = errors.New("scylladb: storage is closed")

// ErrInvalidKey is returned by Set for a key the text key column cannot store.
var ErrInvalidKey = errors.New("scylladb: key must be valid UTF-8 and at most 65535 bytes long")

// maxKeyLen is the most a partition key can hold: its length is stored in 16 bits.
const maxKeyLen = 65535

// Storage interface that is implemented by storage providers
type Storage struct {
	closed    atomic.Bool
	session   *gocql.Session
	tableName string

	selectQuery string
	insertQuery string
	deleteQuery string
	resetQuery  string

	ownsSession bool

	// consistency is the level of every data statement; nil leaves the level the session was opened with.
	consistency *gocql.Consistency
}

var (
	errCheckSchema = errors.New("the `value` row has an incorrect data type. " +
		"The message should be BLOB, but it is instead %s. This could lead to encoding-related issues if the database is not migrated (refer to https://github.com/gofiber/storage/blob/main/MIGRATE.md)")
	errKeyspace         = errors.New(`keyspace cannot be empty`)
	createKeyspaceQuery = `CREATE KEYSPACE IF NOT EXISTS %s WITH replication = {'class': 'SimpleStrategy', 'replication_factor': 1};`
	dropQuery           = `DROP TABLE IF EXISTS %s.%s;`
	createTableQuery    = `CREATE TABLE IF NOT EXISTS %s.%s (key TEXT PRIMARY KEY, value BLOB)`
	checkSchemaQuery    = `SELECT type FROM system_schema.columns WHERE keyspace_name = '%s' AND table_name = '%s' AND column_name = 'value';`
	selectQuery         = `SELECT value FROM %s.%s WHERE key = ?`
	insertQuery         = `INSERT INTO %s.%s (key, value) VALUES (?, ?) USING TTL ?`
	deleteQuery         = `DELETE FROM %s.%s WHERE key = ?`
	resetQuery          = `TRUNCATE %s.%s`
)

// isValidKey reports whether the text key column can hold key; ScyllaDB answers any other with an error, a lookup included.
func isValidKey(key string) bool {
	return key != "" && len(key) <= maxKeyLen && utf8.ValidString(key)
}

// validateIdentifier checks name is safe to interpolate: CQL cannot bind a keyspace or table as a placeholder.
func validateIdentifier(name, identifierType string) error {
	if name == "" {
		return fmt.Errorf("scylladb: invalid %s name: cannot be empty", identifierType)
	}

	for i, r := range name {
		if r > unicode.MaxASCII {
			return fmt.Errorf("scylladb: invalid %s name: cannot contain unicode characters", identifierType)
		}
		// An unquoted CQL identifier is [a-zA-Z][a-zA-Z0-9_]*, so a leading digit would pass here and fail on the server.
		if i == 0 && !unicode.IsLetter(r) {
			return fmt.Errorf("scylladb: invalid %s name %q: must start with a letter", identifierType, name)
		}
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
			return fmt.Errorf("scylladb: invalid %s name %q: can only contain letters, numbers, and underscores", identifierType, name)
		}
	}

	return nil
}

// NewFromConnection creates a new storage on an existing session, which stays the caller's to close.
// It is the same as setting Config.Session.
func NewFromConnection(session *gocql.Session, config ...Config) *Storage {
	if session == nil {
		panic("scylladb: nil session")
	}

	var cfg Config
	if len(config) > 0 {
		cfg = config[0]
	}
	cfg.Session = session

	return New(cfg)
}

// New creates a new storage
func New(config ...Config) *Storage {
	var err error
	var session *gocql.Session
	var consistency *gocql.Consistency

	// Set default config
	cfg := configDefault(config...)

	if len(strings.TrimSpace(cfg.Keyspace)) == 0 {
		panic(errKeyspace)
	}

	// Both names are interpolated into every statement below, so check them before any are built.
	if err := validateIdentifier(cfg.Keyspace, "keyspace"); err != nil {
		panic(err)
	}
	// The names are not quoted, so CQL folds them to lower case: a keyspace with upper-case letters, such as
	// one a session was bound to, would be created as another keyspace than the one the schema check reads.
	if cfg.Keyspace != strings.ToLower(cfg.Keyspace) {
		panic(fmt.Errorf("scylladb: invalid keyspace name %q: must be lower case", cfg.Keyspace))
	}
	if err := validateIdentifier(cfg.Table, "table"); err != nil {
		panic(err)
	}

	if cfg.Session == nil {
		// Create a new cluster
		cluster := gocql.NewCluster(cfg.Hosts...)
		cluster.Consistency = gocql.ParseConsistency(cfg.Consistency)
		cluster.Port = cfg.Port
		cluster.DisableInitialHostLookup = cfg.DisableInitialHostLookup

		// Set credentials if provided
		if len(strings.TrimSpace(cfg.Username)) > 0 && len(strings.TrimSpace(cfg.Password)) > 0 {
			cluster.Authenticator = gocql.PasswordAuthenticator{
				Username: cfg.Username,
				Password: cfg.Password,
			}
		}

		// Set cfg.SslOpts if provided.
		if cfg.SslOpts != nil {
			cluster.SslOpts = cfg.SslOpts
		}

		// Create session
		session, err = cluster.CreateSession()
		if err != nil {
			panic(err)
		}
	} else {
		// Set session if provided
		session = cfg.Session

		// The session carries its owner's level, so a level configured here is set on each statement.
		if cfg.Consistency != "" {
			level := gocql.ParseConsistency(cfg.Consistency)
			consistency = &level
		}
	}

	// A caller-supplied session stays theirs to close, even when initialization fails.
	ownsSession := cfg.Session == nil
	closeOwned := func() {
		if ownsSession {
			session.Close()
		}
	}

	// Create keyspace if it does not exist
	if err = session.Query(fmt.Sprintf(createKeyspaceQuery, cfg.Keyspace)).Exec(); err != nil {
		closeOwned()
		panic(err)
	}

	// Drop table if reset is true
	if cfg.Reset {
		if err = session.Query(fmt.Sprintf(dropQuery, cfg.Keyspace, cfg.Table)).Exec(); err != nil {
			closeOwned()
			panic(err)
		}
	}

	// Create the storage
	store := &Storage{
		session:     session,
		ownsSession: ownsSession,
		consistency: consistency,
		tableName:   cfg.Table,
		selectQuery: fmt.Sprintf(selectQuery, cfg.Keyspace, cfg.Table),
		insertQuery: fmt.Sprintf(insertQuery, cfg.Keyspace, cfg.Table),
		deleteQuery: fmt.Sprintf(deleteQuery, cfg.Keyspace, cfg.Table),
		resetQuery:  fmt.Sprintf(resetQuery, cfg.Keyspace, cfg.Table),
	}

	// Create table if not exists
	if err = store.createTableIfNotExists(cfg.Keyspace); err != nil {
		closeOwned()
		panic(err)
	}

	// checkSchema panics on a mismatch, so release a session this driver opened on the way out.
	func() {
		defer func() {
			if r := recover(); r != nil {
				closeOwned()
				panic(r)
			}
		}()
		store.checkSchema(cfg.Keyspace)
	}()

	return store // Return storage
}

func (s *Storage) createTableIfNotExists(keyspace string) error {
	// Create table if not exists
	query := fmt.Sprintf(createTableQuery, keyspace, s.tableName)
	if err := s.session.Query(query).Exec(); err != nil {
		return err
	}
	return nil
}

func (s *Storage) checkSchema(keyspace string) {
	// Check schema for value column type (should be blob)
	var dataType string
	query := fmt.Sprintf(checkSchemaQuery, keyspace, s.tableName)
	if err := s.session.Query(query).Scan(&dataType); err != nil {
		panic(err)
	}

	if dataType != "blob" {
		panic(fmt.Errorf(errCheckSchema.Error(), dataType))
	}
}

// query builds a data statement at the configured consistency level.
func (s *Storage) query(ctx context.Context, stmt string, values ...any) *gocql.Query {
	q := s.session.Query(stmt, values...).WithContext(ctx)
	if s.consistency != nil {
		q.SetConsistency(*s.consistency)
	}
	return q
}

// GetWithContext retrieves a value by key with context
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}
	// A key the column cannot hold was never stored, so it is a miss rather than the server's error.
	if !isValidKey(key) {
		return nil, nil
	}
	var value []byte
	if err := s.query(ctx, s.selectQuery, key).Scan(&value); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return value, nil
}

// Get retrieves a value by key
func (s *Storage) Get(key string) ([]byte, error) {
	return s.GetWithContext(context.Background(), key)
}

// maxTTLSeconds is the largest TTL ScyllaDB accepts, 20 years, which also fits a 32 bit int.
const maxTTLSeconds = 20 * 365 * 24 * 60 * 60

// SetWithContext sets a value by key with context
func (s *Storage) SetWithContext(ctx context.Context, key string, value []byte, expire time.Duration) error {
	if s.closed.Load() {
		return ErrClosed
	}
	// An empty key or value is ignored; storing one persisted a row nothing could read back.
	if len(key) == 0 || len(value) == 0 {
		return nil
	}
	// Refused here is only what ScyllaDB refuses for the text column: bytes that are not UTF-8, or too many.
	if !isValidKey(key) {
		return ErrInvalidKey
	}

	var expiration int
	if expire > 0 {
		// TTLs are whole seconds and 0 means "no TTL", so round up, clamped as int64 against a 32 bit int.
		secs := int64(expire / time.Second)
		if expire%time.Second != 0 {
			secs++
		}
		expiration = int(min(secs, maxTTLSeconds))
	}
	return s.query(ctx, s.insertQuery, key, value, expiration).Exec()
}

// Set sets a value by key
func (s *Storage) Set(key string, value []byte, expire time.Duration) error {
	return s.SetWithContext(context.Background(), key, value, expire)
}

// DeleteWithContext removes a value by key with context
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error {
	if s.closed.Load() {
		return ErrClosed
	}
	if !isValidKey(key) {
		return nil
	}
	return s.query(ctx, s.deleteQuery, key).Exec()
}

// Delete removes a value by key
func (s *Storage) Delete(key string) error {
	return s.DeleteWithContext(context.Background(), key)
}

// ResetWithContext resets all values with context
func (s *Storage) ResetWithContext(ctx context.Context) error {
	if s.closed.Load() {
		return ErrClosed
	}
	return s.query(ctx, s.resetQuery).Exec()
}

// Reset resets all values
func (s *Storage) Reset() error {
	return s.ResetWithContext(context.Background())
}

// Close closes the session unless it came from Config.Session; safe to call more than once.
func (s *Storage) Close() error {
	// One CAS carries both facts the close needs: that the storage is now closed, and that this
	// is the call that gets to close the session, which gocql answers with a panic if done twice.
	if s.closed.CompareAndSwap(false, true) && s.ownsSession {
		s.session.Close()
	}

	return nil
}

// Conn returns the underlying gocql session
func (s *Storage) Conn() *gocql.Session {
	return s.session
}

package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrClosed is returned by every operation attempted after Close; a borrowed pool stays open, so the latch is the only signal.
var ErrClosed = errors.New("postgres: storage is closed")

// ErrInvalidKey is returned by Set for a key the text key column cannot hold: one with a NUL byte, or one the
// database cannot take as text in its encoding (in a UTF8 database, anything that is not valid UTF-8).
var ErrInvalidKey = errors.New("postgres: key cannot be stored as text in this database")

// hasNUL reports a key with a NUL byte, which a text column holds in no encoding. Such a key is caught before it
// is sent: with the simple protocol, which a borrowed pool may use, the key is written into the query text, and a
// NUL byte there cuts the message short, which the server refuses as a protocol violation.
func hasNUL(key string) bool {
	return strings.IndexByte(key, 0) >= 0
}

// isInvalidKey reports the server's refusal to take the key as text, invalid_byte_sequence (22021) or
// untranslatable_character (22P05). Which keys a database refuses depends on its encoding, so the server decides;
// the key is the only text parameter of the statements that use this.
func isInvalidKey(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && (pgErr.Code == "22021" || pgErr.Code == "22P05")
}

// Storage interface that is implemented by storage providers
type Storage struct {
	closed     atomic.Bool
	db         *pgxpool.Pool
	ownsDB     bool
	gcInterval time.Duration
	done       chan struct{}
	stopped    chan struct{}
	closeOnce  sync.Once

	sqlSelect string
	sqlInsert string
	sqlDelete string
	sqlReset  string
	sqlGC     string
}

var (
	checkSchemaMsg = "The `%s` row has an incorrect data type. " +
		"It should be %s but is instead %s. This will cause encoding-related panics if the DB is not migrated (see https://github.com/gofiber/storage/blob/main/MIGRATE.md)."
	dropQuery             = `DROP TABLE IF EXISTS %s;`
	currentSchemaQuery    = `SELECT current_schema();`
	checkTableExistsQuery = `SELECT COUNT(table_name)
		FROM information_schema.tables
		WHERE table_schema = $1
		AND table_name = $2;`
	migrateKeyColumnQuery = `ALTER TABLE %s ALTER COLUMN k TYPE TEXT;`
	createTableQuery      = `CREATE %s %s (
			k  TEXT PRIMARY KEY NOT NULL DEFAULT '',
			v  BYTEA NOT NULL,
			e  BIGINT NOT NULL DEFAULT '0'
		);`
	createIndexQuery = `CREATE INDEX IF NOT EXISTS %s ON %s (e);`
	checkSchemaQuery = `SELECT column_name, data_type
		FROM information_schema.columns
		WHERE table_schema = $1
			AND table_name = $2
			AND column_name IN ('k','v','e');`
	checkSchemaTargetDataType = map[string]string{
		"k": "text",
		"v": "bytea",
		"e": "bigint",
	}
)

func createTableType(unlogged bool) string {
	if unlogged {
		return "UNLOGGED TABLE"
	}

	return "TABLE"
}

func buildIndexName(schema, tableName string) string {
	hash := sha256.Sum256([]byte(schema + "." + tableName + ".e"))
	return "idx_e_" + hex.EncodeToString(hash[:6])
}

// New creates a new storage using context.Background() for initialization.
func New(config ...Config) *Storage {
	return NewWithContext(context.Background(), config...)
}

// NewFromConnection creates a new storage on an existing pool, which stays the caller's to close,
// using context.Background() for initialization. It is the same as setting Config.DB.
func NewFromConnection(db *pgxpool.Pool, config ...Config) *Storage {
	return NewFromConnectionWithContext(context.Background(), db, config...)
}

// NewFromConnectionWithContext creates a new storage on an existing pool, which stays the caller's to
// close, using ctx for the initialization operations (ping and schema setup/reset).
func NewFromConnectionWithContext(ctx context.Context, db *pgxpool.Pool, config ...Config) *Storage {
	if db == nil {
		panic("postgres: nil pool")
	}

	var cfg Config
	if len(config) > 0 {
		cfg = config[0]
	}
	cfg.DB = db

	return NewWithContext(ctx, cfg)
}

// NewWithContext creates a new storage, using ctx for the initialization
// operations (connection pool creation, ping, and schema setup/reset).
func NewWithContext(ctx context.Context, config ...Config) *Storage {
	// Set default config
	cfg := configDefault(config...)

	// A caller-supplied pool stays theirs to close, even when initialization fails.
	var err error
	db := cfg.DB
	ownsDB := db == nil
	if ownsDB {
		db, err = pgxpool.New(ctx, cfg.getDSN())
		if err != nil {
			panic(err)
		}
	}

	closeOwned := func() {
		if ownsDB {
			db.Close()
		}
	}

	// Ping database
	if err := db.Ping(ctx); err != nil {
		closeOwned()
		panic(err)
	}

	// Parse out schema in config, if provided; otherwise the table follows the connection's search_path
	schema, tableName, err := splitTableName(ctx, db, cfg.Table)
	if err != nil {
		closeOwned()
		panic(err)
	}
	fullTableName := pgx.Identifier([]string{schema, tableName}).Sanitize()
	indexName := pgx.Identifier([]string{buildIndexName(schema, tableName)}).Sanitize()

	// Drop table if set to true
	if cfg.Reset {
		if _, err := db.Exec(ctx, fmt.Sprintf(dropQuery, fullTableName)); err != nil {
			closeOwned()
			panic(err)
		}
	}

	// Determine if table exists
	tableExists := false
	row := db.QueryRow(ctx, checkTableExistsQuery, schema, tableName)
	var count int
	if err := row.Scan(&count); err != nil {
		closeOwned()
		panic(err)
	}
	tableExists = count > 0

	// Init database queries
	if !tableExists {
		for _, query := range []string{
			fmt.Sprintf(createTableQuery, createTableType(cfg.Unlogged), fullTableName),
			fmt.Sprintf(createIndexQuery, indexName, fullTableName),
		} {
			if _, err := db.Exec(ctx, query); err != nil {
				closeOwned()
				panic(err)
			}
		}
	} else {
		// Migrate existing tables: widen k from VARCHAR(64) to TEXT.
		var kDataType string
		const kTypeQuery = `SELECT data_type FROM information_schema.columns
			WHERE table_schema = $1 AND table_name = $2 AND column_name = 'k';`
		if err := db.QueryRow(ctx, kTypeQuery, schema, tableName).Scan(&kDataType); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			closeOwned()
			panic(err)
		}
		if kDataType == "character varying" {
			if _, err := db.Exec(ctx, fmt.Sprintf(migrateKeyColumnQuery, fullTableName)); err != nil {
				closeOwned()
				panic(err)
			}
		}
	}

	// Create storage
	store := &Storage{
		db:         db,
		ownsDB:     ownsDB,
		gcInterval: cfg.GCInterval,
		done:       make(chan struct{}),
		stopped:    make(chan struct{}),
		sqlSelect:  fmt.Sprintf(`SELECT v, e FROM %s WHERE k=$1;`, fullTableName),
		// The alias keeps a table that is itself named excluded apart from the EXCLUDED row.
		sqlInsert: fmt.Sprintf("INSERT INTO %s AS t (k, v, e) VALUES ($1, $2, $3) ON CONFLICT (k) DO UPDATE SET v = EXCLUDED.v, e = EXCLUDED.e", fullTableName),
		sqlDelete: fmt.Sprintf("DELETE FROM %s WHERE k=$1", fullTableName),
		sqlReset:  fmt.Sprintf("TRUNCATE TABLE %s;", fullTableName),
		sqlGC:     fmt.Sprintf("DELETE FROM %s WHERE e <= $1 AND e != 0", fullTableName),
	}

	// checkSchema panics on a mismatch, so release a pool this driver opened on the way out.
	func() {
		defer func() {
			if r := recover(); r != nil {
				closeOwned()
				panic(r)
			}
		}()
		store.checkSchema(ctx, schema, tableName)
	}()

	// Start garbage collector
	go store.gcTicker()

	return store
}

// GetWithContext gets value by key with context
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}
	if len(key) <= 0 || hasNUL(key) {
		return nil, nil
	}
	row := s.db.QueryRow(ctx, s.sqlSelect, key)
	// Add db response to data
	var (
		data []byte
		exp  int64 = 0
	)
	if err := row.Scan(&data, &exp); err != nil {
		// A key the column cannot hold was never stored, so it is a miss rather than the server's error.
		if errors.Is(err, pgx.ErrNoRows) || isInvalidKey(err) {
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

// SetWithContext sets key with value
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	if s.closed.Load() {
		return ErrClosed
	}
	// Ain't Nobody Got Time For That
	if len(key) <= 0 || len(val) <= 0 {
		return nil
	}
	if hasNUL(key) {
		return ErrInvalidKey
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
	_, err := s.db.Exec(ctx, s.sqlInsert, key, val, expSeconds)
	if isInvalidKey(err) {
		return ErrInvalidKey
	}
	return err
}

// Set sets key with value
func (s *Storage) Set(key string, val []byte, exp time.Duration) error {
	return s.SetWithContext(context.Background(), key, val, exp)
}

// DeleteWithContext deletes entry by key
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error {
	if s.closed.Load() {
		return ErrClosed
	}
	// Ain't Nobody Got Time For That
	if len(key) <= 0 || hasNUL(key) {
		return nil
	}
	_, err := s.db.Exec(ctx, s.sqlDelete, key)
	if isInvalidKey(err) {
		return nil
	}
	return err
}

// Delete deletes entry by key
func (s *Storage) Delete(key string) error {
	return s.DeleteWithContext(context.Background(), key)
}

// ResetWithContext resets all entries with context, including unexpired ones
func (s *Storage) ResetWithContext(ctx context.Context) error {
	if s.closed.Load() {
		return ErrClosed
	}
	_, err := s.db.Exec(ctx, s.sqlReset)
	return err
}

// Reset resets all entries, including unexpired ones
func (s *Storage) Reset() error {
	return s.ResetWithContext(context.Background())
}

// Close stops the collector and closes the pool unless it came from Config.DB; safe to call more than once.
func (s *Storage) Close() error {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		close(s.done)
		<-s.stopped
		if s.ownsDB {
			s.db.Close()
		}
	})
	return nil
}

// Return database client
func (s *Storage) Conn() *pgxpool.Pool {
	return s.db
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
	_, _ = s.db.Exec(ctx, s.sqlGC, t.Unix())
}

// splitTableName returns the schema and name of table; an unqualified table belongs to the connection's
// current schema (the first existing schema of its search_path), where PostgreSQL itself creates it, not to "public".
func splitTableName(ctx context.Context, db *pgxpool.Pool, table string) (string, string, error) {
	if schema, name, ok := strings.Cut(table, "."); ok {
		// A third part was dropped once, so the storage used another table than the one named; refuse it.
		if schema == "" || name == "" || strings.Contains(name, ".") {
			return "", "", fmt.Errorf("postgres: invalid table %q: name it as table or schema.table", table)
		}
		return schema, name, nil
	}

	var schema *string
	if err := db.QueryRow(ctx, currentSchemaQuery).Scan(&schema); err != nil {
		return "", "", err
	}
	if schema == nil {
		return "", "", fmt.Errorf("postgres: no schema of the connection's search_path exists to hold table %s; create it or set Config.Table to schema.table", table)
	}

	return *schema, table, nil
}

func (s *Storage) checkSchema(ctx context.Context, schema, tableName string) {
	rows, err := s.db.Query(ctx, checkSchemaQuery, schema, tableName)
	if err != nil {
		panic(err)
	}
	defer rows.Close()

	data := make(map[string]string)

	rowCount := 0
	for rows.Next() {
		var columnName, dataType string
		if err := rows.Scan(&columnName, &dataType); err != nil {
			panic(err)
		}
		data[columnName] = dataType
		rowCount++
	}
	if rowCount == 0 {
		panic(fmt.Errorf("table %s does not exist", tableName))
	}
	for columnName, dataType := range checkSchemaTargetDataType {
		dt, ok := data[columnName]
		if !ok {
			panic(fmt.Errorf("required column %s does not exist in table %s", columnName, tableName))
		}
		if dt != dataType {
			panic(fmt.Errorf(checkSchemaMsg, columnName, dataType, dt))
		}
	}
}

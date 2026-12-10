package mssql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/microsoft/go-mssqldb"
)

// ErrClosed is returned by every operation attempted after Close.
var ErrClosed = errors.New("mssql: storage is closed")

// ErrInvalidKey is returned by Set for a key the key column cannot hold: one longer than 256 bytes, or one that ends
// with a NUL byte, which SQL Server cannot tell from the same key without it.
var ErrInvalidKey = errors.New("mssql: key must be at most 256 bytes long and must not end with a NUL byte")

// maxKeyLen is the width of the binary key column, which holds any key of the old VARCHAR(64) column.
const maxKeyLen = 256

// endsWithNUL reports a key that SQL Server cannot keep apart from the same key without its trailing NUL bytes:
// it pads the shorter of two binary values with zero bytes before comparing them, in the primary key too.
func endsWithNUL(key string) bool {
	return strings.HasSuffix(key, "\x00")
}

// Storage interface that is implemented by storage providers
type Storage struct {
	db         *sql.DB
	ownsDB     bool
	gcInterval time.Duration
	done       chan struct{}
	stopped    chan struct{}
	stopOnce   sync.Once
	closed     atomic.Bool

	sqlSelect string
	sqlInsert string
	sqlDelete string
	sqlReset  string
	sqlGC     string
}

var (
	checkSchemaMsg = "The `v` row has an incorrect data type. " +
		"It should be VARBINARY(MAX) but is instead %s. This will cause encoding-related panics if the DB is not migrated (see https://github.com/gofiber/storage/blob/main/MIGRATE.md)."
	dropQuery = `IF EXISTS(SELECT * FROM sys.tables WHERE name = '%s')
		DROP TABLE %s;`
	initQuery = []string{
		`IF NOT EXISTS (SELECT * FROM sys.tables WHERE name = '%s')
		CREATE TABLE %s (
					k  VARBINARY(256) PRIMARY KEY NOT NULL DEFAULT 0x,
					v  VARBINARY(MAX) NOT NULL,
					e  BIGINT NOT NULL DEFAULT '0'
		);`,
		// sys.indexes lists the indexes of every table in the database, so the lookup names the table.
		`IF NOT EXISTS(SELECT * FROM sys.indexes WHERE name = 'e' AND object_id = OBJECT_ID('%s'))
		CREATE INDEX e ON %s (e);`,
	}
	checkSchemaQuery = `SELECT DATA_TYPE FROM INFORMATION_SCHEMA.COLUMNS
		WHERE table_name = '%s' AND COLUMN_NAME = 'v';`

	// Tables created by earlier versions have k VARCHAR(64). A key bound as a string is sent as NVARCHAR, which the
	// server converts to the column's code page (a byte that is not UTF-8, or a character the code page lacks, turns
	// into one replacement), and the column's collation ignores case and trailing spaces, so distinct keys met in one
	// row. Keys are now compared as bytes in a VARBINARY column.
	keyColumnQuery = `SELECT TYPE_NAME(system_type_id), max_length FROM sys.columns
		WHERE object_id = OBJECT_ID(@p1) AND name = 'k';`
	// The primary key and the default depend on the column, and SQL Server converts VARCHAR to VARBINARY only
	// explicitly, so the column is copied under an exclusive table lock, checked again once the lock is held, so
	// that an instance starting at the same time does not convert it twice. The wait for the lock is bounded:
	// meanwhile every read and write on the table queues behind it.
	migrateKeyQuery = `SET XACT_ABORT ON;
		SET LOCK_TIMEOUT 5000;
		BEGIN TRANSACTION;
		SELECT TOP 0 k FROM %s WITH (TABLOCKX, HOLDLOCK);
		IF EXISTS (SELECT * FROM sys.columns WHERE object_id = OBJECT_ID('%s') AND name = 'k'
			AND (system_type_id <> TYPE_ID('varbinary') OR max_length BETWEEN 1 AND 255))
		BEGIN
			DECLARE @drop NVARCHAR(MAX) = N'';
			SELECT @drop += N'ALTER TABLE %s DROP CONSTRAINT ' + QUOTENAME(name) + N';'
				FROM sys.key_constraints WHERE parent_object_id = OBJECT_ID('%s') AND type = 'PK';
			SELECT @drop += N'ALTER TABLE %s DROP CONSTRAINT ' + QUOTENAME(d.name) + N';'
				FROM sys.default_constraints d
				JOIN sys.columns c ON c.object_id = d.parent_object_id AND c.column_id = d.parent_column_id
				WHERE d.parent_object_id = OBJECT_ID('%s') AND c.name = 'k';
			EXEC sp_executesql @drop;
			EXEC(N'ALTER TABLE %s ADD k_binary VARBINARY(256) NULL;');
			EXEC(N'UPDATE %s SET k_binary = CONVERT(VARBINARY(256), k);');
			EXEC(N'ALTER TABLE %s DROP COLUMN k;');
			EXEC sp_rename N'%s.k_binary', N'k', N'COLUMN';
			EXEC(N'ALTER TABLE %s ALTER COLUMN k VARBINARY(256) NOT NULL;');
			-- a batch of its own: the primary key is checked against the column as the batch was compiled
			EXEC(N'ALTER TABLE %s ADD DEFAULT 0x FOR k; ALTER TABLE %s ADD PRIMARY KEY (k);');
		END
		COMMIT;`
)

// New creates a new storage
func New(config ...Config) *Storage {
	// Set default config
	cfg := configDefault(config...)

	// Create data source name
	var dsn string
	if cfg.ConnectionURI != "" {
		dsn = cfg.ConnectionURI
	} else {
		dsn = "sqlserver://"
		if cfg.Username != "" {
			dsn += url.QueryEscape(cfg.Username)
		}
		if cfg.Password != "" {
			dsn += ":" + cfg.Password
		}
		if cfg.Username != "" || cfg.Password != "" {
			dsn += "@"
		}
		// unix socket host path
		if strings.HasPrefix(cfg.Host, "/") {
			dsn += cfg.Host
		} else {
			dsn += url.QueryEscape(cfg.Host)
		}
		if cfg.Port > 0 {
			dsn += fmt.Sprintf(":%d", cfg.Port)
		}
		if cfg.Instance != "" {
			dsn += "/" + cfg.Instance
		}
		dsn += fmt.Sprintf("?database=%s&connection+timeout=%d&encrypt=%s",
			url.QueryEscape(cfg.Database),
			int64(cfg.timeout.Seconds()),
			cfg.SslMode)
	}

	// Create db
	db, err := sql.Open("sqlserver", dsn)
	if err != nil {
		panic(err)
	}

	// Set database options
	db.SetMaxOpenConns(maxOpenConns)
	db.SetMaxIdleConns(maxIdleConns)
	db.SetConnMaxLifetime(connMaxLifetime)

	return newStorage(db, true, cfg)
}

// NewFromConnection creates a new storage on an existing database handle, which stays the caller's to close.
func NewFromConnection(db *sql.DB, config ...Config) *Storage {
	if db == nil {
		panic("mssql: nil database handle")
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
		return fmt.Errorf("mssql: invalid table name %q: only letters, digits and underscores are allowed, and it may not start with a digit", table)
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

	// Ping database to ensure a connection has been made
	if err := db.Ping(); err != nil {
		closeOwned()
		panic(err)
	}

	// Drop table if set to true
	if cfg.Reset {
		if _, err := db.Exec(strings.ReplaceAll(dropQuery, "%s", cfg.Table)); err != nil {
			closeOwned()
			panic(err)
		}
	}

	// Init database queries
	for _, query := range initQuery {
		if _, err := db.Exec(strings.ReplaceAll(query, "%s", cfg.Table)); err != nil {
			closeOwned()

			panic(err)
		}
	}

	// Bring a table an earlier version created up to the current layout.
	if err := migrateKeyColumn(db, cfg.Table); err != nil {
		closeOwned()
		panic(fmt.Errorf("mssql: migrating table %s (see Migration in the README): %w", cfg.Table, err))
	}

	// Create storage
	store := &Storage{
		db:         db,
		ownsDB:     ownsDB,
		gcInterval: cfg.GCInterval,
		done:       make(chan struct{}),
		stopped:    make(chan struct{}),
		sqlSelect:  fmt.Sprintf(`SELECT v, e FROM %s WHERE k=@p1;`, cfg.Table),
		sqlInsert: fmt.Sprintf(`MERGE INTO %s WITH (HOLDLOCK) AS T USING (VALUES(@p1)) AS S (k) ON (T.k = S.k)
								WHEN MATCHED THEN UPDATE SET v = @p2, e = @p3
								WHEN NOT MATCHED THEN INSERT (k, v, e) VALUES(@p1, @p2, @p3);`, cfg.Table),
		sqlDelete: fmt.Sprintf("DELETE FROM %s WHERE k=@p1", cfg.Table),
		sqlReset:  fmt.Sprintf("TRUNCATE TABLE %s;", cfg.Table),
		sqlGC:     fmt.Sprintf("DELETE FROM %s WHERE e <= @p1 AND e != 0", cfg.Table),
	}

	// checkSchema panics on a mismatch, so release a connection this driver opened rather than leaking it on the way out.
	func() {
		defer func() {
			if r := recover(); r != nil {
				closeOwned()
				panic(r)
			}
		}()
		store.checkSchema(cfg.Table)
	}()

	// Start garbage collector
	go store.gcTicker()

	return store
}

// GetWithContext gets value by key with context
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	if s.isClosed() {
		return nil, ErrClosed
	}
	// A key ending in NUL cannot be stored, and would match the entry of the key without it.
	if len(key) <= 0 || endsWithNUL(key) {
		return nil, nil
	}

	// Bound as bytes: a string is sent as NVARCHAR, which replaces what is not valid UTF-8.
	row := s.db.QueryRowContext(ctx, s.sqlSelect, []byte(key))

	var (
		data       = []byte{}
		exp  int64 = 0
	)

	if err := row.Scan(&data, &exp); err != nil {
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

// SetWithContext key with value and expiration time with context
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	if s.isClosed() {
		return ErrClosed
	}
	if len(key) <= 0 || len(val) <= 0 {
		return nil
	}
	// The server would refuse a key wider than the column, or with ANSI_WARNINGS off cut it to another key's.
	if len(key) > maxKeyLen || endsWithNUL(key) {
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

	_, err := s.db.ExecContext(ctx, s.sqlInsert, []byte(key), val, expSeconds)
	return err
}

// Set key with value and expiration time
func (s *Storage) Set(key string, val []byte, exp time.Duration) error {
	return s.SetWithContext(context.Background(), key, val, exp)
}

// DeleteWithContext entry by key with context
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error {
	if s.isClosed() {
		return ErrClosed
	}
	// A key ending in NUL cannot be stored, and would match the entry of the key without it.
	if len(key) <= 0 || endsWithNUL(key) {
		return nil
	}

	_, err := s.db.ExecContext(ctx, s.sqlDelete, []byte(key))
	return err
}

// Delete entry by key
func (s *Storage) Delete(key string) error {
	return s.DeleteWithContext(context.Background(), key)
}

// ResetWithContext all entries, including unexpired with context
func (s *Storage) ResetWithContext(ctx context.Context) error {
	if s.isClosed() {
		return ErrClosed
	}
	_, err := s.db.ExecContext(ctx, s.sqlReset)
	return err
}

// Reset all entries, including unexpired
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

// migrateKeyColumn turns the key column of a table created by an earlier version into VARBINARY(256).
func migrateKeyColumn(db *sql.DB, table string) error {
	ctx := context.Background()

	var (
		typ    string
		length int
	)
	if err := db.QueryRowContext(ctx, keyColumnQuery, table).Scan(&typ, &length); err != nil {
		return err
	}
	if typ == "varbinary" && length >= maxKeyLen {
		return nil
	}
	// A wider column, or a MAX one, could hold keys the conversion would cut off, merging them.
	if length < 0 || length > maxKeyLen {
		return fmt.Errorf("key column holds more than %d bytes", maxKeyLen)
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close() //nolint:errcheck // returns the connection to the pool
	// Discarded instead of pooled, so the session settings of the migration never reach other statements.
	defer conn.Raw(func(any) error { return driver.ErrBadConn }) //nolint:errcheck // the error is what discards it

	_, err = conn.ExecContext(ctx, strings.ReplaceAll(migrateKeyQuery, "%s", table))
	return err
}

// Return database client
func (s *Storage) Conn() *sql.DB {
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
	_, _ = s.db.ExecContext(ctx, s.sqlGC, t.Unix())
}

func (s *Storage) checkSchema(tableName string) {
	var data []byte

	row := s.db.QueryRow(fmt.Sprintf(checkSchemaQuery, tableName))
	if err := row.Scan(&data); err != nil {
		panic(err)
	}

	if strings.ToLower(string(data)) != "varbinary" {
		fmt.Printf(checkSchemaMsg, string(data))
	}
}

package mysql

import (
	"context"
	"database/sql"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/gofiber/storage/testhelpers/tck"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/mysql"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	// mysqlImage is the default image used for running MySQL in tests.
	mysqlImage              = "public.ecr.aws/docker/library/mysql:9"
	mysqlImageEnvVar string = "TEST_MYSQL_IMAGE"
	mysqlUser        string = "username"
	mysqlPass        string = "password"
	mysqlDatabase    string = "fiber"
)

// MySQLStorageTCK is the test suite for the MySQL storage.
type MySQLStorageTCK struct{}

// NewStore is a function that returns a new MySQL storage.
// It implements the [tck.TCKSuite] interface, allowing the TCK to create a new MySQL storage
// from the container created by the TCK.
func (s *MySQLStorageTCK) NewStore() func(ctx context.Context, tb testing.TB, ctr *mysql.MySQLContainer) (*Storage, error) {
	return func(ctx context.Context, tb testing.TB, ctr *mysql.MySQLContainer) (*Storage, error) {
		conn, err := ctr.ConnectionString(ctx)
		require.NoError(tb, err)

		store := New(Config{
			ConnectionURI: conn,
			Reset:         true,
		})

		return store, nil
	}
}

// NewContainer is a function that returns a new MySQL container.
// It implements the [tck.TCKSuite] interface, allowing the TCK to create a new MySQL container
// for the MySQL storage.
func (s *MySQLStorageTCK) NewContainer() func(ctx context.Context, tb testing.TB) (*mysql.MySQLContainer, error) {
	return func(ctx context.Context, tb testing.TB) (*mysql.MySQLContainer, error) {
		return mustStartMySQL(tb), nil
	}
}

func newTestStore(t testing.TB) *Storage {
	t.Helper()

	ctx := context.Background()

	suite := MySQLStorageTCK{}

	ctr, err := suite.NewContainer()(ctx, t)
	require.NoError(t, err)

	store, err := suite.NewStore()(ctx, t, ctr)
	require.NoError(t, err)

	return store
}

func mustStartMySQL(t testing.TB) *mysql.MySQLContainer {
	img := mysqlImage
	if imgFromEnv := os.Getenv(mysqlImageEnvVar); imgFromEnv != "" {
		img = imgFromEnv
	}

	ctx := context.Background()

	c, err := mysql.Run(ctx, img,
		mysql.WithPassword(mysqlPass),
		mysql.WithUsername(mysqlUser),
		mysql.WithDatabase(mysqlDatabase),
		testcontainers.WithWaitStrategy(
			wait.ForListeningPort("3306/tcp"),
			wait.ForLog("port: 3306  MySQL Community Server"),
		),
	)
	testcontainers.CleanupContainer(t, c)
	require.NoError(t, err)

	return c
}

func Test_MYSQL_New(t *testing.T) {
	c := mustStartMySQL(t)

	dsn, err := c.ConnectionString(context.Background())
	require.NoError(t, err)

	db, _ := sql.Open("mysql", dsn)
	newConfigStore := New(Config{
		Db:    db,
		Reset: true,
	})

	require.True(t, newConfigStore.db != nil)
	defer newConfigStore.Close()
}

func Test_MYSQL_New_LimitsItsPool(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	// The Config is the caller's, which cannot set the pool, so New limits the pool it opens itself.
	require.Equal(t, maxOpenConns, testStore.db.Stats().MaxOpenConnections)
}

func Test_MYSQL_GC(t *testing.T) {
	testVal := []byte("doe")

	// This key should expire
	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set("john", testVal, time.Nanosecond)
	require.NoError(t, err)

	// The deadline rounds up to a whole second, so collect as of a moment safely past it.
	testStore.gc(context.Background(), time.Now().Add(2*time.Second))
	row := testStore.db.QueryRow(testStore.selectStmt.query, "john")
	err = row.Scan(nil, nil)
	require.Equal(t, sql.ErrNoRows, err)

	// This key should not expire
	err = testStore.Set("john", testVal, 0)
	require.NoError(t, err)

	testStore.gc(context.Background(), time.Now())
	val, err := testStore.Get("john")
	require.NoError(t, err)
	require.Equal(t, testVal, val)
}

func Test_MYSQL_GC_Does_Not_Block_Writes(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close() //nolint:errcheck // best effort cleanup

	// Mostly expired rows: a range DELETE on e would then scan and lock the whole table.
	const expired = gcBatchSize - 1
	for i := range expired {
		require.NoError(t, testStore.Set("expired-"+strconv.Itoa(i), []byte("doe"), time.Nanosecond))
	}
	// Expires last and sorts last, so the sweep reaches it last whichever index it walks.
	require.NoError(t, testStore.Set("zz-expired", []byte("doe"), 1500*time.Millisecond))
	require.NoError(t, testStore.Set("live-1", []byte("doe"), time.Hour))
	require.NoError(t, testStore.Set("live-2", []byte("doe"), 2*time.Hour))
	require.NoError(t, testStore.Set("forever", []byte("doe"), 0))

	// Setting zz-expired again holds its row, so the sweep waits there with its other deletes uncommitted,
	// which a dirty read shows as no expired rows left.
	setAgain, err := testStore.db.Begin()
	require.NoError(t, err)
	defer setAgain.Rollback() //nolint:errcheck // best effort cleanup
	_, err = setAgain.Exec(testStore.insertStmt.query, "zz-expired", []byte("jane"), 0, []byte("jane"), 0)
	require.NoError(t, err)

	swept := make(chan struct{})
	go func() {
		defer close(swept)
		testStore.gc(context.Background(), time.Now().Add(3*time.Second))
	}()
	require.Eventually(t, func() bool {
		tx, err := testStore.db.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelReadUncommitted, ReadOnly: true})
		if err != nil {
			return false
		}
		defer tx.Rollback() //nolint:errcheck // read only
		var left int
		return tx.QueryRow("SELECT COUNT(*) FROM fiber_storage WHERE e > 0 AND e < ?", time.Now().Add(time.Minute).Unix()).Scan(&left) == nil && left == 0
	}, 10*time.Second, 10*time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.NoError(t, testStore.SetWithContext(ctx, "live-2", []byte("jane"), 2*time.Hour))
	require.NoError(t, testStore.SetWithContext(ctx, "forever", []byte("jane"), 0))
	require.NoError(t, testStore.SetWithContext(ctx, "new-short", []byte("jane"), time.Minute))
	require.NoError(t, testStore.SetWithContext(ctx, "new-long", []byte("jane"), 2*time.Hour))
	require.NoError(t, testStore.SetWithContext(ctx, "new-forever", []byte("jane"), 0))
	require.NoError(t, testStore.DeleteWithContext(ctx, "live-2"))

	// The sweep rechecks the expiration under the row lock, so the entry set again survives.
	require.NoError(t, setAgain.Commit())
	<-swept
	val, err := testStore.Get("zz-expired")
	require.NoError(t, err)
	require.Equal(t, []byte("jane"), val)
	var left int
	require.NoError(t, testStore.db.QueryRow("SELECT COUNT(*) FROM fiber_storage WHERE k LIKE 'expired-%'").Scan(&left))
	require.Zero(t, left)
}

func Test_MYSQL_GC_Deletes_More_Than_A_Batch(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close() //nolint:errcheck // best effort cleanup

	for i := range 2*gcBatchSize + 1 {
		require.NoError(t, testStore.Set("expired-"+strconv.Itoa(i), []byte("doe"), time.Nanosecond))
	}
	require.NoError(t, testStore.Set("live", []byte("doe"), time.Hour))

	// A pool keeping no connection idle dials once per batch, not for every statement of the sweep.
	testStore.db.SetMaxIdleConns(0)
	connections := func() int {
		var name string
		var n int
		require.NoError(t, testStore.db.QueryRow("SHOW GLOBAL STATUS LIKE 'Connections'").Scan(&name, &n))
		return n
	}
	before := connections()
	testStore.gc(context.Background(), time.Now().Add(2*time.Second))
	require.Less(t, connections()-before, 10)

	var rows int
	require.NoError(t, testStore.db.QueryRow("SELECT COUNT(*) FROM fiber_storage").Scan(&rows))
	require.Equal(t, 1, rows)
}

func Test_MYSQL_GC_Shares_A_Small_Pool(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close() //nolint:errcheck // best effort cleanup

	for i := range 5 * gcBatchSize {
		require.NoError(t, testStore.Set("expired-"+strconv.Itoa(i), []byte("doe"), time.Nanosecond))
	}
	testStore.db.SetMaxOpenConns(1)

	swept := make(chan struct{})
	go func() {
		defer close(swept)
		testStore.gc(context.Background(), time.Now().Add(2*time.Second))
	}()

	// Sets get the only connection between batches instead of after the whole sweep.
	during := 0
	for {
		require.NoError(t, testStore.Set("live", []byte("doe"), time.Hour))
		select {
		case <-swept:
			require.Greater(t, during, 1)
			return
		default:
			during++
		}
	}
}

func Test_MYSQL_Non_UTF8(t *testing.T) {
	val := []byte("0xF5")

	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set("0xF6", val, 0)
	require.NoError(t, err)

	result, err := testStore.Get("0xF6")
	require.NoError(t, err)
	require.Equal(t, val, result)
}

func Test_MYSQL_Key_Is_Exact(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close() //nolint:errcheck // best effort cleanup

	const key = "session:AbCdEf"
	require.NoError(t, testStore.Set(key, []byte("doe"), 0))

	for _, other := range []string{"session:abcdef", "session:AbCdEf ", "session:ÀbCdEf"} {
		val, err := testStore.Get(other)
		require.NoError(t, err)
		require.Nil(t, val, "%q must not read the entry of %q", other, key)

		require.NoError(t, testStore.Set(other, []byte("other"), 0))
		require.NoError(t, testStore.Delete(other))

		val, err = testStore.Get(key)
		require.NoError(t, err)
		require.Equal(t, []byte("doe"), val, "%q must not touch the entry of %q", other, key)
	}

	// Keys the old utf8mb3 VARCHAR(64) column refused.
	for _, k := range []string{strings.Repeat("a", maxKeyLen), "session:😀", "session:\xff"} {
		require.NoError(t, testStore.Set(k, []byte("v"), 0))
		val, err := testStore.Get(k)
		require.NoError(t, err)
		require.Equal(t, []byte("v"), val)
	}

	// Refused rather than truncated onto another key when strict sql_mode is off.
	require.ErrorContains(t, testStore.Set(strings.Repeat("a", maxKeyLen+1), []byte("v"), 0), "key too long")
}

// Test_MYSQL_Migrates_Legacy_Table opens a table in the layout earlier versions created.
func Test_MYSQL_Migrates_Legacy_Table(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close() //nolint:errcheck // best effort cleanup

	const table = "fiber_storage_legacy"
	_, err := testStore.db.Exec("CREATE TABLE " + table + ` (
		k  VARCHAR(64) NOT NULL DEFAULT '',
		v  BLOB NOT NULL,
		e  BIGINT NOT NULL DEFAULT '0',
		PRIMARY KEY (k)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8;`)
	require.NoError(t, err)
	_, err = testStore.db.Exec("INSERT INTO "+table+" (k, v, e) VALUES (?,?,0), (?,?,0)", "Jöhn", []byte("doe"), "jane ", []byte("roe"))
	require.NoError(t, err)

	// The second round finds the table migrated and leaves it alone.
	for range 2 {
		store := NewFromConnection(testStore.db, Config{Table: table})
		require.NoError(t, store.Close())
	}

	var collated bool
	var width int64
	require.NoError(t, testStore.db.QueryRow(keyColumnQuery, table).Scan(&collated, &width))
	require.False(t, collated)
	require.EqualValues(t, maxKeyLen, width)
	var indexes int
	require.NoError(t, testStore.db.QueryRow(expiryIndexQuery, table).Scan(&indexes))
	require.Equal(t, 1, indexes)

	store := NewFromConnection(testStore.db, Config{Table: table})
	defer store.Close() //nolint:errcheck // best effort cleanup

	for key, want := range map[string][]byte{"Jöhn": []byte("doe"), "jane ": []byte("roe"), "john": nil, "jane": nil} {
		val, err := store.Get(key)
		require.NoError(t, err)
		require.Equal(t, want, val, key)
	}

	// A binary key column narrower than maxKeyLen would truncate keys Set accepts.
	const narrow = "fiber_storage_narrow"
	_, err = testStore.db.Exec("CREATE TABLE " + narrow + ` (
		k  VARBINARY(64) NOT NULL DEFAULT '',
		v  BLOB NOT NULL,
		e  BIGINT NOT NULL DEFAULT '0',
		PRIMARY KEY (k)
	) ENGINE=InnoDB;`)
	require.NoError(t, err)
	require.NoError(t, NewFromConnection(testStore.db, Config{Table: narrow}).Close())
	require.NoError(t, testStore.db.QueryRow(keyColumnQuery, narrow).Scan(&collated, &width))
	require.EqualValues(t, maxKeyLen, width)
}

func Test_MYSQL_Migration_Gives_Up_On_A_Busy_Table(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close() //nolint:errcheck // best effort cleanup

	const table = "fiber_storage_busy"
	_, err := testStore.db.Exec("CREATE TABLE " + table + ` (
		k  VARCHAR(64) NOT NULL DEFAULT '',
		v  BLOB NOT NULL,
		e  BIGINT NOT NULL DEFAULT '0',
		PRIMARY KEY (k)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8;`)
	require.NoError(t, err)

	// An open transaction on the table holds a metadata lock the ALTER has to wait for.
	busy, err := testStore.db.Begin()
	require.NoError(t, err)
	defer busy.Rollback() //nolint:errcheck // best effort cleanup
	var rows int
	require.NoError(t, busy.QueryRow("SELECT COUNT(*) FROM "+table).Scan(&rows))

	done := make(chan any, 1)
	go func() {
		defer func() { done <- recover() }()
		NewFromConnection(testStore.db, Config{Table: table})
	}()
	select {
	case r := <-done:
		err, ok := r.(error)
		require.True(t, ok, "New must fail instead of migrating under a held lock: %v", r)
		var lockWait *mysqldriver.MySQLError
		require.ErrorAs(t, err, &lockWait)
		require.EqualValues(t, 1205, lockWait.Number)
	case <-time.After(3 * migrateLockWait * time.Second):
		t.Fatal("New kept waiting for the metadata lock")
	}
}

func TestMySQLStorageTCK(t *testing.T) {
	// The TCK needs the concrete type of the storage and the driver type returned by the Conn method.
	s, err := tck.New[*Storage, *sql.DB](context.Background(), t, &MySQLStorageTCK{}, tck.PerTest())
	require.NoError(t, err)

	suite.Run(t, s)
}

func Benchmark_MYSQL_Set(b *testing.B) {
	testStore := newTestStore(b)
	defer testStore.Close()

	b.ReportAllocs()
	b.ResetTimer()

	var err error
	for i := 0; i < b.N; i++ {
		err = testStore.Set("john", []byte("doe"), 0)
	}

	require.NoError(b, err)
}

func Benchmark_MYSQL_Get(b *testing.B) {
	testStore := newTestStore(b)
	defer testStore.Close()

	err := testStore.Set("john", []byte("doe"), 0)
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		_, err = testStore.Get("john")
	}

	require.NoError(b, err)
}

func Benchmark_MYSQL_SetAndDelete(b *testing.B) {
	testStore := newTestStore(b)
	defer testStore.Close()

	b.ReportAllocs()
	b.ResetTimer()

	var err error
	for i := 0; i < b.N; i++ {
		_ = testStore.Set("john", []byte("doe"), 0)
		err = testStore.Delete("john")
	}

	require.NoError(b, err)
}

func Test_MySQL_Close_Twice(t *testing.T) {
	testStore := newTestStore(t)

	require.NoError(t, testStore.Close())
	require.NotPanics(t, func() {
		require.NoError(t, testStore.Close())
	})
}

func Test_MYSQL_Migration_Leaves_Pooled_Sessions_Alone(t *testing.T) {
	c := mustStartMySQL(t)

	dsn, err := c.ConnectionString(context.Background(), "lock_wait_timeout=10")
	require.NoError(t, err)
	db, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	defer db.Close() //nolint:errcheck // best effort cleanup
	db.SetMaxOpenConns(1)

	store := NewFromConnection(db, Config{Table: "fiber_storage_session"})
	defer store.Close() //nolint:errcheck // best effort cleanup

	var wait int
	require.NoError(t, db.QueryRow("SELECT @@SESSION.lock_wait_timeout").Scan(&wait))
	require.Equal(t, 10, wait)
}

func Test_MYSQL_NewFromConnection(t *testing.T) {
	c := mustStartMySQL(t)

	dsn, err := c.ConnectionString(context.Background())
	require.NoError(t, err)

	db, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	defer db.Close() //nolint:errcheck // best effort cleanup

	store := NewFromConnection(db, Config{Table: "fiber_storage_existing", Reset: true})
	require.Same(t, db, store.Conn())

	require.NoError(t, store.Set("john", []byte("doe"), 0))

	result, err := store.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), result)

	// The handle is the caller's, so closing the storage must leave it usable.
	require.NoError(t, store.Close())
	require.NoError(t, db.Ping())
	require.ErrorIs(t, store.Set("jane", []byte("doe"), 0), ErrClosed)
}

func Test_MYSQL_NewFromConnection_Nil(t *testing.T) {
	require.Panics(t, func() {
		NewFromConnection(nil)
	})
}

// closedListenerAddr returns a TCP address that nothing listens on.
func closedListenerAddr(t testing.TB) (string, int) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().(*net.TCPAddr)
	require.NoError(t, ln.Close())

	return addr.IP.String(), addr.Port
}

func Test_MYSQL_Config_DSN(t *testing.T) {
	t.Parallel()

	// An explicit connection URI wins over every other field.
	cfg := Config{ConnectionURI: "u:p@tcp(example:1234)/db", Host: "ignored", Port: 1}
	require.Equal(t, "u:p@tcp(example:1234)/db", cfg.dsn())

	// Otherwise the DSN is assembled from the individual fields.
	cfg = configDefault(Config{Username: "user", Password: "pass", Host: "db.local", Port: 3307, Database: "app"})
	require.Equal(t, "user:pass@tcp(db.local:3307)/app", cfg.dsn())

	// Unset fields fall back to the defaults.
	cfg = configDefault(Config{Username: "user", Password: "pass"})
	require.Equal(t, "user:pass@tcp(127.0.0.1:3306)/fiber", cfg.dsn())
}

func Test_MYSQL_ConfigDefault(t *testing.T) {
	t.Parallel()

	require.Equal(t, ConfigDefault, configDefault())

	cfg := configDefault(Config{Port: -1, GCInterval: -time.Second})
	require.Equal(t, ConfigDefault.Host, cfg.Host)
	require.Equal(t, ConfigDefault.Port, cfg.Port)
	require.Equal(t, ConfigDefault.Database, cfg.Database)
	require.Equal(t, ConfigDefault.Table, cfg.Table)
	require.Equal(t, ConfigDefault.GCInterval, cfg.GCInterval)

	cfg = configDefault(Config{Host: "h", Port: 1, Database: "d", Table: "t", GCInterval: time.Minute})
	require.Equal(t, "h", cfg.Host)
	require.Equal(t, 1, cfg.Port)
	require.Equal(t, "d", cfg.Database)
	require.Equal(t, "t", cfg.Table)
	require.Equal(t, time.Minute, cfg.GCInterval)
}

func Test_MYSQL_New_InvalidDSN(t *testing.T) {
	t.Parallel()

	require.Panics(t, func() {
		New(Config{ConnectionURI: "this is not a valid dsn"})
	})
}

func Test_MYSQL_New_Unreachable(t *testing.T) {
	t.Parallel()

	host, port := closedListenerAddr(t)
	uri := "u:p@tcp(" + host + ":" + strconv.Itoa(port) + ")/fiber"

	var dialErr *net.OpError

	// Owned connection built from the individual fields.
	err := panicError(t, func() {
		New(Config{Host: host, Port: port, Username: "u", Password: "p"})
	})
	require.ErrorAs(t, err, &dialErr)

	// Owned connection built from a URI.
	err = panicError(t, func() {
		New(Config{ConnectionURI: uri})
	})
	require.ErrorAs(t, err, &dialErr)

	// A borrowed handle is left open for the caller when initialization fails.
	db, err := sql.Open("mysql", uri)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	err = panicError(t, func() {
		NewFromConnection(db)
	})
	require.ErrorAs(t, err, &dialErr)
	// A dial error rather than "database is closed" shows the handle is still open.
	require.ErrorAs(t, db.Ping(), &dialErr)
}

// panicError runs fn, which must panic with an error, and returns that error.
func panicError(t testing.TB, fn func()) (err error) {
	t.Helper()

	defer func() {
		r := recover()
		require.NotNil(t, r, "expected a panic")
		e, ok := r.(error)
		require.True(t, ok, "panic value should be an error, got %T", r)
		err = e
	}()
	fn()

	return nil
}

// Test_MYSQL_Errors shares one container across all the cases that need a live server.
func Test_MYSQL_Errors(t *testing.T) {
	c := mustStartMySQL(t)

	dsn, err := c.ConnectionString(context.Background())
	require.NoError(t, err)

	rawDB, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawDB.Close() })

	// newStore opens a storage of its own on the shared container that is closed with the subtest.
	newStore := func(t *testing.T, cfg Config) *Storage {
		t.Helper()

		cfg.ConnectionURI = dsn
		store := New(cfg)
		t.Cleanup(func() { _ = store.Close() })

		return store
	}

	t.Run("handle closed behind the storage", func(t *testing.T) {
		s := New(Config{ConnectionURI: dsn, Table: "closed_handle"})
		require.NoError(t, s.Conn().Close())

		// database/sql exports no sentinel for a closed handle.
		_, err := s.Get("k")
		require.ErrorContains(t, err, "database is closed")
		require.ErrorContains(t, s.Set("k", []byte("v"), 0), "database is closed")
		require.ErrorContains(t, s.Delete("k"), "database is closed")
		require.ErrorContains(t, s.Reset(), "database is closed")

		// Empty keys/values short-circuit before touching the database.
		val, err := s.Get("")
		require.NoError(t, err)
		require.Nil(t, val)
		require.NoError(t, s.Set("", []byte("v"), 0))
		require.NoError(t, s.Set("k", nil, 0))
		require.NoError(t, s.Delete(""))

		// Closing an already-closed handle is not an error, and a second Close is a no-op.
		require.NoError(t, s.Close())
		require.NoError(t, s.Close())

		// Once the storage is closed every operation reports ErrClosed.
		_, err = s.Get("k")
		require.ErrorIs(t, err, ErrClosed)
		require.ErrorIs(t, s.Set("k", []byte("v"), 0), ErrClosed)
		require.ErrorIs(t, s.Delete("k"), ErrClosed)
		require.ErrorIs(t, s.Reset(), ErrClosed)
	})

	t.Run("context errors", func(t *testing.T) {
		store := newStore(t, Config{Table: "ctx_errors", Reset: true})

		require.NoError(t, store.Set("john", []byte("doe"), 0))

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		val, err := store.GetWithContext(ctx, "john")
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, val)
		require.ErrorIs(t, store.SetWithContext(ctx, "jane", []byte("doe"), 0), context.Canceled)
		require.ErrorIs(t, store.DeleteWithContext(ctx, "john"), context.Canceled)
		require.ErrorIs(t, store.ResetWithContext(ctx), context.Canceled)

		// The failed calls changed nothing.
		val, err = store.Get("john")
		require.NoError(t, err)
		require.Equal(t, []byte("doe"), val)
		val, err = store.Get("jane")
		require.NoError(t, err)
		require.Nil(t, val)
	})

	t.Run("expired entry is a miss", func(t *testing.T) {
		store := newStore(t, Config{Table: "expired_entry", Reset: true, GCInterval: time.Hour})

		past := time.Now().Add(-time.Minute).Unix()
		_, err := store.Conn().Exec("INSERT INTO expired_entry (k, v, e) VALUES (?,?,?)", "old", []byte("v"), past)
		require.NoError(t, err)

		val, err := store.Get("old")
		require.NoError(t, err)
		require.Nil(t, val)

		// Get does not delete the row.
		var n int
		require.NoError(t, store.Conn().QueryRow("SELECT COUNT(*) FROM expired_entry WHERE k = 'old'").Scan(&n))
		require.Equal(t, 1, n)

		// An entry expiring in the future is returned.
		require.NoError(t, store.Set("fresh", []byte("v"), time.Hour))
		val, err = store.Get("fresh")
		require.NoError(t, err)
		require.Equal(t, []byte("v"), val)
	})

	t.Run("gc ticker removes expired entries", func(t *testing.T) {
		store := newStore(t, Config{Table: "gc_ticker", Reset: true, GCInterval: 100 * time.Millisecond})

		// The deadline of this row has passed already, so the first sweep has something to collect.
		past := time.Now().Add(-time.Minute).Unix()
		_, err := store.Conn().Exec("INSERT INTO gc_ticker (k, v, e) VALUES (?,?,?)", "short", []byte("v"), past)
		require.NoError(t, err)
		require.NoError(t, store.Set("forever", []byte("v"), 0))

		require.Eventually(t, func() bool {
			var n int
			if err := store.Conn().QueryRow("SELECT COUNT(*) FROM gc_ticker WHERE k = 'short'").Scan(&n); err != nil {
				return false
			}
			return n == 0
		}, 10*time.Second, 50*time.Millisecond)

		val, err := store.Get("forever")
		require.NoError(t, err)
		require.Equal(t, []byte("v"), val)
	})

	requireParseError := func(t *testing.T, err error) {
		t.Helper()

		var myErr *mysqldriver.MySQLError
		require.ErrorAs(t, err, &myErr)
		require.EqualValues(t, 1064, myErr.Number, myErr.Message) // ER_PARSE_ERROR
	}

	// An invalid table name breaks the DROP when Reset is set and the CREATE otherwise.
	for _, tc := range []struct {
		name  string
		reset bool
	}{
		{"reset fails on invalid table name", true},
		{"init fails on invalid table name", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireParseError(t, panicError(t, func() {
				New(Config{ConnectionURI: dsn, Table: "bad table name", Reset: tc.reset})
			}))

			// With a borrowed handle the failure must not close the caller's database.
			requireParseError(t, panicError(t, func() {
				NewFromConnection(rawDB, Config{Table: "bad table name", Reset: tc.reset})
			}))
			require.NoError(t, rawDB.Ping())
		})
	}

	t.Run("schema check failure panics", func(t *testing.T) {
		// CREATE TABLE IF NOT EXISTS leaves an existing table alone, so the schema lookup for its missing `v` column finds no row.
		_, err := rawDB.Exec("CREATE TABLE no_v_table (k VARCHAR(64) NOT NULL DEFAULT '', e BIGINT NOT NULL DEFAULT '0', PRIMARY KEY (k))")
		require.NoError(t, err)

		require.PanicsWithValue(t, sql.ErrNoRows, func() {
			New(Config{ConnectionURI: dsn, Table: "no_v_table"})
		})

		// With a borrowed handle the failure must not close the caller's database.
		require.PanicsWithValue(t, sql.ErrNoRows, func() {
			NewFromConnection(rawDB, Config{Table: "no_v_table"})
		})
		require.NoError(t, rawDB.Ping())
	})

	t.Run("schema check warns on non-blob column", func(t *testing.T) {
		_, err := rawDB.Exec("CREATE TABLE legacy_table (k VARCHAR(64) NOT NULL DEFAULT '', v TEXT NOT NULL, e BIGINT NOT NULL DEFAULT '0', PRIMARY KEY (k))")
		require.NoError(t, err)

		out := captureStdout(t, func() {
			store := New(Config{ConnectionURI: dsn, Table: "legacy_table"})
			require.NoError(t, store.Close())
		})
		require.Contains(t, out, "It should be BLOB but is instead text")

		// A correct schema prints nothing.
		out = captureStdout(t, func() {
			store := New(Config{ConnectionURI: dsn, Table: "good_table"})
			require.NoError(t, store.Close())
		})
		require.Empty(t, out)
	})

	t.Run("migration refuses a key column wider than the new one", func(t *testing.T) {
		_, err := rawDB.Exec("CREATE TABLE wide_key (k VARCHAR(255) NOT NULL DEFAULT '', v BLOB NOT NULL, e BIGINT NOT NULL DEFAULT '0', PRIMARY KEY (k)) DEFAULT CHARSET=utf8mb4")
		require.NoError(t, err)

		err = panicError(t, func() {
			NewFromConnection(rawDB, Config{Table: "wide_key"})
		})
		require.ErrorContains(t, err, "holds up to 1020 bytes")
	})

	t.Run("missing INDEX privilege only warns", func(t *testing.T) {
		root, err := sql.Open("mysql", strings.Replace(dsn, mysqlUser+":", "root:", 1))
		require.NoError(t, err)
		defer root.Close() //nolint:errcheck // best effort cleanup

		for _, query := range []string{
			"CREATE USER 'noindex'@'%' IDENTIFIED BY '" + mysqlPass + "'",
			"GRANT SELECT, INSERT, UPDATE, DELETE, CREATE ON " + mysqlDatabase + ".* TO 'noindex'@'%'",
			"CREATE TABLE " + mysqlDatabase + ".no_index (k VARBINARY(256) NOT NULL DEFAULT '', v BLOB NOT NULL, e BIGINT NOT NULL DEFAULT '0', PRIMARY KEY (k))",
		} {
			_, err := root.Exec(query)
			require.NoError(t, err)
		}

		out := captureStdout(t, func() {
			store := New(Config{ConnectionURI: strings.Replace(dsn, mysqlUser+":", "noindex:", 1), Table: "no_index"})
			require.NoError(t, store.Close())
		})
		require.Contains(t, out, "could not add the index on e")
	})

	t.Run("close releases owned connection only", func(t *testing.T) {
		store := New(Config{ConnectionURI: dsn, Table: "close_owned"})
		require.NoError(t, store.Close())
		require.Error(t, store.Conn().Ping(), "an owned handle is closed by Close")

		borrowed := NewFromConnection(rawDB, Config{Table: "close_borrowed"})
		require.NoError(t, borrowed.Close())
		require.NoError(t, rawDB.Ping(), "a borrowed handle survives Close")
	})
}

// captureStdout runs fn and returns what it wrote to os.Stdout.
func captureStdout(t testing.TB, fn func()) string {
	t.Helper()

	r, w, err := os.Pipe()
	require.NoError(t, err)

	orig := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = orig }()

	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()

	fn()

	require.NoError(t, w.Close())
	os.Stdout = orig

	return <-done
}

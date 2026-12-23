package sqlite3

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

var testStore *Storage

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "sqlite3-test")
	if err != nil {
		panic(err)
	}

	testStore = New(Config{
		Database: filepath.Join(dir, "fiber.sqlite3"),
		Reset:    true,
	})

	code := m.Run()

	// os.Exit skips deferred cleanup, so release the database before removing its directory.
	_ = testStore.Close()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func Test_SQLite3_Set(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)
}

func Test_SQLite3_SetWithContext(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := testStore.SetWithContext(ctx, key, val, 0)
	require.ErrorIs(t, err, context.Canceled)
}

func Test_SQLite3_Set_Override(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	err = testStore.Set(key, val, 0)
	require.NoError(t, err)
}

func Test_SQLite3_Get(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	result, err := testStore.Get(key)
	require.NoError(t, err)
	require.Equal(t, val, result)
}

func Test_SQLite3_GetWithContext(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	result, err := testStore.GetWithContext(ctx, key)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, len(result))
}

func Test_SQLite3_Set_Expiration(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
		exp = 1 * time.Second
	)

	err := testStore.Set(key, val, exp)
	require.NoError(t, err)
}

func Test_SQLite3_Get_Expired(t *testing.T) {
	key := "john"

	// The deadline is stored in whole seconds and rounded up, so the entry may outlive it by one.
	deadline := time.Now().Add(4 * time.Second)
	for {
		result, err := testStore.Get(key)
		require.NoError(t, err)
		require.False(t, time.Now().After(deadline), "key should expire")
		if len(result) == 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func Test_SQLite3_Get_NotExist(t *testing.T) {
	result, err := testStore.Get("notexist")
	require.NoError(t, err)
	require.Zero(t, len(result))
}

func Test_SQLite3_Delete(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	err = testStore.Delete(key)
	require.NoError(t, err)

	result, err := testStore.Get(key)
	require.NoError(t, err)
	require.Zero(t, len(result))
}

func Test_SQLite3_DeleteWithContext(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err = testStore.DeleteWithContext(ctx, key)
	require.ErrorIs(t, err, context.Canceled)

	result, err := testStore.Get(key)
	require.NoError(t, err)
	require.Equal(t, val, result)
}

func Test_SQLite3_Reset(t *testing.T) {
	val := []byte("doe")

	err := testStore.Set("john1", val, 0)
	require.NoError(t, err)

	err = testStore.Set("john2", val, 0)
	require.NoError(t, err)

	err = testStore.Reset()
	require.NoError(t, err)

	result, err := testStore.Get("john1")
	require.NoError(t, err)
	require.Zero(t, len(result))

	result, err = testStore.Get("john2")
	require.NoError(t, err)
	require.Zero(t, len(result))
}

func Test_SQLite3_ResetWithContext(t *testing.T) {
	val := []byte("doe")

	err := testStore.Set("john1", val, 0)
	require.NoError(t, err)

	err = testStore.Set("john2", val, 0)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err = testStore.ResetWithContext(ctx)
	require.ErrorIs(t, err, context.Canceled)

	result, err := testStore.Get("john1")
	require.NoError(t, err)
	require.Equal(t, val, result)

	result, err = testStore.Get("john2")
	require.NoError(t, err)
	require.Equal(t, val, result)
}

func Test_SQLite3_GC(t *testing.T) {
	testVal := []byte("doe")

	// Its deadline rounds up to a whole second, so collect as of a moment safely past it.
	err := testStore.Set("john", testVal, time.Nanosecond)
	require.NoError(t, err)

	testStore.gc(context.Background(), time.Now().Add(2*time.Second))
	row := testStore.db.QueryRow(testStore.sqlSelect, "john")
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

func Test_SQLite3_Non_UTF8(t *testing.T) {
	val := []byte("0xF5")

	err := testStore.Set("0xF6", val, 0)
	require.NoError(t, err)

	result, err := testStore.Get("0xF6")
	require.NoError(t, err)
	require.Equal(t, val, result)
}

func Test_SQLite3_Close(t *testing.T) {
	require.Nil(t, testStore.Close())
}

func Test_SQLite3_Conn(t *testing.T) {
	require.True(t, testStore.Conn() != nil)
}

func Benchmark_SQLite3_Set(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()

	var err error
	for i := 0; i < b.N; i++ {
		err = testStore.Set("john", []byte("doe"), 0)
	}

	require.NoError(b, err)
}

func Benchmark_SQLite3_Get(b *testing.B) {
	err := testStore.Set("john", []byte("doe"), 0)
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		_, err = testStore.Get("john")
	}

	require.NoError(b, err)
}

func Benchmark_SQLite3_SetAndDelete(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()

	var err error
	for i := 0; i < b.N; i++ {
		_ = testStore.Set("john", []byte("doe"), 0)
		err = testStore.Delete("john")
	}

	require.NoError(b, err)
}

// newTestStore returns a storage with a database file of its own, clear of the shared testStore.
func newTestStore(t *testing.T) *Storage {
	t.Helper()

	store := New(Config{Database: filepath.Join(t.TempDir(), "fiber.sqlite3"), Reset: true})
	t.Cleanup(func() {
		_ = store.Close()
	})

	return store
}

// openTempDB returns a handle on a database file of its own, closed when the test ends.
func openTempDB(t *testing.T) *sql.DB {
	t.Helper()

	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "fiber.sqlite3"))
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = db.Close()
	})

	return db
}

func Test_SQLite3_Config_SubSecond_GCInterval(t *testing.T) {
	// A sub-second interval used to truncate to zero and be replaced by the ten second default.
	require.Equal(t, 50*time.Millisecond, configDefault(Config{GCInterval: 50 * time.Millisecond}).GCInterval)

	require.Equal(t, ConfigDefault.GCInterval, configDefault(Config{GCInterval: 0}).GCInterval)
	require.Equal(t, ConfigDefault.GCInterval, configDefault(Config{GCInterval: -time.Second}).GCInterval)
}

func Test_SQLite3_Close_Twice(t *testing.T) {
	store := newTestStore(t)

	require.NoError(t, store.Close())
	require.NotPanics(t, func() {
		require.NoError(t, store.Close())
	})
}

func Test_SQLite3_Set_Sub_Second_Expiration(t *testing.T) {
	store := newTestStore(t)

	// The deadline is stored in whole seconds, so a sub-second expiration must round up.
	require.NoError(t, store.Set("john", []byte("doe"), 100*time.Millisecond))

	result, err := store.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), result, "key expired before its expiration")
}

func Test_SQLite3_NewFromConnection(t *testing.T) {
	db := openTempDB(t)

	store := NewFromConnection(db, Config{Table: "existing_storage", Reset: true})

	require.NoError(t, store.Set("john", []byte("doe"), 0))

	result, err := store.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), result)

	require.Same(t, db, store.Conn())

	// The handle is the caller's, so closing the storage must leave it usable.
	require.NoError(t, store.Close())
	require.NoError(t, db.Ping())
	require.ErrorIs(t, store.Set("jane", []byte("doe"), 0), ErrClosed)
}

func Test_SQLite3_NewFromConnection_Nil(t *testing.T) {
	require.Panics(t, func() {
		NewFromConnection(nil)
	})
}

func Test_SQLite3_Config_Defaults(t *testing.T) {
	require.Equal(t, ConfigDefault, configDefault())
	require.Equal(t, ConfigDefault, configDefault(Config{}))

	want := Config{
		Database:        "custom.sqlite3",
		Table:           "custom_table",
		GCInterval:      time.Minute,
		MaxIdleConns:    3,
		MaxOpenConns:    4,
		ConnMaxLifetime: time.Hour,
	}
	require.Equal(t, want, configDefault(want))

	// Pool sizes below one are replaced like unset ones.
	require.Equal(t, ConfigDefault, configDefault(Config{MaxIdleConns: -1, MaxOpenConns: -1}))
}

func Test_SQLite3_ValidateTableName(t *testing.T) {
	for _, name := range []string{"fiber_storage", "_t", "T1", "a_b_2"} {
		require.NoError(t, validateTableName(name), name)
	}

	for _, name := range []string{"1table", "bad-name", "with space", "x; DROP TABLE y", `quo"te`, "dot.ted"} {
		require.ErrorContains(t, validateTableName(name), "invalid table name", name)
	}
}

func Test_SQLite3_New_InvalidTableName(t *testing.T) {
	require.PanicsWithError(t, `sqlite3: invalid table name "bad-name": only letters, digits and underscores are allowed, and it may not start with a digit`, func() {
		New(Config{Database: filepath.Join(t.TempDir(), "invalid.sqlite3"), Table: "bad-name"})
	})

	db := openTempDB(t)

	require.Panics(t, func() {
		NewFromConnection(db, Config{Table: "x; DROP TABLE y"})
	})
	// A borrowed handle must survive the refusal.
	require.NoError(t, db.Ping())
}

func Test_SQLite3_New_PingFailure(t *testing.T) {
	// The parent directory does not exist, so the database file can not be opened.
	require.Panics(t, func() {
		New(Config{Database: filepath.Join(t.TempDir(), "missing", "dir", "fiber.sqlite3")})
	})

	db := openTempDB(t)
	require.NoError(t, db.Close())

	require.Panics(t, func() {
		NewFromConnection(db)
	})
}

func Test_SQLite3_New_ResetFailure(t *testing.T) {
	db := openTempDB(t)

	// DROP TABLE refuses to drop a view, so Reset fails on a name that is taken by one.
	_, err := db.Exec(`CREATE VIEW taken AS SELECT 1 AS k;`)
	require.NoError(t, err)
	_, dropErr := db.Exec(`DROP TABLE IF EXISTS taken;`)
	require.Error(t, dropErr)

	// The init that follows fails on the view too, so only the drop's own error proves Reset panicked.
	require.PanicsWithError(t, dropErr.Error(), func() {
		NewFromConnection(db, Config{Table: "taken", Reset: true})
	})

	// The view must be untouched and the borrowed handle still usable.
	var n int
	require.NoError(t, db.QueryRow(`SELECT k FROM taken;`).Scan(&n))
	require.Equal(t, 1, n)
}

func Test_SQLite3_New_InitFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "init.sqlite3")

	// A view holds the table's name: CREATE TABLE IF NOT EXISTS skips it and the index that follows
	// can not be built on a view, so the init statements fail whatever the index itself is called.
	seed, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = seed.Exec(`CREATE VIEW taken AS SELECT 1 AS k;`)
	require.NoError(t, err)
	require.NoError(t, seed.Close())

	require.Panics(t, func() {
		New(Config{Database: path, Table: "taken"})
	})
}

func Test_SQLite3_Closed(t *testing.T) {
	store := newTestStore(t)
	require.NoError(t, store.Set("john", []byte("doe"), 0))
	require.NoError(t, store.Close())

	ctx := context.Background()

	val, err := store.Get("john")
	require.ErrorIs(t, err, ErrClosed)
	require.Nil(t, val)

	val, err = store.GetWithContext(ctx, "john")
	require.ErrorIs(t, err, ErrClosed)
	require.Nil(t, val)

	require.ErrorIs(t, store.Set("john", []byte("doe"), 0), ErrClosed)
	require.ErrorIs(t, store.SetWithContext(ctx, "john", []byte("doe"), 0), ErrClosed)
	require.ErrorIs(t, store.Delete("john"), ErrClosed)
	require.ErrorIs(t, store.DeleteWithContext(ctx, "john"), ErrClosed)
	require.ErrorIs(t, store.Reset(), ErrClosed)
	require.ErrorIs(t, store.ResetWithContext(ctx), ErrClosed)
}

func Test_SQLite3_EmptyKeyAndValue(t *testing.T) {
	store := newTestStore(t)

	// Empty keys and values are ignored rather than stored.
	require.NoError(t, store.Set("", []byte("doe"), 0))
	require.NoError(t, store.Set("john", nil, 0))
	require.NoError(t, store.Set("john", []byte{}, 0))

	var count int
	require.NoError(t, store.Conn().QueryRow(`SELECT COUNT(*) FROM fiber_storage;`).Scan(&count))
	require.Equal(t, 0, count)

	val, err := store.Get("")
	require.NoError(t, err)
	require.Nil(t, val)

	require.NoError(t, store.Set("john", []byte("doe"), 0))
	require.NoError(t, store.Delete(""))

	val, err = store.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), val)
}

func Test_SQLite3_ContextCancelled(t *testing.T) {
	store := newTestStore(t)

	require.NoError(t, store.Set("john", []byte("doe"), 0))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	val, err := store.GetWithContext(ctx, "john")
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, val)

	require.ErrorIs(t, store.DeleteWithContext(ctx, "john"), context.Canceled)
	require.ErrorIs(t, store.ResetWithContext(ctx), context.Canceled)

	// Nothing was changed by the cancelled calls.
	val, err = store.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), val)
}

func Test_SQLite3_Get_ScanError(t *testing.T) {
	store := newTestStore(t)

	// A corrupted expiration column that is not a number can not be scanned.
	_, err := store.Conn().Exec(`INSERT INTO fiber_storage (k, v, e) VALUES ('broken', 'x', 'not-a-number');`)
	require.NoError(t, err)

	val, err := store.Get("broken")
	require.Error(t, err)
	require.Nil(t, val)
}

func Test_SQLite3_Operations_TableDropped(t *testing.T) {
	store := newTestStore(t)

	_, err := store.Conn().Exec(`DROP TABLE fiber_storage;`)
	require.NoError(t, err)

	val, err := store.Get("john")
	require.Error(t, err)
	require.Nil(t, val)
	require.Error(t, store.Set("john", []byte("doe"), 0))
	require.Error(t, store.Delete("john"))
	require.Error(t, store.Reset())
}

func Test_SQLite3_GC_RemovesExpiredOnly(t *testing.T) {
	store := New(Config{
		Database:   filepath.Join(t.TempDir(), "gc.sqlite3"),
		Reset:      true,
		GCInterval: 10 * time.Millisecond,
	})
	defer store.Close() //nolint:errcheck // best effort cleanup

	now := time.Now().Unix()
	for k, e := range map[string]int64{"expired": now - 100, "forever": 0, "future": now + 3600} {
		_, err := store.Conn().Exec(`INSERT INTO fiber_storage (k, v, e) VALUES (?, 'v', ?);`, k, e)
		require.NoError(t, err)
	}

	count := func(key string) int {
		var n int
		require.NoError(t, store.Conn().QueryRow(`SELECT COUNT(*) FROM fiber_storage WHERE k = ?;`, key).Scan(&n))
		return n
	}

	require.Eventually(t, func() bool { return count("expired") == 0 }, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, 1, count("forever"))
	require.Equal(t, 1, count("future"))
}

func Test_SQLite3_Concurrent_Clients(t *testing.T) {
	// A short busy timeout turns any contention between the storage's own statements into an error.
	store := New(Config{
		Database: filepath.Join(t.TempDir(), "fiber.sqlite3") + "?_busy_timeout=100",
		Reset:    true,
	})
	defer store.Close() //nolint:errcheck // best effort cleanup

	const clients = 32
	deadline := time.Now().Add(time.Second)
	errs := make(chan error, clients)

	var wg sync.WaitGroup
	for i := range clients {
		wg.Go(func() {
			key := fmt.Sprintf("session:%d", i)
			for time.Now().Before(deadline) {
				if err := store.Set(key, []byte("v"), time.Hour); err != nil {
					errs <- fmt.Errorf("set %s: %w", key, err)
					return
				}
				if _, err := store.Get(key); err != nil {
					errs <- fmt.Errorf("get %s: %w", key, err)
					return
				}
				if err := store.Delete(key); err != nil {
					errs <- fmt.Errorf("delete %s: %w", key, err)
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}
}

func Test_SQLite3_Writes_Wait_Their_Turn(t *testing.T) {
	store := New(Config{Database: filepath.Join(t.TempDir(), "fiber.sqlite3")})
	defer store.Close() //nolint:errcheck // best effort cleanup
	require.NoError(t, store.Set("john", []byte("doe"), time.Hour))

	require.NoError(t, store.queue.Acquire(context.Background(), writeWeight))
	wait := func() context.Context {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		t.Cleanup(cancel)
		return ctx
	}
	require.ErrorIs(t, store.SetWithContext(wait(), "jane", []byte("doe"), 0), context.DeadlineExceeded)
	require.ErrorIs(t, store.DeleteWithContext(wait(), "john"), context.DeadlineExceeded)
	require.ErrorIs(t, store.ResetWithContext(wait()), context.DeadlineExceeded)
	store.gc(wait(), time.Now().Add(2*time.Hour))
	store.queue.Release(writeWeight)

	var rows int
	require.NoError(t, store.db.QueryRow("SELECT COUNT(*) FROM fiber_storage").Scan(&rows))
	require.Equal(t, 1, rows)
}

func Test_SQLite3_Queued_Behind_A_Blocked_Write(t *testing.T) {
	for _, tc := range []struct {
		mode     string
		getWaits bool
	}{{mode: "DELETE", getWaits: true}, {mode: "WAL", getWaits: false}} {
		t.Run(tc.mode, func(t *testing.T) {
			dsn := filepath.Join(t.TempDir(), "fiber.sqlite3") + "?_busy_timeout=2000&_journal_mode=" + tc.mode
			store := New(Config{Database: dsn})
			defer store.Close() //nolint:errcheck // best effort cleanup
			require.NoError(t, store.Set("john", []byte("doe"), 0))

			// Another handle holds SQLite's write lock, so the next write of the storage waits for it at the head of the queue.
			other, err := sql.Open("sqlite3", dsn)
			require.NoError(t, err)
			defer other.Close() //nolint:errcheck // best effort cleanup
			tx, err := other.Begin()
			require.NoError(t, err)
			_, err = tx.Exec("INSERT INTO fiber_storage (k, v, e) VALUES ('held', 'x', 0)")
			require.NoError(t, err)

			blocked := make(chan error, 1)
			go func() { blocked <- store.Set("jane", []byte("doe"), 0) }()
			require.Eventually(t, func() bool {
				if store.queue.TryAcquire(1) {
					store.queue.Release(1)
					return false
				}
				return true
			}, time.Second, time.Millisecond)

			start := time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			require.ErrorIs(t, store.SetWithContext(ctx, "doe", []byte("x"), 0), context.DeadlineExceeded)

			ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			val, err := store.GetWithContext(ctx, "john")
			if tc.getWaits {
				require.ErrorIs(t, err, context.DeadlineExceeded)
			} else {
				require.NoError(t, err)
				require.Equal(t, []byte("doe"), val)
			}
			require.Less(t, time.Since(start), time.Second)

			require.NoError(t, tx.Rollback())
			require.NoError(t, <-blocked)
		})
	}
}

func Test_SQLite3_Close_BorrowedHandleClosed(t *testing.T) {
	// A closed borrowed handle is not the storage's to report on, and Close stays clean.
	db := openTempDB(t)

	store := NewFromConnection(db)
	require.NoError(t, db.Close())
	require.NoError(t, store.Close())
	require.NoError(t, store.Close())
}

// tableIndexes returns the names of the indexes on table, leaving out the primary key's own.
func tableIndexes(t *testing.T, db *sql.DB, table string) []string {
	t.Helper()

	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = ? AND sql IS NOT NULL;`, table)
	require.NoError(t, err)
	defer rows.Close() //nolint:errcheck // read to the end below

	var names []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		names = append(names, name)
	}
	require.NoError(t, rows.Err())

	return names
}

// gcPlan returns how SQLite runs the storage's garbage collection statement.
func gcPlan(t *testing.T, store *Storage) string {
	t.Helper()

	var id, parent, notUsed int
	var detail string
	require.NoError(t, store.Conn().QueryRow("EXPLAIN QUERY PLAN "+store.sqlGC, time.Now().Unix()).Scan(&id, &parent, &notUsed, &detail))

	return detail
}

func Test_SQLite3_Expiry_Index_Per_Table(t *testing.T) {
	// SQLite names indexes per database file, so under one name for all tables only the first table
	// of a file got an index and garbage collection read every row of the others.
	path := filepath.Join(t.TempDir(), "fiber.sqlite3")

	// Each table is opened twice: a restart must not index it again.
	for _, table := range []string{"sessions", "cache", "sessions", "cache"} {
		store := New(Config{Database: path, Table: table})

		require.Contains(t, gcPlan(t, store), "USING INDEX", "garbage collection of table %s", table)
		require.Len(t, tableIndexes(t, store.Conn(), table), 1, "indexes of table %s", table)
		require.NoError(t, store.Close())
	}
}

func Test_SQLite3_Expiry_Index_Migration(t *testing.T) {
	// A file as earlier versions left it: the index is called e and belongs to the table created first.
	db := openTempDB(t)
	for _, query := range []string{
		fmt.Sprintf(initQuery[0], "sessions"),
		`CREATE INDEX IF NOT EXISTS e ON sessions (e);`,
		fmt.Sprintf(initQuery[0], "cache"),
		`CREATE INDEX IF NOT EXISTS e ON cache (e);`,
		`INSERT INTO cache (k, v, e) VALUES ('john', 'doe', 0);`,
	} {
		_, err := db.Exec(query)
		require.NoError(t, err)
	}
	require.Equal(t, []string{"e"}, tableIndexes(t, db, "sessions"))
	require.Empty(t, tableIndexes(t, db, "cache"))

	// The table that owns the old index keeps it and gets no second one, the other gets its own.
	for table, index := range map[string]string{"sessions": "e", "cache": "idx_cache_e"} {
		store := NewFromConnection(db, Config{Table: table})

		require.Equal(t, []string{index}, tableIndexes(t, db, table))
		require.Contains(t, gcPlan(t, store), "USING INDEX "+index)
		require.NoError(t, store.Close())
	}

	store := NewFromConnection(db, Config{Table: "cache"})
	defer store.Close() //nolint:errcheck // best effort cleanup

	val, err := store.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), val)
}

// A partial index on e cannot serve the collector's delete, so the table still gets a full one.
func Test_SQLite3_Expiry_Index_Ignores_Partial(t *testing.T) {
	path := filepath.Join(t.TempDir(), "partial.sqlite3")
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TABLE fiber_storage (k VARCHAR(64) PRIMARY KEY NOT NULL DEFAULT '', v BLOB NOT NULL, e BIGINT NOT NULL DEFAULT '0');
		CREATE INDEX e_partial ON fiber_storage (e) WHERE e > 100;`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	store := New(Config{Database: path})
	defer store.Close() //nolint:errcheck // best effort cleanup

	var n int
	require.NoError(t, store.Conn().QueryRow(`SELECT COUNT(*) FROM pragma_index_list('fiber_storage') WHERE name = 'idx_fiber_storage_e'`).Scan(&n))
	require.Equal(t, 1, n)
}

// The switch to queued reads waits for the reads already outside the queue, but a caller whose context ends
// meanwhile returns instead of holding the write queue until those reads are done.
func Test_SQLite3_QueueReads_Honours_Context(t *testing.T) {
	store := New(Config{Database: "file:" + filepath.Join(t.TempDir(), "drain.sqlite3") + "?_journal_mode=WAL"})
	defer store.Close() //nolint:errcheck // best effort cleanup
	require.True(t, store.walReads)

	// Stands for a Get outside the queue that has not consumed its row yet.
	require.True(t, store.skipQueue())

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- store.queueReads(ctx) }()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(5 * time.Second):
		t.Fatal("queueReads did not return when its context ended")
	}
	require.False(t, store.skipQueue(), "a read after the switch queues")

	// Once the read is done, the switch completes.
	store.unqueued.RUnlock()
	require.NoError(t, store.queueReads(context.Background()))
}

func Test_SQLite3_WAL_Shared_Cache(t *testing.T) {
	// Connections that share a cache lock tables among themselves even in WAL mode, so reads cannot stay outside the queue.
	for name, open := range map[string]func(t *testing.T, dsn string) *Storage{
		"New": func(_ *testing.T, dsn string) *Storage { return New(Config{Database: dsn}) },
		"NewFromConnection": func(t *testing.T, dsn string) *Storage {
			db, err := sql.Open("sqlite3", dsn)
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			return NewFromConnection(db)
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := open(t, "file:"+filepath.Join(t.TempDir(), "fiber.sqlite3")+"?cache=shared&_journal_mode=WAL")
			defer store.Close() //nolint:errcheck // best effort cleanup
			require.True(t, store.walReads)
			require.NoError(t, store.Set("john", []byte("doe"), 0))

			const readers = 8
			stop := make(chan struct{})
			getErrs := make(chan error, readers)

			var wg sync.WaitGroup
			for range readers {
				wg.Go(func() {
					for {
						select {
						case <-stop:
							return
						default:
						}
						if val, err := store.Get("john"); err != nil || string(val) != "doe" {
							getErrs <- fmt.Errorf("get john: %q, %w", val, err)
							return
						}
					}
				})
			}

			var setErr error
			for range 2000 {
				if setErr = store.Set("jane", []byte("doe"), 0); setErr != nil {
					break
				}
			}
			delErr := store.Delete("jane")
			close(stop)
			wg.Wait()
			close(getErrs)

			require.NoError(t, setErr)
			require.NoError(t, delErr)
			for err := range getErrs {
				require.NoError(t, err)
			}
		})
	}
}

func Test_SQLite3_StatementCache(t *testing.T) {
	require.Equal(t, "x.db?_stmt_cache_size=8", withStmtCache("x.db"))
	require.Equal(t, ":memory:?_stmt_cache_size=8", withStmtCache(":memory:"))
	require.Equal(t, "file:x.db?cache=shared&_stmt_cache_size=8", withStmtCache("file:x.db?cache=shared"))
	require.Equal(t, "?x.db", withStmtCache("?x.db"), "a file name, in which go-sqlite3 looks for no parameters")

	// allocs reports what a Get allocates, which is more when its statement is compiled each time.
	allocs := func(params string) float64 {
		store := New(Config{Database: filepath.Join(t.TempDir(), "x.db") + params, ConnMaxLifetime: time.Hour})
		defer store.Close() //nolint:errcheck // best effort cleanup
		require.NoError(t, store.Set("john", []byte("doe"), 0))

		return testing.AllocsPerRun(100, func() {
			val, err := store.Get("john")
			require.NoError(t, err)
			require.Equal(t, []byte("doe"), val)
		})
	}
	require.Less(t, allocs(""), allocs("?_stmt_cache_size=0"), "a size in the DSN wins over the default")
}

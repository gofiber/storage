package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

// serverStatus reads one of the server's global counters.
func serverStatus(t testing.TB, db *sql.DB, name string) int {
	t.Helper()

	var n int
	require.NoError(t, db.QueryRow("SHOW GLOBAL STATUS LIKE '"+name+"'").Scan(new(string), &n))
	return n
}

// exercise runs every operation that uses a statement.
func exercise(t testing.TB, store *Storage, key string) {
	t.Helper()

	require.NoError(t, store.Set(key, []byte("doe"), time.Hour))
	require.NoError(t, store.Set(key, []byte("roe"), 0))
	val, err := store.Get(key)
	require.NoError(t, err)
	require.Equal(t, []byte("roe"), val)
	require.NoError(t, store.Delete(key))
	val, err = store.Get(key)
	require.NoError(t, err)
	require.Nil(t, val)
}

func Test_MYSQL_Statements(t *testing.T) {
	c := mustStartMySQL(t)
	dsn, err := c.ConnectionString(context.Background())
	require.NoError(t, err)

	// One connection, so each statement is prepared once.
	open := func(t *testing.T, dsn string) *sql.DB {
		db, err := sql.Open("mysql", dsn)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		db.SetMaxOpenConns(1)
		return db
	}

	t.Run("prepared once", func(t *testing.T) {
		db := open(t, dsn)
		store := NewFromConnection(db, Config{Table: "stmt_once", Reset: true, GCInterval: time.Hour})
		defer store.Close() //nolint:errcheck // best effort cleanup

		before := serverStatus(t, db, "Com_stmt_prepare")
		for i := range 10 {
			exercise(t, store, fmt.Sprintf("key-%d", i))
		}
		require.Equal(t, before, serverStatus(t, db, "Com_stmt_prepare"))
	})

	t.Run("survives changes to the table", func(t *testing.T) {
		db := open(t, dsn)
		store := NewFromConnection(db, Config{Table: "stmt_ddl", Reset: true, GCInterval: time.Hour})
		defer store.Close() //nolint:errcheck // best effort cleanup
		exercise(t, store, "john")

		require.NoError(t, store.Set("john", []byte("doe"), 0))
		require.NoError(t, store.Reset())
		val, err := store.Get("john")
		require.NoError(t, err)
		require.Nil(t, val)
		exercise(t, store, "john")

		// Another instance drops the table and creates it again.
		other := New(Config{ConnectionURI: dsn, Table: "stmt_ddl", Reset: true, GCInterval: time.Hour})
		defer other.Close() //nolint:errcheck // best effort cleanup
		exercise(t, store, "john")
	})

	t.Run("not prepared when the connection interpolates", func(t *testing.T) {
		interpolating, err := c.ConnectionString(context.Background(), "interpolateParams=true")
		require.NoError(t, err)
		db := open(t, interpolating)

		before := serverStatus(t, db, "Com_stmt_prepare")
		store := NewFromConnection(db, Config{Table: "stmt_interpolated", Reset: true, GCInterval: time.Hour})
		defer store.Close() //nolint:errcheck // best effort cleanup
		exercise(t, store, "john")

		// The collector prepares nothing either.
		_, err = db.Exec("INSERT INTO stmt_interpolated (k, v, e) VALUES ('expired', 'v', 1)")
		require.NoError(t, err)
		store.gc(context.Background(), time.Now())
		var left int
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM stmt_interpolated WHERE k = 'expired'").Scan(&left))
		require.Zero(t, left)
		require.Equal(t, before, serverStatus(t, db, "Com_stmt_prepare"))
	})

	t.Run("lost by the server", func(t *testing.T) {
		db := open(t, dsn)
		store := NewFromConnection(db, Config{Table: "stmt_lost", Reset: true, GCInterval: time.Hour})
		defer store.Close() //nolint:errcheck // best effort cleanup

		for _, code := range []int{errUnknownStmtHandler, errNeedReprepare} {
			// A prepared CALL that fails the way a statement the server lost does.
			proc := fmt.Sprintf("lost_%d", code)
			_, err := db.Exec(fmt.Sprintf(
				"CREATE PROCEDURE %s(IN k VARBINARY(256)) SIGNAL SQLSTATE 'HY000' SET MYSQL_ERRNO = %d", proc, code))
			require.NoError(t, err)
			lost, err := db.Prepare("CALL " + proc + "(?)")
			require.NoError(t, err)
			_, err = lost.Exec("john")
			require.True(t, isStatementLost(err), "%v", err)

			require.NoError(t, store.Set("john", []byte("doe"), 0))
			sel := statement{db: db, stmt: lost, query: store.selectStmt.query}
			var data []byte
			var exp int64
			require.NoError(t, sel.scanRow(context.Background(), "john", &data, &exp))
			require.Equal(t, []byte("doe"), data)

			del := statement{db: db, stmt: lost, query: store.deleteStmt.query}
			require.NoError(t, del.exec(context.Background(), "john"))
			val, err := store.Get("john")
			require.NoError(t, err)
			require.Nil(t, val)
		}
	})

	t.Run("not broken by an argument the server refuses", func(t *testing.T) {
		db := open(t, dsn)
		store := NewFromConnection(db, Config{Table: "stmt_refused", Reset: true, GCInterval: time.Hour})
		defer store.Close() //nolint:errcheck // best effort cleanup

		var limit int
		require.NoError(t, db.QueryRow("SELECT @@max_allowed_packet").Scan(&limit))
		tooLong := make([]byte, limit+1)

		// Each error is the server's, so the one connection stays in use.
		var myErr *mysqldriver.MySQLError
		require.ErrorAs(t, store.Set("john", tooLong, 0), &myErr)
		exercise(t, store, "john")
		_, err := store.Get(string(tooLong))
		require.ErrorAs(t, err, &myErr)
		exercise(t, store, "john")
		require.ErrorAs(t, store.Delete(string(tooLong)), &myErr)
		exercise(t, store, "john")
	})

	t.Run("not broken by a server with a small packet limit", func(t *testing.T) {
		cfg, err := mysqldriver.ParseDSN(dsn)
		require.NoError(t, err)
		cfg.User = "root"
		root := open(t, cfg.FormatDSN())
		_, err = root.Exec("SET GLOBAL max_allowed_packet = 32768")
		require.NoError(t, err)
		defer root.Exec("SET GLOBAL max_allowed_packet = DEFAULT") //nolint:errcheck // best effort cleanup

		// The client asks each new connection for the limit and splits long arguments to fit it.
		small, err := c.ConnectionString(context.Background(), "maxAllowedPacket=0")
		require.NoError(t, err)
		store := NewFromConnection(open(t, small), Config{Table: "stmt_small", Reset: true, GCInterval: time.Hour})
		defer store.Close() //nolint:errcheck // best effort cleanup

		tooLong := make([]byte, 40_000)
		require.LessOrEqual(t, len(tooLong), maxStmtArg)
		var myErr *mysqldriver.MySQLError
		require.ErrorAs(t, store.Set("john", tooLong, 0), &myErr)
		exercise(t, store, "john")
		_, err = store.Get(string(tooLong))
		require.ErrorAs(t, err, &myErr)
		exercise(t, store, "john")
		require.ErrorAs(t, store.Delete(string(tooLong)), &myErr)
		exercise(t, store, "john")
	})

	t.Run("released on Close of a borrowed handle", func(t *testing.T) {
		db := open(t, dsn)
		before := serverStatus(t, db, "Prepared_stmt_count")
		store := NewFromConnection(db, Config{Table: "stmt_released", Reset: true, GCInterval: time.Hour})
		exercise(t, store, "john")
		require.Equal(t, before+3, serverStatus(t, db, "Prepared_stmt_count"))

		require.NoError(t, store.Close())
		require.Eventually(t, func() bool {
			return serverStatus(t, db, "Prepared_stmt_count") == before
		}, 10*time.Second, 10*time.Millisecond)
	})

	t.Run("a stalled call does not hold Close open", func(t *testing.T) {
		db := open(t, dsn)
		db.SetMaxOpenConns(0)
		store := NewFromConnection(db, Config{Table: "stmt_stalled", Reset: true, GCInterval: time.Hour})
		require.NoError(t, store.Set("john", []byte("doe"), 0))

		// The row lock makes the Set wait until the transaction ends.
		tx, err := db.Begin()
		require.NoError(t, err)
		defer tx.Rollback() //nolint:errcheck // a no-op once rolled back
		_, err = tx.Exec("UPDATE stmt_stalled SET e = 0, v = 'x' WHERE k = 'john'")
		require.NoError(t, err)
		set := make(chan error, 1)
		go func() { set <- store.Set("john", []byte("roe"), 0) }()
		require.Eventually(t, func() bool {
			var n int
			err := db.QueryRow("SELECT COUNT(*) FROM information_schema.processlist WHERE info LIKE 'INSERT INTO stmt_stalled%'").Scan(&n)
			return err == nil && n > 0
		}, 10*time.Second, 10*time.Millisecond)

		closed := make(chan error, 1)
		go func() { closed <- store.Close() }()
		select {
		case err := <-closed:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("Close waited for the stalled Set")
		}

		// A call that Close let through still runs, and must not wait for the stalled one.
		time.Sleep(100 * time.Millisecond) // for the statements to be waiting to be closed
		accepted := make(chan error, 1)
		go func() { accepted <- store.insertStmt.exec(context.Background(), "jane", "doe", 0, "doe", 0) }()
		select {
		case err := <-accepted:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("an accepted Set waited for the stalled one")
		}
		require.NoError(t, tx.Rollback())
		require.NoError(t, <-set)
	})
}

func Test_MYSQL_IsStatementLost(t *testing.T) {
	require.False(t, isStatementLost(nil))
	require.False(t, isStatementLost(sql.ErrNoRows))
	require.False(t, isStatementLost(&mysqldriver.MySQLError{Number: 1064}))
	require.True(t, isStatementLost(&mysqldriver.MySQLError{Number: errUnknownStmtHandler}))
	require.True(t, isStatementLost(fmt.Errorf("wrapped: %w", &mysqldriver.MySQLError{Number: errNeedReprepare})))
	require.True(t, isStatementLost(&mysqldriver.MySQLError{Number: errUnknown,
		Message: "Parameter of prepared statement which is set through mysql_send_long_data() is longer than 'max_allowed_packet' bytes"}))
	require.False(t, isStatementLost(&mysqldriver.MySQLError{Number: errUnknown, Message: "Unknown error"}))
	require.False(t, isStatementLost(errors.New("other")))
}

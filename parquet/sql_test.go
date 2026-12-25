//go:build cgo

package parquet

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"github.com/stretchr/testify/require"
)

// query returns the rows of a result, one string for each, columns separated by a space.
func query(db *sql.DB, q string, args ...any) (out []string, err error) {
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		names, _ := rows.Columns()
		line, vals, ptrs := make([]string, len(names)), make([]any, len(names)), make([]any, len(names))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		for i, v := range vals {
			if b, ok := v.([]byte); ok {
				v = string(b)
			}
			line[i] = fmt.Sprint(v)
		}
		out = append(out, strings.Join(line, " "))
	}
	return out, rows.Err()
}

func requireRows(t *testing.T, s *Storage, q string, want ...string) {
	t.Helper()
	got, err := query(s.Conn(), q)
	require.NoError(t, err, q)
	require.Equal(t, want, got, q)
}

var shopColumns = []Column{
	{Name: "status"}, {Name: "total", Type: Float}, {Name: "items", Type: Int}, {Name: "gift", Type: Bool},
	{Name: "country", Path: "customer.country"}, {Name: "Order No", Path: "no"}, {Name: "userID", Path: "user", Type: Int},
}

// shop opens a store with three orders, and with two entries that must not break the queries for those.
func shop(t *testing.T) *Storage {
	t.Helper()
	s := openTest(t, Config{Columns: shopColumns})
	for key, value := range map[string]string{
		"order:1": `{"status":"paid","total":45.5,"items":2,"gift":true,"customer":{"country":"ES"},"no":"A-1","user":7}`,
		"order:2": `{"status":"paid","total":10,"items":1,"gift":false,"customer":{"country":"PR"},"no":"A-2","user":7}`,
		"order:3": `{"status":"open","total":4.5,"items":9,"customer":{"country":"ES"}}`,
		"session": "\x82\xa4name packed",
		"bad\xff": "{\"status\":\"p\xff\"}",
	} {
		require.NoError(t, s.Set(key, []byte(value), 0))
	}
	return s
}

func Test_Parquet_SQL_Queries(t *testing.T) {
	s := shop(t)
	requireRows(t, s, "SELECT count(*), sum(size) FROM storage", "5 294")
	requireRows(t, s, "SELECT country, sum(total) FROM storage WHERE status = 'paid' GROUP BY country ORDER BY country", "ES 45.5", "PR 10")
	requireRows(t, s, "SELECT key, status, items, gift FROM storage ORDER BY key",
		"bad\uFFFD p\uFFFD <nil> <nil>", "order:1 paid 2 true", "order:2 paid 1 false", "order:3 open 9 <nil>", "session <nil> <nil> <nil>")
	requireRows(t, s, "SELECT key, rank() OVER (PARTITION BY country ORDER BY total DESC) FROM storage WHERE total IS NOT NULL ORDER BY key", "order:1 1", "order:2 1", "order:3 2")
	requireRows(t, s, `SELECT "Order No", "userID" FROM storage WHERE "userID" = 7 ORDER BY 1`, "A-1 7", "A-2 7")
	requireRows(t, s, "SELECT value FROM storage WHERE key = 'session'", "\x82\xa4name packed")
	requireRows(t, s, "SELECT count(*) FROM storage a JOIN fiber.public.storage b USING (key)", "5")
	requireRows(t, s, "SELECT table_name FROM information_schema.tables WHERE table_schema = 'public'", "storage")
	got, err := query(s.Conn(), "SELECT key FROM storage WHERE total > ? AND status = ?", 40, "paid")
	require.NoError(t, err)
	require.Equal(t, []string{"order:1"}, got)
}

// The workflow runs this test by its name ahead of all others, so that a failed download of DataFusion can be tried again.
func Test_Parquet_SQL_Times(t *testing.T) {
	s := openTest(t, Config{})
	start := time.Now().Truncate(time.Microsecond)
	require.NoError(t, s.Set("a", []byte("1"), time.Hour))
	require.NoError(t, s.Set("b", []byte("2"), 0))
	requireRows(t, s, "SELECT key FROM storage WHERE expires_at < now() + interval '2 hours'", "a")
	requireRows(t, s, "SELECT key FROM storage WHERE expires_at IS NULL", "b")
	var created, expires time.Time
	require.NoError(t, s.Conn().QueryRow("SELECT created_at, expires_at FROM storage WHERE key = 'a' AND created_at >= $1", start).Scan(&created, &expires))
	require.WithinDuration(t, start, created, time.Minute)
	require.WithinDuration(t, created.Add(time.Hour), expires, 10*time.Microsecond)
}

// With Reset, New starts over with other entries than those it has read.
func Test_Parquet_SQL_EmptyStore(t *testing.T) {
	s := shop(t)
	require.NoError(t, s.Close())
	s = openTest(t, Config{Path: s.path, Reset: true, Columns: shopColumns})
	for _, column := range []string{"key", "value", "size", "created_at", "expires_at", "status", "total", "items", "gift"} {
		requireRows(t, s, "SELECT "+column+" FROM storage WHERE "+column+" IS NOT NULL ORDER BY "+column)
	}
	requireRows(t, s, "SELECT max(total), count(*) FROM storage", "<nil> 0")
	require.NoError(t, s.Set("a", []byte("1"), 0))
	requireRows(t, s, "SELECT key FROM storage", "a")
}

func Test_Parquet_SQL_TableCannotBeChanged(t *testing.T) {
	s := shop(t)
	requireRows(t, s, "DROP TABLE IF EXISTS storage") // reports no error, and does nothing
	for _, q := range []string{
		"INSERT INTO storage (key) VALUES ('x')", "UPDATE storage SET key = 'x'", "DELETE FROM storage", "TRUNCATE TABLE storage",
		"DROP TABLE storage", "DROP TABLE fiber.public.storage", "CREATE TABLE storage AS SELECT 1 AS key",
		"CREATE OR REPLACE TABLE storage AS SELECT 1 AS key", "CREATE OR REPLACE VIEW storage AS SELECT 1 AS key", "DROP SCHEMA public CASCADE",
		"SELECT * FROM entries", `SELECT * FROM "Storage"`, "SELECT * FROM other.storage", // there is no other table either
	} {
		_, err := s.Conn().Exec(q)
		require.Error(t, err, q)
		requireRows(t, s, "SELECT count(*) FROM storage", "5")
	}
}

// A view keeps the table that it was made with, so the table must read the entries anew each time. A table made from the
// file has the same rows: DataFusion's own Parquet reader shares no code with the writer.
func Test_Parquet_SQL_ViewAndFile(t *testing.T) {
	s := shop(t)
	const columns = `key, encode(value, 'hex'), size, created_at, expires_at, status, total, items, gift, country, "Order No", "userID"`
	for _, q := range []string{"CREATE DATABASE app", "CREATE SCHEMA app.public", "CREATE VIEW app.public.live AS SELECT " + columns + " FROM storage"} {
		requireRows(t, s, q)
	}
	requireRows(t, s, "SELECT count(*) FROM app.public.live", "5")
	require.NoError(t, s.Set("more", []byte(`{"status":"paid"}`), time.Hour))
	require.NoError(t, s.Flush())
	requireRows(t, s, "CREATE EXTERNAL TABLE app.public.file STORED AS PARQUET LOCATION '"+s.path+"'")
	live, err := query(s.Conn(), "SELECT * FROM app.public.live ORDER BY key")
	require.NoError(t, err)
	require.Len(t, live, 6)
	requireRows(t, s, "SELECT "+columns+" FROM app.public.file ORDER BY key", live...)
}

// large opens a store with 500 entries of 20 KB, which is more than one batch.
func large(t *testing.T, change ...func(*options)) *Storage {
	t.Helper()
	s := openTest(t, Config{}, change...)
	for i := range 500 {
		require.NoError(t, s.Set(fmt.Sprint(i), noise(20_000), 0))
	}
	return s
}

func Test_Parquet_SQL_CancelledQuery(t *testing.T) {
	s := large(t)
	e, _ := s.entries.get("0")
	held := weak.Make(&e.value[0])
	e = entry{}

	ctx, cancel := context.WithCancel(t.Context())
	rows, err := s.Conn().QueryContext(ctx, "SELECT value FROM storage")
	require.NoError(t, err)
	require.True(t, rows.Next())
	r, err := s.QueryArrow(ctx, "SELECT value FROM storage")
	require.NoError(t, err)
	defer r.Release()
	require.True(t, r.Next())
	require.Less(t, r.RecordBatch().NumRows(), int64(500), "there has to be more")
	cancel()
	require.False(t, r.Next())
	require.ErrorIs(t, r.Err(), context.Canceled, "part of the rows is not a result")
	require.Eventually(t, func() bool { return errors.Is(rows.Err(), context.Canceled) }, patience, time.Millisecond)
	require.NoError(t, s.Reset())
	require.Eventually(t, func() bool {
		runtime.GC()
		return held.Value() == nil && s.Conn().Stats().InUse == 0
	}, patience, 10*time.Millisecond, "neither the copies of the entries nor the connections are held any more")
	_, err = s.QueryArrow(ctx, "SELECT 1")
	require.ErrorIs(t, err, context.Canceled)
}

// Queries that are running finish, and later ones are refused.
func Test_Parquet_SQL_Close(t *testing.T) {
	var db *sql.DB
	var late error // of a query that comes in while Close writes the file
	s := large(t, func(o *options) {
		o.disk = testDisk{before: func(op, _ string) error {
			if op == "rename" {
				late = db.Ping()
			}
			return nil
		}}
	})
	db = s.Conn()
	rows, err := db.Query("SELECT value FROM storage")
	require.NoError(t, err)
	defer rows.Close()
	r, err := s.QueryArrow(t.Context(), "SELECT value FROM storage")
	require.NoError(t, err)
	defer r.Release()
	require.NoError(t, s.Close())
	require.ErrorContains(t, late, "database is closed")
	n, batches := 0, 0
	for rows.Next() {
		n++
	}
	require.NoError(t, rows.Err())
	require.Equal(t, 500, n)
	for ; r.Next(); batches++ {
		n -= int(r.RecordBatch().NumRows())
	}
	require.NoError(t, r.Err())
	require.Zero(t, n)
	require.Greater(t, batches, 1)
	_, err = s.QueryArrow(t.Context(), "SELECT 1")
	require.ErrorIs(t, err, ErrClosed)
	require.Same(t, db, s.Conn())
}

func Test_Parquet_SQL_LeavesNothingBehind(t *testing.T) {
	begin := time.Now()
	leavesNothingBehind(t, Config{}, func(s *Storage) {
		r, err := s.QueryArrow(t.Context(), "SELECT 1")
		require.NoError(t, err)
		r.Release() // without reading it
		loading, unused := newConnector(s.table), newConnector(s.table)
		loading.once.Do(func() { go loading.load() })
		require.NoError(t, errors.Join(loading.Close(), unused.Close()))
		_, err = unused.Connect(t.Context()) // for a query that came in just before
		require.ErrorIs(t, err, ErrClosed)
	})
	require.Less(t, time.Since(begin), patience, "each Close waits a second")
}

func Test_Parquet_QueryArrow(t *testing.T) {
	s := shop(t)
	// All columns fit into a Parquet file, and a cast to text does too. DataFusion makes that a view, unless told otherwise.
	r, err := s.QueryArrow(t.Context(), "SELECT *, CAST(value AS VARCHAR) AS body FROM storage WHERE status = ? ORDER BY key", "paid")
	require.NoError(t, err)
	w, err := pqarrow.NewFileWriter(r.Schema(), io.Discard, nil, pqarrow.DefaultWriterProps())
	require.NoError(t, err)
	require.True(t, r.Next())
	require.NoError(t, errors.Join(w.Write(r.RecordBatch()), w.Close()))
	keys := r.RecordBatch().Column(0).(*array.String)
	taken := []string{keys.Value(0), keys.Value(1)}
	require.False(t, r.Next())
	require.NoError(t, r.Err())
	r.Release()
	require.Equal(t, []string{"order:1", "order:2"}, taken, "DataFusion would have used their memory again")

	_, err = s.QueryArrow(t.Context(), "SELECT nothing FROM storage")
	require.ErrorContains(t, err, "nothing")
	r, err = s.QueryArrow(t.Context(), "SELECT CAST(key AS INT) FROM storage") // fails only once it runs
	require.NoError(t, err)
	require.False(t, r.Next())
	require.ErrorContains(t, r.Err(), "parquet: query "+s.path)
	require.Zero(t, s.Conn().Stats().InUse, "every connection is given back")
}

func check(ok bool, what string, args ...any) {
	if !ok {
		log.Fatalf(what, args...)
	}
}

func init() {
	children["load fails"], children["load hangs"] = childLoadFails, childLoadHangs
}

// DataFusion is loaded once in a process, so each case needs a process of its own.
func Test_Parquet_SQL_Loading(t *testing.T) {
	for _, name := range []string{"load fails", "load hangs"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir() // holds no library, so it has to be downloaded
			require.NoError(t, child(t, name, "PARQUET_PATH="+dir+"/test.parquet", "HOME="+dir, "XDG_CACHE_HOME="+dir, "DATAFUSION_GO_LIBRARY=").Run())
		})
	}
}

// downloadFrom opens a store for which datafusion-go downloads its library from h.
func downloadFrom(h http.HandlerFunc) *Storage {
	server := httptest.NewTLSServer(h)
	http.DefaultTransport = server.Client().Transport // trusts the server's certificate
	check(os.Setenv("DATAFUSION_GO_DOWNLOAD_BASE", server.URL) == nil, "setenv")
	return New(Config{Path: os.Getenv("PARQUET_PATH")})
}

func childLoadFails() {
	var requests atomic.Int64
	s := downloadFrom(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(w, "bad gateway", http.StatusBadGateway)
	})
	check(s.Set("a", []byte("1"), 0) == nil && s.Flush() == nil && New(Config{Path: s.path + "2"}).Close() == nil, "Set, Flush and Close")
	time.Sleep(50 * time.Millisecond)
	check(requests.Load() == 0, "without SQL nothing is downloaded")
	first := s.Conn().Ping()
	check(first != nil && strings.Contains(first.Error(), "502") && strings.HasSuffix(first.Error(), "; SQL stays off until the app is restarted"), "the reason is reported: %v", first)
	asked := requests.Load()
	second := s.Conn().Ping()
	check(second != nil && second.Error() == first.Error() && requests.Load() == asked, "and stays, without another download: %v", second)
	check(s.Set("a", []byte("2"), 0) == nil && s.Close() == nil, "all else works")
}

func childLoadHangs() {
	s := downloadFrom(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err := s.Conn().PingContext(ctx)
	check(errors.Is(err, context.DeadlineExceeded), "a query waits no longer than its deadline: %v", err)

	waiting := make(chan error, 1) // for a query without a deadline
	go func() { waiting <- s.Conn().Ping() }()
	for s.Conn().Stats().OpenConnections == 0 { // counts those being opened
		time.Sleep(time.Millisecond)
	}
	time.AfterFunc(patience, func() { check(false, "Close or a query waits for the download") })
	check(s.Close() == nil, "Close")
	check(errors.Is(<-waiting, ErrClosed), "the reason is that the storage is closed")
}

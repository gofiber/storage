package surrealdb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/surrealdb/surrealdb.go/pkg/connection"
	"github.com/surrealdb/surrealdb.go/pkg/models"
	"github.com/surrealdb/surrealdb.go/surrealcbor"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/surrealdb"

	surrealdbclient "github.com/surrealdb/surrealdb.go"
)

var (
	// surrealDb is the default image used for running surrealdb in tests.
	surrealDb                   = "surrealdb/surrealdb:v3"
	surrealDbImageEnvVar string = "TEST_SURREALDB_IMAGE"
	surrealDbUser        string = "root"
	surrealDbPass        string = "root"
)

// The tests share one SurrealDB container, started on first use and terminated in TestMain, so that they do
// not each pay the container start-up cost. Each test works in a table of its own, named after it.
var (
	sharedOnce      sync.Once
	sharedContainer *surrealdb.SurrealDBContainer
	sharedURL       string
	sharedErr       error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if sharedContainer != nil {
		_ = testcontainers.TerminateContainer(sharedContainer)
	}
	os.Exit(code)
}

// newTestConfig returns a Config for the shared container, on a table named after the test.
func newTestConfig(t testing.TB) Config {
	t.Helper()

	sharedOnce.Do(func() {
		ctx := context.Background()

		img := surrealDb
		if imgFromEnv := os.Getenv(surrealDbImageEnvVar); imgFromEnv != "" {
			img = imgFromEnv
		}
		sharedContainer, sharedErr = surrealdb.Run(
			ctx, img,
			surrealdb.WithUsername(surrealDbUser),
			surrealdb.WithPassword(surrealDbPass),
		)
		if sharedErr == nil {
			sharedURL, sharedErr = sharedContainer.URL(ctx)
		}
	})
	require.NoError(t, sharedErr)

	return Config{
		ConnectionString: sharedURL,
		Namespace:        "testns",
		Database:         "testdb",
		Username:         surrealDbUser,
		Password:         surrealDbPass,
		DefaultTable:     t.Name(),
	}
}

func newTestStore(t testing.TB) *Storage {
	t.Helper()
	return New(newTestConfig(t))
}

func Test_Surrealdb_NewWithContext(t *testing.T) {
	testStore := NewWithContext(context.Background(), newTestConfig(t))
	require.NotNil(t, testStore)
	defer testStore.Close()

	err := testStore.Set("test", []byte("test12345"), 0)
	require.NoError(t, err)

	get, err := testStore.Get("test")
	require.NoError(t, err)
	require.Equal(t, []byte("test12345"), get)
}

func Test_Surrealdb_Create(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set("test", []byte("test12345"), 0)
	require.NoError(t, err)
}

func Test_Surrealdb_CreateAndGet(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set("test", []byte("test12345"), 0)
	require.NoError(t, err)

	get, err := testStore.Get("test")
	require.NoError(t, err)
	require.NotEmpty(t, get)
}

func Test_Surrealdb_ListTable(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	bytes, err := testStore.List()
	require.NoError(t, err)
	require.NotEmpty(t, bytes)
}

func Test_Surrealdb_Get_WithNoErr(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set("test", []byte("test1234"), 0)
	require.NoError(t, err)

	get, err := testStore.Get("test")
	require.NoError(t, err)
	require.NotEmpty(t, get)
}

func Test_Surrealdb_Delete(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set("test", []byte("delete1234"), 0)
	require.NoError(t, err)

	err = testStore.Delete("test")
	require.NoError(t, err)

	val, err := testStore.Get("test")
	require.NoError(t, err)
	require.Nil(t, val)
}

func Test_Surrealdb_Flush(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set("test_key", []byte("test_value"), 0)
	require.NoError(t, err)

	val, err := testStore.Get("test_key")
	require.NoError(t, err)
	require.NotNil(t, val)

	err = testStore.Reset()
	require.NoError(t, err)

	val, err = testStore.Get("test_key")
	require.NoError(t, err)
	require.Nil(t, val)
}

func Test_Surrealdb_Reset_DoesNotFetchDeletedValues(t *testing.T) {
	cfg := newTestConfig(t)
	// The collector's own sweeps must stay out of the measurement.
	cfg.GCInterval = time.Hour
	testStore := New(cfg)
	defer testStore.Close()

	value := bytes.Repeat([]byte("v"), 1<<20)
	keys := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	for _, key := range keys {
		require.NoError(t, testStore.Set(key, value, 0))
	}

	// Whatever the server answers with is allocated by the client, so a Reset that is sent
	// the records it removed allocates more than the table holds; one value is ample otherwise.
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	require.NoError(t, testStore.Reset())
	runtime.ReadMemStats(&after)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(len(value)))

	for _, key := range keys {
		val, err := testStore.Get(key)
		require.NoError(t, err)
		require.Nil(t, val)
	}
}

func Test_Surrealdb_Reset_EmptyTable(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	// Nothing was ever written, so the table does not exist yet.
	require.NoError(t, testStore.Reset())
}

func Test_Surrealdb_InvalidUTF8Key(t *testing.T) {
	// No client: such a key is answered before anything is sent.
	store := &Storage{}

	for _, key := range []string{"john-\xff", "john-\xc3", "\xed\xa0\x80"} {
		val, err := store.Get(key)
		require.NoError(t, err)
		require.Nil(t, val)

		require.ErrorIs(t, store.Set(key, []byte("doe"), 0), ErrInvalidKey)
		require.NoError(t, store.Delete(key))
	}
}

func Test_Surrealdb_InvalidUTF8Key_IsAMiss(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	require.NoError(t, testStore.Set("john-\u00e9", []byte("doe"), 0))

	// The server cannot parse a record ID that is not UTF-8 and answers without the request's ID, so a query
	// would wait out its context.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	val, err := testStore.GetWithContext(ctx, "john-\xff")
	require.NoError(t, err)
	require.Nil(t, val)
	require.ErrorIs(t, testStore.SetWithContext(ctx, "john-\xff", []byte("doe"), 0), ErrInvalidKey)
	require.NoError(t, testStore.DeleteWithContext(ctx, "john-\xff"))

	// A valid key that differs only in that byte is untouched.
	val, err = testStore.Get("john-\u00e9")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), val)
}

func Test_Surrealdb_GetExpired(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set("temp", []byte("value"), 1*time.Second)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		val, _ := testStore.Get("temp")
		return val == nil
	}, 3*time.Second, 100*time.Millisecond)
	require.NoError(t, err)
}

func Test_Surrealdb_GetMissing(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	val, err := testStore.Get("non-existent-key")
	require.NoError(t, err)
	require.Nil(t, val)
}

func Test_Surrealdb_ListSkipsExpired(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	_ = testStore.Set("valid", []byte("123"), 0)

	_ = testStore.Set("expired", []byte("456"), 1*time.Second)
	// The deadline is stored in whole seconds and rounded up, so wait past it.
	time.Sleep(3 * time.Second)

	data, err := testStore.List()
	require.NoError(t, err)

	var result map[string][]byte
	err = json.Unmarshal(data, &result)
	require.NoError(t, err)

	require.Contains(t, result, "valid")
	require.NotContains(t, result, "expired")
}

func Benchmark_SurrealDB_Set(b *testing.B) {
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

func Benchmark_SurrealDB_Get(b *testing.B) {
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

func Benchmark_SurrealDB_SetAndDelete(b *testing.B) {
	testStore := newTestStore(b)
	defer testStore.Close()

	b.ReportAllocs()
	b.ResetTimer()
	var err error
	for i := 0; i < b.N; i++ {
		testStore.Set("john", []byte("doe"), 0)
		err = testStore.Delete("john")
	}

	require.NoError(b, err)
}

func Test_Surrealdb_Close_Twice(t *testing.T) {
	testStore := newTestStore(t)

	require.NoError(t, testStore.Close())
	require.NotPanics(t, func() {
		require.NoError(t, testStore.Close())
	})
}

func Test_Surrealdb_NewFromConnection(t *testing.T) {
	owner := newTestStore(t)
	defer owner.Close()

	store := NewFromConnection(owner.Conn(), Config{DefaultTable: "fiber_storage_existing"})
	require.Same(t, owner.Conn(), store.Conn())

	require.NoError(t, store.Set("john", []byte("doe"), 0))

	result, err := store.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), result)

	// The connection is the caller's, so closing this storage must leave it usable.
	require.NoError(t, store.Close())
	require.NoError(t, owner.Set("jane", []byte("doe"), 0))
	require.ErrorIs(t, store.Set("jane", []byte("doe"), 0), ErrClosed)
}

func Test_Surrealdb_NewFromConnection_Nil(t *testing.T) {
	require.Panics(t, func() {
		NewFromConnection(nil)
	})
}

// closedListenerAddr returns an address nothing is listening on.
func closedListenerAddr(t testing.TB) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	return addr
}

func Test_Surrealdb_ConfigDefault(t *testing.T) {
	require.Equal(t, ConfigDefault, configDefault())

	// Every unset field takes its default, and a non-positive interval counts as unset.
	require.Equal(t, ConfigDefault, configDefault(Config{}))
	require.Equal(t, ConfigDefault, configDefault(Config{GCInterval: -time.Second}))

	custom := configDefault(Config{DefaultTable: "custom", GCInterval: time.Minute})
	require.Equal(t, "custom", custom.DefaultTable)
	require.Equal(t, time.Minute, custom.GCInterval)
}

// syncBuffer is a goroutine-safe buffer for capturing log output.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLog redirects the standard logger into the returned buffer until the test ends.
// The logger is global, so the tests using it must not run in parallel.
func captureLog(t testing.TB) *syncBuffer {
	t.Helper()

	out := &syncBuffer{}
	prev := log.Writer()
	log.SetOutput(out)
	t.Cleanup(func() { log.SetOutput(prev) })
	return out
}

func Test_Surrealdb_ConfigDefault_WarnsOnUnknownScheme(t *testing.T) {
	logged := captureLog(t)

	for _, scheme := range []string{"ws://", "wss://", "http://", "https://"} {
		cfg := configDefault(Config{ConnectionString: scheme + "example.invalid"})
		require.Equal(t, scheme+"example.invalid", cfg.ConnectionString)
	}
	require.Empty(t, logged.String())

	cfg := configDefault(Config{ConnectionString: "mem://"})
	require.Equal(t, "mem://", cfg.ConnectionString)
	require.Contains(t, logged.String(), "doesn't start with ws://, wss://, http:// or https://")
}

func Test_Surrealdb_IsTableNotFoundError(t *testing.T) {
	require.False(t, isTableNotFoundError(nil, "fiber_storage"))
	require.False(t, isTableNotFoundError(errors.New("connection refused"), "fiber_storage"))
	require.False(t, isTableNotFoundError(errors.New("the table does not"), "fiber_storage"))
	require.False(t, isTableNotFoundError(errors.New("something does not exist"), "fiber_storage"))
	require.False(t, isTableNotFoundError(errors.New("The table 'other' does not exist"), "fiber_storage"))

	require.True(t, isTableNotFoundError(errors.New("The table 'fiber_storage' does not exist"), "fiber_storage"))
	require.True(t, isTableNotFoundError(errors.New("The table 'FIBER_Storage' does not exist"), "fiber_storage"))
	// An empty table name matches any missing table.
	require.True(t, isTableNotFoundError(errors.New("The table 'other' does not exist"), ""))
}

func Test_Surrealdb_RetryConflict(t *testing.T) {
	conflict := &surrealdbclient.ServerError{
		Kind:    surrealdbclient.KindQuery,
		Message: "transaction conflict",
		Details: map[string]any{"kind": "TransactionConflict"},
	}
	require.True(t, isConflictError(conflict))
	require.True(t, isConflictError(errors.New("read or write conflict. This transaction can be retried")))
	require.False(t, isConflictError(nil))
	require.False(t, isConflictError(ErrClosed))

	store := &Storage{}

	// A conflict is retried until the write goes through.
	calls := 0
	require.NoError(t, store.retryConflict(context.Background(), func() error {
		if calls++; calls < 3 {
			return conflict
		}
		return nil
	}))
	require.Equal(t, 3, calls)

	// Any other error is returned at once.
	calls = 0
	require.ErrorIs(t, store.retryConflict(context.Background(), func() error { calls++; return ErrClosed }), ErrClosed)
	require.Equal(t, 1, calls)

	// A write that never gets through gives up with the server's error.
	calls = 0
	err := store.retryConflict(context.Background(), func() error { calls++; return conflict })
	require.True(t, surrealdbclient.IsTransactionConflict(err))
	require.Equal(t, conflictAttempts, calls)

	// So does one whose context ends.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls = 0
	err = store.retryConflict(ctx, func() error { calls++; return conflict })
	require.True(t, surrealdbclient.IsTransactionConflict(err))
	require.Equal(t, 1, calls)

	// A write is not sent again once the storage is closed: a borrowed connection would still carry it.
	calls = 0
	err = store.retryConflict(context.Background(), func() error {
		calls++
		store.closed.Store(true)
		return conflict
	})
	require.ErrorIs(t, err, ErrClosed)
	require.Equal(t, 1, calls)
}

// Runs without the container: an HTTP endpoint answers the driver's writes the way SurrealDB refuses a
// commit that lost to a concurrent transaction.
func Test_Surrealdb_WritesRetryTransactionConflict(t *testing.T) {
	refusals := map[string]map[string]any{
		// SurrealDB 2 names the conflict in the message alone.
		"message": {
			"code":    -32000,
			"message": "There was a problem with the database: Failed to commit transaction due to a read or write conflict. This transaction can be retried",
		},
		// SurrealDB 3 adds the kind that surrealdb.IsTransactionConflict reads.
		"kind": {
			"code":    -32000,
			"message": "transaction conflict",
			"kind":    "Query",
			"details": map[string]any{"kind": "TransactionConflict"},
		},
	}

	for name, refusal := range refusals {
		t.Run(name, func(t *testing.T) {
			// The next `refused` writes are refused, the ones after them go through.
			var refused, requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Anything else is the client's health check.
				if r.URL.Path != "/rpc" {
					return
				}
				var req struct {
					Method string `json:"method"`
				}
				msg, err := io.ReadAll(r.Body)
				if err != nil || surrealcbor.Unmarshal(msg, &req) != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				requests.Add(1)

				// A query is answered with the result of each statement, and a statement that lost to a concurrent
				// transaction fails there, with the message alone, as SurrealDB 3 does.
				reply := map[string]any{"result": nil}
				if req.Method == "query" {
					reply = map[string]any{"result": []any{map[string]any{"status": "OK", "time": "1ms", "result": []any{}}}}
				}
				if refused.Add(-1) >= 0 {
					reply = map[string]any{"error": refusal}
					if req.Method == "query" {
						reply = map[string]any{"result": []any{map[string]any{
							"status": "ERR",
							"time":   "1ms",
							"result": "There was a problem with the key-value store: Transaction conflict: Write conflict, " +
								"retry the transaction. This transaction can be retried",
						}}}
					}
				}
				body, err := surrealcbor.Marshal(reply)
				if err != nil {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "application/cbor")
				_, _ = w.Write(body)
			}))
			defer server.Close()

			db, err := surrealdbclient.FromEndpointURLString(context.Background(), server.URL)
			require.NoError(t, err)
			store := NewFromConnection(db, Config{GCInterval: time.Hour})
			defer store.Close()

			// Reset splits a refused page instead, see Test_Surrealdb_Reset_WhileRecordsAreWritten.
			writes := map[string]func() error{
				"Set":    func() error { return store.Set("key", []byte("value"), time.Minute) },
				"Delete": func() error { return store.Delete("key") },
			}
			for op, write := range writes {
				refused.Store(2)
				requests.Store(0)
				require.NoError(t, write(), op)
				require.EqualValues(t, 3, requests.Load(), op)
			}

			// A write that keeps losing is given up with the server's error.
			refused.Store(math.MaxInt32)
			requests.Store(0)
			err = store.Set("key", []byte("value"), time.Minute)
			require.True(t, isConflictError(err))
			require.EqualValues(t, conflictAttempts, requests.Load())
		})
	}
}

func Test_Surrealdb_ConcurrentWritesOfOneKey(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	require.NoError(t, testStore.Set("key", []byte("value"), 0))

	const writers, writes = 8, 50
	errs := make(chan error, writers*writes)
	var wg sync.WaitGroup
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range writes {
				if (i+j)%5 == 0 {
					errs <- testStore.Delete("key")
				} else {
					errs <- testStore.Set("key", []byte("value"), 0)
				}
			}
		}()
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}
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

func Test_Surrealdb_NewWithContext_ConnectFails(t *testing.T) {
	addr := closedListenerAddr(t)

	err := panicError(t, func() {
		NewWithContext(context.Background(), Config{ConnectionString: "ws://" + addr})
	})
	var dialErr *net.OpError
	require.ErrorAs(t, err, &dialErr)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = panicError(t, func() {
		NewWithContext(ctx, Config{ConnectionString: "ws://" + addr})
	})
	require.ErrorIs(t, err, context.Canceled)
}

func Test_Surrealdb_NewWithContext_CancelledContext(t *testing.T) {
	cfg := newTestConfig(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := panicError(t, func() {
		NewWithContext(ctx, cfg)
	})
	require.ErrorIs(t, err, context.Canceled)
}

func Test_Surrealdb_NewWithContext_BadCredentials(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.Password = "definitely-not-the-password"

	// The server refuses the sign-in, so the error is an RPC error rather than a connection failure.
	err := panicError(t, func() {
		New(cfg)
	})
	var rpcErr *connection.RPCError
	require.ErrorAs(t, err, &rpcErr)
}

func Test_Surrealdb_NewWithContext_CreatesNamespaceAndDatabase(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.Namespace = "fiber_new_ns"
	cfg.Database = "fiber_new_db"

	for range 2 {
		testStore := New(cfg)
		require.NoError(t, testStore.Set("john", []byte("doe"), 0))

		result, err := testStore.Get("john")
		require.NoError(t, err)
		require.Equal(t, []byte("doe"), result)
		require.NoError(t, testStore.Close())
	}
}

func Test_Surrealdb_NewWithContext_ViewerUsesExistingNamespace(t *testing.T) {
	cfg := newTestConfig(t)
	owner := New(cfg)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	require.NoError(t, owner.Set("john", []byte("doe"), 0))

	_, err := surrealdbclient.Query[any](context.Background(), owner.Conn(),
		"DEFINE USER IF NOT EXISTS fiber_viewer ON ROOT PASSWORD 'fiber_viewer' ROLES VIEWER;", nil)
	require.NoError(t, err)

	cfg.Username = "fiber_viewer"
	cfg.Password = "fiber_viewer"
	viewer := New(cfg)
	t.Cleanup(func() { require.NoError(t, viewer.Close()) })

	result, err := viewer.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), result)
}

func Test_Surrealdb_EmptyKeyAndValue(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	// Empty keys and values are ignored without error.
	require.NoError(t, testStore.Set("", []byte("value"), 0))
	require.NoError(t, testStore.Set("key", nil, 0))
	require.NoError(t, testStore.Set("key", []byte{}, 0))
	require.NoError(t, testStore.Delete(""))

	val, err := testStore.Get("")
	require.NoError(t, err)
	require.Nil(t, val)

	val, err = testStore.Get("key")
	require.NoError(t, err)
	require.Nil(t, val)

	data, err := testStore.List()
	require.NoError(t, err)

	var result map[string][]byte
	require.NoError(t, json.Unmarshal(data, &result))
	require.Empty(t, result)
}

func Test_Surrealdb_ListReturnsValues(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	require.NoError(t, testStore.Set("a", []byte("1"), 0))
	require.NoError(t, testStore.Set("b", []byte("2"), time.Hour))

	data, err := testStore.List()
	require.NoError(t, err)

	var result map[string][]byte
	require.NoError(t, json.Unmarshal(data, &result))
	require.Equal(t, map[string][]byte{"a": []byte("1"), "b": []byte("2")}, result)

	require.NoError(t, testStore.Reset())

	data, err = testStore.List()
	require.NoError(t, err)
	require.JSONEq(t, `{}`, string(data))
}

func Test_Surrealdb_SetOverwritesAndRoundsSubSecondExpiry(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	require.NoError(t, testStore.Set("key", []byte("first"), 0))
	require.NoError(t, testStore.Set("key", []byte("second"), 0))

	val, err := testStore.Get("key")
	require.NoError(t, err)
	require.Equal(t, []byte("second"), val)

	// A sub-second expiration is rounded up rather than stored as already past.
	before := time.Now().Unix()
	require.NoError(t, testStore.Set("short", []byte("value"), 500*time.Millisecond))

	rec, err := surrealdbclient.Select[model](context.Background(), testStore.Conn(), models.NewRecordID(testStore.table, "short"))
	require.NoError(t, err)
	require.NotNil(t, rec)
	require.Greater(t, rec.Exp, before)
	require.LessOrEqual(t, rec.Exp, time.Now().Unix()+2)
}

func Test_Surrealdb_OperationsAfterClose(t *testing.T) {
	testStore := newTestStore(t)
	require.NoError(t, testStore.Close())

	ctx := context.Background()

	_, err := testStore.Get("key")
	require.ErrorIs(t, err, ErrClosed)
	_, err = testStore.GetWithContext(ctx, "key")
	require.ErrorIs(t, err, ErrClosed)
	require.ErrorIs(t, testStore.Set("key", []byte("v"), 0), ErrClosed)
	require.ErrorIs(t, testStore.SetWithContext(ctx, "key", []byte("v"), 0), ErrClosed)
	require.ErrorIs(t, testStore.Delete("key"), ErrClosed)
	require.ErrorIs(t, testStore.DeleteWithContext(ctx, "key"), ErrClosed)
	require.ErrorIs(t, testStore.Reset(), ErrClosed)
	require.ErrorIs(t, testStore.ResetWithContext(ctx), ErrClosed)
	_, err = testStore.List()
	require.ErrorIs(t, err, ErrClosed)
}

func Test_Surrealdb_CancelledContext(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	require.NoError(t, testStore.Set("key", []byte("value"), 0))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	val, err := testStore.GetWithContext(ctx, "key")
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, val)

	require.ErrorIs(t, testStore.SetWithContext(ctx, "key", []byte("other"), 0), context.Canceled)
	require.ErrorIs(t, testStore.DeleteWithContext(ctx, "key"), context.Canceled)
	require.ErrorIs(t, testStore.ResetWithContext(ctx), context.Canceled)

	// None of the cancelled operations took effect.
	val, err = testStore.Get("key")
	require.NoError(t, err)
	require.Equal(t, []byte("value"), val)
}

func Test_Surrealdb_BrokenConnection(t *testing.T) {
	// A client that is closed behind the storage's back.
	broken := newTestStore(t)
	require.NoError(t, broken.Conn().Close(context.Background()))

	store := NewFromConnection(broken.Conn(), Config{DefaultTable: "broken"})
	defer store.Close()

	_, err := store.Get("key")
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrClosed)
	require.Error(t, store.Set("key", []byte("v"), 0))
	require.Error(t, store.Delete("key"))
	require.Error(t, store.Reset())
	_, err = store.List()
	require.Error(t, err)

	// The owner's operations fail on the dead client with the client's error, not ErrClosed.
	_, err = broken.Get("key")
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrClosed)
	require.False(t, broken.isClosed())

	// Closing the owner still completes and latches it closed.
	require.NoError(t, broken.Close())
	require.True(t, broken.isClosed())
	_, err = broken.Get("key")
	require.ErrorIs(t, err, ErrClosed)
}

func Test_Surrealdb_GarbageCollector_DeletesExpiredRecords(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.GCInterval = 100 * time.Millisecond
	testStore := New(cfg)
	defer testStore.Close()

	require.NoError(t, testStore.Set("temp", []byte("value"), time.Second))
	require.NoError(t, testStore.Set("keep", []byte("value"), 0))

	// Readable until it expires.
	val, err := testStore.Get("temp")
	require.NoError(t, err)
	require.Equal(t, []byte("value"), val)

	// Read the raw record: Get hides expired values, so only the collector's delete empties it.
	require.Eventually(t, func() bool {
		rec, err := surrealdbclient.Select[model](context.Background(), testStore.Conn(), models.NewRecordID(testStore.table, "temp"))
		return err == nil && rec == nil
	}, 10*time.Second, 100*time.Millisecond)

	val, err = testStore.Get("keep")
	require.NoError(t, err)
	require.Equal(t, []byte("value"), val)
}

func Test_Surrealdb_CleanupExpired(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	ctx := context.Background()
	now := time.Now().Unix()

	for key, exp := range map[string]int64{"past": now - 10, "future": now + 3600, "forever": 0} {
		_, err := surrealdbclient.Upsert[model](ctx, testStore.Conn(), models.NewRecordID(testStore.table, key), &model{Key: key, Body: []byte(key), Exp: exp})
		require.NoError(t, err)
	}

	testStore.cleanupExpired(ctx)

	rec, err := surrealdbclient.Select[model](ctx, testStore.Conn(), models.NewRecordID(testStore.table, "past"))
	require.NoError(t, err)
	require.Nil(t, rec)

	for _, key := range []string{"future", "forever"} {
		rec, err = surrealdbclient.Select[model](ctx, testStore.Conn(), models.NewRecordID(testStore.table, key))
		require.NoError(t, err)
		require.NotNil(t, rec, key)
	}
}

func Test_Surrealdb_CleanupExpired_WhileExpiredRecordsAreWritten(t *testing.T) {
	cfg := newTestConfig(t)
	// The collector's own sweeps must stay out of the test.
	cfg.GCInterval = time.Hour
	testStore := New(cfg)
	defer testStore.Close()

	ctx := context.Background()
	writeExpired := func(key string) error {
		_, err := surrealdbclient.Upsert[model](ctx, testStore.Conn(), models.NewRecordID(testStore.table, key), &model{Key: key, Body: []byte(key), Exp: 1})
		return err
	}
	for i := range 2000 {
		require.NoError(t, writeExpired(fmt.Sprintf("idle%04d", i)))
	}
	for i := range 300 {
		require.NoError(t, writeExpired(fmt.Sprintf("hot%04d", i)))
	}

	// SurrealDB refuses a statement as a whole when a record it deletes is written meanwhile, and these writers keep
	// writing records the sweep deletes.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				_ = writeExpired(fmt.Sprintf("hot%04d", (w*75+i)%300)) //nolint:errcheck // only the contention matters
			}
		})
	}
	testStore.cleanupExpired(ctx)
	close(stop)
	wg.Wait()

	// Nothing wrote these, so the writes to the others must not keep them.
	records, err := surrealdbclient.Select[[]model, models.Table](ctx, testStore.Conn(), models.Table(testStore.table))
	require.NoError(t, err)
	idle := 0
	for _, record := range *records {
		if strings.HasPrefix(record.Key, "idle") {
			idle++
		}
	}
	require.Zero(t, idle, "expired records left behind")
}

// Without a deadline of the caller's, the whole Reset gets the call timeout, as the one statement it replaced did:
// a reset whose pages take longer stops with the deadline, and leaves what it did not reach.
func Test_Surrealdb_Reset_Has_One_Deadline(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.GCInterval = time.Hour
	testStore := New(cfg)
	defer testStore.Close()

	_, err := surrealdbclient.Query[any](context.Background(), testStore.Conn(),
		"FOR $i IN 0..50000 { CREATE type::table($table) CONTENT { key: <string> $i, body: <bytes> 'x', exp: 0 } RETURN NONE; };",
		map[string]any{"table": testStore.table})
	require.NoError(t, err)

	// Each statement fits in this with room to spare, the fifty pages do not: they take about ten times as long.
	restore := callTimeout
	callTimeout = 150 * time.Millisecond
	err = testStore.Reset()
	callTimeout = restore
	require.ErrorIs(t, err, context.DeadlineExceeded)

	left, err := surrealdbclient.Query[[]map[string]any](context.Background(), testStore.Conn(),
		"SELECT count() AS n FROM type::table($table) GROUP ALL", map[string]any{"table": testStore.table})
	require.NoError(t, err)
	require.NotEmpty(t, (*left)[0].Result)

	require.NoError(t, testStore.Reset())
}

// After a reconnect the client reports a failed restore once; the sign-in is repeated until it succeeds, and stops
// when a later status event or Close supersedes it.
func Test_Surrealdb_SignInAgain_Retries(t *testing.T) {
	restore := signInRetryDelay
	signInRetryDelay = time.Millisecond
	t.Cleanup(func() { signInRetryDelay = restore })

	s := &Storage{stopGC: make(chan struct{})}
	transient := errors.New("transient")

	calls := 0
	s.signInAgain(s.statusGen.Add(1), func(context.Context) error {
		calls++
		if calls < 3 {
			return transient
		}
		return nil
	})
	require.Equal(t, 3, calls)

	calls = 0
	s.signInAgain(s.statusGen.Add(1), func(context.Context) error {
		calls++
		s.statusGen.Add(1) // the connection was lost again
		return transient
	})
	require.Equal(t, 1, calls)

	calls = 0
	close(s.stopGC) // Close
	s.signInAgain(s.statusGen.Add(1), func(context.Context) error {
		calls++
		return transient
	})
	require.Equal(t, 1, calls)
}

// A write whose context ends while it waits for its retry returns the refusal, without sending the write again.
func Test_Surrealdb_RetryConflict_Ends_With_Context(t *testing.T) {
	s := &Storage{}
	refused := errors.New("Failed to commit transaction due to a read or write conflict. This transaction can be retried")
	for range 100 {
		ctx, cancel := context.WithCancel(context.Background())
		calls := 0
		err := s.retryConflict(ctx, func() error {
			calls++
			cancel()
			return refused
		})
		require.ErrorIs(t, err, refused)
		require.Equal(t, 1, calls)
	}
}

func Test_Surrealdb_Reset_WhileRecordsAreWritten(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.GCInterval = time.Hour
	testStore := New(cfg)
	defer testStore.Close()

	ctx := context.Background()
	write := func(key string) error {
		_, err := surrealdbclient.Upsert[model](ctx, testStore.Conn(), models.NewRecordID(testStore.table, key), &model{Key: key, Body: []byte(key)})
		return err
	}
	for i := range 2000 {
		require.NoError(t, write(fmt.Sprintf("idle%04d", i)))
	}
	for i := range 300 {
		require.NoError(t, write(fmt.Sprintf("hot%04d", i)))
	}

	// SurrealDB refuses a statement as a whole when a record it deletes is written meanwhile, and these writers keep
	// writing records Reset deletes.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				_ = write(fmt.Sprintf("hot%04d", (w*75+i)%300)) //nolint:errcheck // only the contention matters
			}
		})
	}
	err := testStore.Reset()
	close(stop)
	wg.Wait()
	require.NoError(t, err)

	// Nothing wrote these, so Reset must not leave them; the records written meanwhile may stay.
	records, err := surrealdbclient.Select[[]model, models.Table](ctx, testStore.Conn(), models.Table(testStore.table))
	require.NoError(t, err)
	idle := 0
	for _, record := range *records {
		if strings.HasPrefix(record.Key, "idle") {
			idle++
		}
	}
	require.Zero(t, idle, "records left behind")
}

func Test_Surrealdb_CleanupExpired_MissingTable(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	logged := captureLog(t)

	// Nothing was ever written, so the table does not exist yet and there is nothing to sweep.
	testStore.cleanupExpired(context.Background())
	require.Empty(t, logged.String())
}

func Test_Surrealdb_CleanupExpired_Errors(t *testing.T) {
	cfg := newTestConfig(t)
	// The collector's own sweeps must stay out of the log under test.
	cfg.GCInterval = time.Hour
	testStore := New(cfg)
	defer testStore.Close()

	logged := captureLog(t)

	// A cancelled sweep is an ordinary shutdown and is not logged.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	testStore.cleanupExpired(ctx)
	require.Empty(t, logged.String())

	// Any other failure is logged: close the client behind the storage's back.
	require.NoError(t, testStore.Conn().Close(context.Background()))
	testStore.cleanupExpired(context.Background())
	require.Contains(t, logged.String(), "surrealdb: expiry cleanup failed")
}

// outageServer is a stand-in for SurrealDB that a test can stop and start again on the same address: no container can
// be made to refuse connections and then accept them where it did. It signs anyone in and holds no records. With
// expireTokens, a restart forgets the tokens it issued, as tokens that expired meanwhile are refused, and a
// connection that has not authenticated is refused everything but use.
type outageServer struct {
	t            testing.TB
	addr         string
	expireTokens bool
	mu           sync.Mutex
	server       *http.Server
	conns        []*websocket.Conn
	generation   int
}

func newOutageServer(t testing.TB, expireTokens bool) *outageServer {
	t.Helper()

	o := &outageServer{t: t, addr: "127.0.0.1:0", expireTokens: expireTokens}
	o.start()
	t.Cleanup(o.stop)
	return o
}

func (o *outageServer) start() {
	o.t.Helper()

	listener, err := net.Listen("tcp", o.addr)
	require.NoError(o.t, err)

	o.mu.Lock()
	defer o.mu.Unlock()
	o.addr = listener.Addr().String()
	o.generation++
	o.server = &http.Server{Handler: http.HandlerFunc(o.serve), ReadHeaderTimeout: time.Minute}
	go func(server *http.Server) { _ = server.Serve(listener) }(o.server)
}

// stop refuses new connections and drops the open ones, as a server that went away does.
func (o *outageServer) stop() {
	o.mu.Lock()
	defer o.mu.Unlock()
	_ = o.server.Close()
	for _, conn := range o.conns {
		_ = conn.Close()
	}
	o.conns = nil
}

func (o *outageServer) serve(w http.ResponseWriter, r *http.Request) {
	upgrader := websocket.Upgrader{Subprotocols: []string{"cbor"}}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()

	o.mu.Lock()
	o.conns = append(o.conns, conn)
	token := fmt.Sprintf("token-%d", o.generation)
	o.mu.Unlock()

	authenticated := false
	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var req struct {
			ID     any    `cbor:"id"`
			Method string `cbor:"method"`
			Params []any  `cbor:"params"`
		}
		if err := surrealcbor.Unmarshal(msg, &req); err != nil {
			return
		}
		// A token for signin; null, which is also "no such record", for everything else.
		reply := map[string]any{"id": req.ID, "result": nil}
		switch {
		case req.Method == "signin":
			reply["result"] = token
			authenticated = true
		case req.Method == "authenticate":
			if o.expireTokens && (len(req.Params) == 0 || req.Params[0] != token) {
				reply = map[string]any{"id": req.ID, "error": map[string]any{"code": -32000, "message": "The token has expired"}}
			} else {
				authenticated = true
			}
		case o.expireTokens && !authenticated && req.Method != "use":
			reply = map[string]any{"id": req.ID, "error": map[string]any{"code": -32000, "message": "IAM error: Not enough permissions"}}
		}
		resp, err := surrealcbor.Marshal(reply)
		if err != nil {
			return
		}
		if err := conn.WriteMessage(websocket.BinaryMessage, resp); err != nil {
			return
		}
	}
}

func Test_Surrealdb_Reconnects_After_Long_Outage(t *testing.T) {
	server := newOutageServer(t, false)

	testStore := New(Config{ConnectionString: "ws://" + server.addr, GCInterval: time.Hour})
	defer testStore.Close()

	val, err := testStore.Get("key")
	require.NoError(t, err)
	require.Nil(t, val)

	events := make(chan surrealdbclient.StatusEvent, 64)
	stopEvents := testStore.Conn().OnStatus(func(ev surrealdbclient.StatusEvent) { events <- ev })
	defer stopEvents()

	server.stop()

	// Stay down past the attempts after which the client, left to its defaults, closes itself for good.
	for attempt := 0; attempt <= surrealdbclient.DefaultReconnectAttempts; {
		select {
		case ev := <-events:
			require.NotEqual(t, surrealdbclient.StatusClosed, ev.Status, "the client gave up: %v", ev.Err)
			attempt = ev.Attempt
		case <-time.After(2 * time.Minute):
			require.FailNow(t, "the client stopped reconnecting")
		}
	}

	// A call made during the outage waits for the connection, but not beyond its deadline.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err = testStore.GetWithContext(ctx, "key")
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// Once the server is back, so is the storage, with no deadline of the caller's to cut the wait short.
	server.start()
	require.NoError(t, testStore.Set("key", []byte("value"), 0))
}

func Test_Surrealdb_Signs_In_Again_After_Reconnect(t *testing.T) {
	server := newOutageServer(t, true)

	testStore := New(Config{ConnectionString: "ws://" + server.addr, GCInterval: time.Hour})
	defer testStore.Close()
	require.NoError(t, testStore.Set("key", []byte("value"), 0))

	// The client restores the session with the token of the first sign-in, which the server no longer takes, as
	// once it has expired.
	server.stop()
	server.start()

	require.Eventually(t, func() bool {
		return testStore.Set("key", []byte("value"), 0) == nil
	}, 20*time.Second, 100*time.Millisecond, "the storage did not sign in again after reconnecting")
}

func Test_Surrealdb_WithCallTimeout(t *testing.T) {
	// A context without a deadline gets one, so that a call made during an outage cannot wait forever.
	ctx, cancel := withCallTimeout(context.Background())
	defer cancel()
	deadline, ok := ctx.Deadline()
	require.True(t, ok)
	require.WithinDuration(t, time.Now().Add(callTimeout), deadline, time.Second)

	// The caller's own deadline is kept, shorter or longer.
	parent, cancelParent := context.WithTimeout(context.Background(), time.Hour)
	defer cancelParent()
	ctx, cancel = withCallTimeout(parent)
	defer cancel()
	deadline, ok = ctx.Deadline()
	require.True(t, ok)
	require.WithinDuration(t, time.Now().Add(time.Hour), deadline, time.Second)
}

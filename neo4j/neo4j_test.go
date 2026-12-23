package neo4j

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	neo4jdriver "github.com/neo4j/neo4j-go-driver/v5/neo4j"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/neo4j"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	neo4jHttpPort = "7474/tcp"
	neo4jBoltPort = "7687/tcp"
	neo4jReadyLog = "Bolt enabled on"
)

var (
	testStore  *Storage
	testConfig Config
)

// TestMain sets up and tears down the test container
func TestMain(m *testing.M) {
	ctx := context.Background()

	// Start a Neo4j test container
	neo4jContainer, err := neo4j.Run(ctx,
		"neo4j:5.26",
		neo4j.WithAdminPassword("pass#w*#d"),
		testcontainers.WithWaitStrategy(
			wait.ForAll(
				wait.ForListeningPort(neo4jHttpPort),
				wait.ForListeningPort(neo4jBoltPort),
				wait.ForLog(neo4jReadyLog),
			),
		),
	)
	if err != nil {
		log.Fatalf("Failed to start Neo4j container: %v", err)
	}

	// Get the Bolt URI
	uri, err := neo4jContainer.BoltUrl(ctx)
	if err != nil {
		log.Fatalf("Failed to get connection string: %v", err)
	}
	defer func() {
		if err := neo4jContainer.Terminate(ctx); err != nil {
			log.Printf("Failed to terminate Neo4j container: %v", err)
		}
	}()

	// Initialize Neo4j store with test container credentials
	testConfig = Config{
		Reset:    true,
		URI:      uri,
		Username: "neo4j",
		Password: "pass#w*#d",
	}
	store := New(testConfig)

	testStore = store

	defer testStore.Close()

	code := m.Run()

	os.Exit(code)
}

func Test_Neo4jStore_Set(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)
}

func Test_Neo4jStore_NewWithContext(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	// Avoid the destructive reset on this shared container so the suite does
	// not become order-dependent.
	cfg := testConfig
	cfg.Reset = false
	store := NewWithContext(context.Background(), cfg)
	require.NotNil(t, store)
	defer store.Close()

	err := store.Set(key, val, 0)
	require.NoError(t, err)

	result, err := store.Get(key)
	require.NoError(t, err)
	require.Equal(t, val, result)
}

func Test_Neo4jStore_SetWithContext(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	ctx, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()

	err := testStore.SetWithContext(ctx, key, val, 10*time.Millisecond)
	require.ErrorContains(t, err, context.DeadlineExceeded.Error())
}

func Test_Neo4jStore_Upsert(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	err = testStore.Set(key, val, 0)
	require.NoError(t, err)
}

func Test_Neo4jStore_Get(t *testing.T) {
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

func Test_Neo4jStore_Set_Expiration(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
		exp = 100 * time.Millisecond
	)

	err := testStore.Set(key, val, exp)
	require.NoError(t, err)

	// The deadline is stored in whole seconds and rounded up, so the entry may outlive it by one.
	deadline := time.Now().Add(4 * time.Second)
	for {
		result, err := testStore.Get(key)
		require.NoError(t, err)
		// Checked before the break too: a key disappearing only after the deadline would otherwise pass.
		require.False(t, time.Now().After(deadline), "Key should have expired")
		if len(result) == 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func Test_Neo4jStore_Get_Expired(t *testing.T) {
	key := "john"

	result, err := testStore.Get(key)
	require.NoError(t, err)
	require.Zero(t, len(result))
}

func Test_Neo4jStore_Get_NotExist(t *testing.T) {
	result, err := testStore.Get("notexist")
	require.NoError(t, err)
	require.Zero(t, len(result))
}

func Test_Neo4jStore_Delete(t *testing.T) {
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

func Test_Neo4jStore_Reset(t *testing.T) {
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

func Test_Neo4jStore_Non_UTF8(t *testing.T) {
	val := []byte("0xF5")

	err := testStore.Set("0xF6", val, 0)
	require.NoError(t, err)

	result, err := testStore.Get("0xF6")
	require.NoError(t, err)
	require.Equal(t, val, result)
}

func Test_Neo4jStore_Close(t *testing.T) {
	require.NoError(t, testStore.Close())

	require.NotPanics(t, func() {
		require.NoError(t, testStore.Close())
	})
}

func Test_Neo4jStore_Conn(t *testing.T) {
	require.True(t, testStore.Conn() != nil)
}

func Benchmark_Neo4jStore_Set(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()

	var err error
	for i := 0; i < b.N; i++ {
		err = testStore.Set("john", []byte("doe"), 0)
	}

	require.NoError(b, err)
}

func Benchmark_Neo4jStore_Get(b *testing.B) {
	err := testStore.Set("john", []byte("doe"), 0)
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		_, err = testStore.Get("john")
	}

	require.NoError(b, err)
}

func Benchmark_Neo4jStore_SetAndDelete(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()

	var err error
	for i := 0; i < b.N; i++ {
		_ = testStore.Set("john", []byte("doe"), 0)
		err = testStore.Delete("john")
	}

	require.NoError(b, err)
}

func Test_Neo4jStore_NewFromConnection(t *testing.T) {
	// A driver of its own: Test_Neo4jStore_Close has already closed the shared testStore's.
	driver := newTestDriver(t)

	store := NewFromConnection(driver, Config{Node: "existing_storage"})
	require.True(t, driver == store.Conn())

	require.NoError(t, store.Set("john", []byte("doe"), 0))

	result, err := store.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), result)

	// The driver is the caller's, so closing this storage must leave it usable.
	require.NoError(t, store.Close())
	require.NoError(t, driver.VerifyConnectivity(context.Background()))
	require.ErrorIs(t, store.Set("jane", []byte("doe"), 0), ErrClosed)
}

func Test_Neo4jStore_NewFromConnection_Nil(t *testing.T) {
	require.Panics(t, func() {
		NewFromConnection(nil)
	})
}

// newTestDriver opens a driver of its own on the shared test container.
func newTestDriver(t *testing.T) neo4jdriver.DriverWithContext {
	t.Helper()

	driver, err := neo4jdriver.NewDriverWithContext(testConfig.URI, neo4jdriver.BasicAuth(testConfig.Username, testConfig.Password, ""))
	require.NoError(t, err)
	t.Cleanup(func() { _ = driver.Close(context.Background()) })

	return driver
}

// closedAddr returns a loopback address nothing listens on.
func closedAddr(t *testing.T) string {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())

	return addr
}

// requirePanicContains runs fn and requires it to panic with a message containing want.
// log.Panicf panics with the text it logs, so the recovered value carries the message.
func requirePanicContains(t *testing.T, want string, fn func()) {
	t.Helper()

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		fn()
	}()

	require.NotNil(t, recovered, "expected a panic")
	require.Contains(t, fmt.Sprint(recovered), want)
}

// closeFailDriver wraps a real driver, failing Close until failClose is cleared.
type closeFailDriver struct {
	neo4jdriver.DriverWithContext
	failClose bool
	closed    int
}

func (d *closeFailDriver) Close(ctx context.Context) error {
	d.closed++
	if d.failClose {
		return errors.New("close failed")
	}
	return d.DriverWithContext.Close(ctx)
}

func Test_Neo4jConfig_Default_NoArgs(t *testing.T) {
	require.Equal(t, ConfigDefault, configDefault())
}

func Test_Neo4jConfig_Default_Overrides(t *testing.T) {
	cfg := configDefault(Config{Username: "neo4j", Password: "secret"})
	require.Equal(t, ConfigDefault.URI, cfg.URI)
	require.Equal(t, ConfigDefault.Node, cfg.Node)
	require.Equal(t, ConfigDefault.GCInterval, cfg.GCInterval)
	require.NotNil(t, cfg.Auth)

	cfg = configDefault(Config{URI: "bolt://example:7687", Node: "custom", GCInterval: time.Minute})
	require.Equal(t, "bolt://example:7687", cfg.URI)
	require.Equal(t, "custom", cfg.Node)
	require.Equal(t, time.Minute, cfg.GCInterval)
	require.NotNil(t, cfg.Auth)
}

func Test_Neo4jStore_New_InvalidURI(t *testing.T) {
	requirePanicContains(t, "Unable to create connection pool", func() {
		NewWithContext(context.Background(), Config{URI: "bad://localhost"})
	})
}

func Test_Neo4jStore_New_Unreachable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	requirePanicContains(t, "Unable to verify connection", func() {
		NewWithContext(ctx, Config{URI: "bolt://" + closedAddr(t)})
	})
}

func Test_Neo4jStore_New_ResetFails(t *testing.T) {
	driver := newTestDriver(t)

	// A node name that is not a valid Cypher label makes the reset query fail.
	requirePanicContains(t, "Unable to reset storage", func() {
		NewFromConnectionWithContext(context.Background(), driver, Config{Node: "bad name", Reset: true})
	})

	// A borrowed driver is not closed on failure.
	require.NoError(t, driver.VerifyConnectivity(context.Background()))
}

func Test_Neo4jStore_New_ConstraintFails(t *testing.T) {
	driver := newTestDriver(t)

	requirePanicContains(t, "Unable to create constraint on key", func() {
		NewFromConnectionWithContext(context.Background(), driver, Config{Node: "bad name"})
	})
	require.NoError(t, driver.VerifyConnectivity(context.Background()))
}

func Test_Neo4jStore_New_OwnedDriver_ConstraintFails(t *testing.T) {
	requirePanicContains(t, "Unable to create constraint on key", func() {
		NewWithContext(context.Background(), Config{
			URI:      testConfig.URI,
			Username: testConfig.Username,
			Password: testConfig.Password,
			Node:     "bad name",
		})
	})
}

func Test_Neo4jStore_Closed(t *testing.T) {
	store := NewFromConnection(newTestDriver(t), Config{Node: "closed_store"})
	require.NoError(t, store.Close())

	val, err := store.Get("john")
	require.ErrorIs(t, err, ErrClosed)
	require.Nil(t, val)

	require.ErrorIs(t, store.Set("john", []byte("doe"), 0), ErrClosed)
	require.ErrorIs(t, store.Delete("john"), ErrClosed)
	require.ErrorIs(t, store.Reset(), ErrClosed)
}

func Test_Neo4jStore_EmptyKeyOrValue(t *testing.T) {
	driver := newTestDriver(t)
	store := NewFromConnection(driver, Config{Node: "empty_store", Reset: true})
	defer store.Close()

	val, err := store.Get("")
	require.NoError(t, err)
	require.Nil(t, val)

	require.NoError(t, store.Set("", []byte("doe"), 0))
	require.NoError(t, store.Set("john", nil, 0))
	require.NoError(t, store.Set("john", []byte{}, 0))

	// Nothing may have been written.
	res, err := neo4jdriver.ExecuteQuery(context.Background(), driver,
		"MATCH (n:empty_store) RETURN count(n) AS c", nil, neo4jdriver.EagerResultTransformer)
	require.NoError(t, err)
	count, _, err := neo4jdriver.GetRecordValue[int64](res.Records[0], "c")
	require.NoError(t, err)
	require.Zero(t, count)

	// An empty key deletes nothing.
	require.NoError(t, store.Set("john", []byte("doe"), 0))
	require.NoError(t, store.Delete(""))

	val, err = store.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), val)
}

func Test_Neo4jStore_CancelledContext(t *testing.T) {
	store := NewFromConnection(newTestDriver(t), Config{Node: "cancelled_store"})
	defer store.Close()

	require.NoError(t, store.Set("john", []byte("doe"), 0))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	val, err := store.GetWithContext(ctx, "john")
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, val)
	require.ErrorIs(t, store.DeleteWithContext(ctx, "john"), context.Canceled)
	require.ErrorIs(t, store.ResetWithContext(ctx), context.Canceled)

	// The failed delete and reset left the entry in place.
	val, err = store.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), val)
}

func Test_Neo4jStore_ParseData(t *testing.T) {
	for name, tc := range map[string]struct {
		data map[string]any
		val  []byte
		exp  int64
	}{
		"as set":      {map[string]any{"k": "john", "v": []byte("doe"), "e": int64(7)}, []byte("doe"), 7},
		"no exp":      {map[string]any{"k": "john", "v": []byte("doe")}, []byte("doe"), 0},
		"no value":    {map[string]any{"k": "john", "e": int64(7)}, nil, 7},
		"float exp":   {map[string]any{"k": "john", "v": []byte("doe"), "e": float64(7)}, []byte("doe"), 7},
		"base64 text": {map[string]any{"k": "john", "v": "ZG9l", "e": int64(7)}, []byte("doe"), 7},
	} {
		val, exp, err := parseData(tc.data)
		require.NoError(t, err, name)
		require.Equal(t, tc.val, val, name)
		require.Equal(t, tc.exp, exp, name)
	}

	_, _, err := parseData(map[string]any{"v": []byte("doe"), "e": "never"})
	require.Error(t, err)
	_, _, err = parseData(map[string]any{"v": []byte("doe"), "e": math.NaN()})
	require.Error(t, err)
}

func Test_Neo4jStore_Get_MalformedData(t *testing.T) {
	driver := newTestDriver(t)
	store := NewFromConnection(driver, Config{Node: "malformed_get", Reset: true})
	defer store.Close()

	// The expiration is stored as a string, which cannot be decoded into the model.
	_, err := neo4jdriver.ExecuteQuery(context.Background(), driver,
		"CREATE (n:malformed_get { k: $key, v: $val, e: 'never' }) FINISH",
		map[string]any{"key": "broken", "val": []byte("doe")},
		neo4jdriver.EagerResultTransformer,
	)
	require.NoError(t, err)

	val, err := store.Get("broken")
	require.ErrorContains(t, err, "error parsing result data")
	require.Nil(t, val)

	// Well-formed entries on the same node label remain readable.
	require.NoError(t, store.Set("fine", []byte("doe"), 0))
	val, err = store.Get("fine")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), val)
}

func Test_Neo4jStore_Operations_DriverClosed(t *testing.T) {
	// A driver closed behind the storage's back fails with the driver's error, not ErrClosed.
	driver := newTestDriver(t)
	store := NewFromConnection(driver, Config{Node: "driver_closed"})
	defer store.Close()
	require.NoError(t, driver.Close(context.Background()))

	var usageErr *neo4jdriver.UsageError
	_, err := store.Get("john")
	require.ErrorAs(t, err, &usageErr)
	require.ErrorAs(t, store.Set("john", []byte("doe"), 0), &usageErr)
	require.ErrorAs(t, store.Delete("john"), &usageErr)
	require.ErrorAs(t, store.Reset(), &usageErr)
}

func Test_Neo4jStore_Close_OwnedDriverFailure(t *testing.T) {
	driver := &closeFailDriver{DriverWithContext: newTestDriver(t), failClose: true}
	store := &Storage{
		db:      driver,
		ownsDB:  true,
		done:    make(chan struct{}),
		stopped: make(chan struct{}),
	}
	close(store.stopped)

	// A failed close is reported and not latched, so it can be retried.
	require.ErrorContains(t, store.Close(), "close failed")
	require.False(t, store.isClosed())
	require.Equal(t, 1, driver.closed)

	driver.failClose = false
	require.NoError(t, store.Close())
	require.True(t, store.isClosed())
	require.Equal(t, 2, driver.closed)

	// Idempotent once closed: the driver is not closed again.
	require.NoError(t, store.Close())
	require.Equal(t, 2, driver.closed)
	require.ErrorIs(t, store.Set("john", []byte("doe"), 0), ErrClosed)
}

func Test_Neo4jStore_GC_RemovesExpired(t *testing.T) {
	driver := newTestDriver(t)
	store := NewFromConnection(driver, Config{
		Node:       "gc_store",
		Reset:      true,
		GCInterval: 100 * time.Millisecond,
	})
	defer store.Close()

	// Entries are written directly so the expiration can already lie in the past.
	_, err := neo4jdriver.ExecuteQuery(context.Background(), driver,
		`CREATE (:gc_store { k: 'expired', v: $val, e: 1 }),
		        (:gc_store { k: 'forever', v: $val, e: 0 }),
		        (:gc_store { k: 'future', v: $val, e: $future }) FINISH`,
		map[string]any{"val": []byte("doe"), "future": time.Now().Add(time.Hour).Unix()},
		neo4jdriver.EagerResultTransformer,
	)
	require.NoError(t, err)

	count := func(key string) (int64, error) {
		res, err := neo4jdriver.ExecuteQuery(context.Background(), driver,
			"MATCH (n:gc_store { k: $key }) RETURN count(n) AS c",
			map[string]any{"key": key}, neo4jdriver.EagerResultTransformer)
		if err != nil {
			return 0, err
		}
		c, _, err := neo4jdriver.GetRecordValue[int64](res.Records[0], "c")
		return c, err
	}

	require.Eventually(t, func() bool {
		c, err := count("expired")
		return err == nil && c == 0
	}, 10*time.Second, 50*time.Millisecond)

	for _, key := range []string{"forever", "future"} {
		c, err := count(key)
		require.NoError(t, err)
		require.EqualValues(t, 1, c, key)
	}

	val, err := store.Get("future")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), val)
}

func Test_Neo4jStore_GC_KeepsConcurrentlyRefreshed(t *testing.T) {
	ctx := context.Background()
	driver := newTestDriver(t)
	store := NewFromConnection(driver, Config{
		Node:       "gc_race_store",
		Reset:      true,
		GCInterval: time.Hour,
	})
	defer store.Close()

	_, err := neo4jdriver.ExecuteQuery(ctx, driver,
		"CREATE (:gc_race_store { k: 'refreshed', v: $val, e: 1 }) FINISH",
		map[string]any{"val": []byte("old")}, neo4jdriver.EagerResultTransformer)
	require.NoError(t, err)

	// A refresh of the expired entry that still holds the node's lock when the sweep reaches it.
	session := driver.NewSession(ctx, neo4jdriver.SessionConfig{})
	defer func() { require.NoError(t, session.Close(ctx)) }()
	tx, err := session.BeginTransaction(ctx)
	require.NoError(t, err)
	res, err := tx.Run(ctx, store.cypherMerge, map[string]any{"key": "refreshed", "val": []byte("new"), "exp": int64(0)})
	require.NoError(t, err)
	_, err = res.Consume(ctx)
	require.NoError(t, err)

	swept := make(chan struct{})
	go func() {
		defer close(swept)
		store.gc(ctx, time.Now())
	}()
	time.Sleep(time.Second)
	require.NoError(t, tx.Commit(ctx))
	<-swept

	val, err := store.Get("refreshed")
	require.NoError(t, err)
	require.Equal(t, []byte("new"), val)
}

func Test_Neo4jStore_Set_Concurrent_OneNode(t *testing.T) {
	ctx := context.Background()
	driver := newTestDriver(t)
	store := NewFromConnection(driver, Config{Node: "unique_store", Reset: true})
	defer store.Close()

	// A Set of an absent key that has not committed yet when the next Set of that key arrives.
	session := driver.NewSession(ctx, neo4jdriver.SessionConfig{})
	defer func() { require.NoError(t, session.Close(ctx)) }()
	tx, err := session.BeginTransaction(ctx)
	require.NoError(t, err)
	res, err := tx.Run(ctx, store.cypherMerge, map[string]any{"key": "john", "val": []byte("first"), "exp": int64(0)})
	require.NoError(t, err)
	_, err = res.Consume(ctx)
	require.NoError(t, err)

	set := make(chan error, 1)
	go func() { set <- store.Set("john", []byte("second"), 0) }()
	time.Sleep(time.Second)
	require.NoError(t, tx.Commit(ctx))
	require.NoError(t, <-set)

	// Without the constraint the second Set does not see the uncommitted node and creates its own.
	counted, err := neo4jdriver.ExecuteQuery(ctx, driver,
		"MATCH (n:unique_store { k: $key }) RETURN count(n) AS c",
		map[string]any{"key": "john"}, neo4jdriver.EagerResultTransformer)
	require.NoError(t, err)
	c, _, err := neo4jdriver.GetRecordValue[int64](counted.Records[0], "c")
	require.NoError(t, err)
	require.EqualValues(t, 1, c)

	val, err := store.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("second"), val)
}

func Test_Neo4jStore_New_ReplacesPlainIndex(t *testing.T) {
	ctx := context.Background()
	driver := newTestDriver(t)
	// A label of its own: the schema outlives the test, and a second run must not find the constraint.
	node := fmt.Sprintf("legacy_store_%d", time.Now().UnixNano())

	// What an earlier version leaves behind: a plain index on the key, and a key stored twice.
	_, err := neo4jdriver.ExecuteQuery(ctx, driver,
		fmt.Sprintf("CREATE INDEX FOR (n:%s) ON (n.k)", node), nil, neo4jdriver.EagerResultTransformer)
	require.NoError(t, err)
	_, err = neo4jdriver.ExecuteQuery(ctx, driver,
		fmt.Sprintf("CREATE (:%[1]s { k: 'john', v: $val, e: 0 }), (:%[1]s { k: 'john', v: $val, e: 0 }), (:%[1]s { k: 'jane', v: $val, e: 0 }) FINISH", node),
		map[string]any{"val": []byte("doe")}, neo4jdriver.EagerResultTransformer)
	require.NoError(t, err)

	store := NewFromConnection(driver, Config{Node: node})
	defer store.Close()

	constraints, err := neo4jdriver.ExecuteQuery(ctx, driver,
		"SHOW CONSTRAINTS YIELD name, labelsOrTypes, properties WHERE labelsOrTypes = [$node] AND properties = ['k'] RETURN name",
		map[string]any{"node": node}, neo4jdriver.EagerResultTransformer)
	require.NoError(t, err)
	require.Len(t, constraints.Records, 1)

	// One copy of the doubled key is left, and the other key is untouched.
	for _, key := range []string{"john", "jane"} {
		counted, err := neo4jdriver.ExecuteQuery(ctx, driver,
			fmt.Sprintf("MATCH (n:%s { k: $key }) RETURN count(n) AS c", node),
			map[string]any{"key": key}, neo4jdriver.EagerResultTransformer)
		require.NoError(t, err)
		c, _, err := neo4jdriver.GetRecordValue[int64](counted.Records[0], "c")
		require.NoError(t, err)
		require.EqualValues(t, 1, c, key)

		val, err := store.Get(key)
		require.NoError(t, err)
		require.Equal(t, []byte("doe"), val)
	}
}

// Of the copies an earlier version left for one key, the live one stays, and of several live ones, the one that
// expires last; the order the copies were created in does not decide.
func Test_Neo4jStore_New_Dedupe_Keeps_Live_Copy(t *testing.T) {
	ctx := context.Background()
	driver := newTestDriver(t)
	node := fmt.Sprintf("dedupe_store_%d", time.Now().UnixNano())

	_, err := neo4jdriver.ExecuteQuery(ctx, driver,
		fmt.Sprintf("CREATE INDEX FOR (n:%s) ON (n.k)", node), nil, neo4jdriver.EagerResultTransformer)
	require.NoError(t, err)
	past, soon := time.Now().Add(-time.Hour).Unix(), time.Now().Add(time.Hour).Unix()
	for _, entry := range []struct {
		key, val string
		exp      int64
	}{
		{"john", "expired", past}, {"john", "live", 0},
		{"jane", "soon", soon}, {"jane", "never", 0}, {"jane", "gone", past},
	} {
		_, err = neo4jdriver.ExecuteQuery(ctx, driver,
			fmt.Sprintf("CREATE (:%s { k: $key, v: $val, e: $exp }) FINISH", node),
			map[string]any{"key": entry.key, "val": []byte(entry.val), "exp": entry.exp}, neo4jdriver.EagerResultTransformer)
		require.NoError(t, err)
	}

	store := NewFromConnection(driver, Config{Node: node})
	defer store.Close()

	for key, want := range map[string]string{"john": "live", "jane": "never"} {
		val, err := store.Get(key)
		require.NoError(t, err)
		require.Equal(t, []byte(want), val, key)
	}
}

// A Node given quoted, for a label that ends in a backtick, still finds the plain index an earlier version made.
func Test_Neo4jStore_New_ReplacesPlainIndex_QuotedLabel(t *testing.T) {
	ctx := context.Background()
	driver := newTestDriver(t)
	label := fmt.Sprintf("legacy_tick_%d`", time.Now().UnixNano())
	node := "`" + strings.ReplaceAll(label, "`", "``") + "`"

	_, err := neo4jdriver.ExecuteQuery(ctx, driver,
		fmt.Sprintf("CREATE INDEX FOR (n:%s) ON (n.k)", node), nil, neo4jdriver.EagerResultTransformer)
	require.NoError(t, err)

	store := NewFromConnection(driver, Config{Node: node})
	defer store.Close()

	constraints, err := neo4jdriver.ExecuteQuery(ctx, driver,
		"SHOW CONSTRAINTS YIELD labelsOrTypes, properties WHERE labelsOrTypes = [$label] AND properties = ['k'] RETURN count(*) AS c",
		map[string]any{"label": label}, neo4jdriver.EagerResultTransformer)
	require.NoError(t, err)
	c, _, err := neo4jdriver.GetRecordValue[int64](constraints.Records[0], "c")
	require.NoError(t, err)
	require.EqualValues(t, 1, c)
}

// Each Node gets a constraint of its own: a fixed name would leave every label after the first unindexed.
func Test_Neo4jStore_New_ConstraintPerNode(t *testing.T) {
	ctx := context.Background()
	driver := newTestDriver(t)

	for _, node := range []string{"constraint_store_a", "constraint_store_b"} {
		store := NewFromConnection(driver, Config{Node: node})
		require.NoError(t, store.Close())

		constraints, err := neo4jdriver.ExecuteQuery(ctx, driver,
			"SHOW CONSTRAINTS YIELD labelsOrTypes, properties WHERE labelsOrTypes = [$node] AND properties = ['k'] RETURN count(*) AS c",
			map[string]any{"node": node}, neo4jdriver.EagerResultTransformer)
		require.NoError(t, err)
		c, _, err := neo4jdriver.GetRecordValue[int64](constraints.Records[0], "c")
		require.NoError(t, err)
		require.EqualValues(t, 1, c, node)
	}
}

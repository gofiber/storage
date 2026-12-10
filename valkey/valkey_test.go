package valkey

import (
	"context"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
	"github.com/valkey-io/valkey-go"

	testredis "github.com/gofiber/storage/testhelpers/redis"
)

const (
	// valkeyImage is the default image used for running Valkey in tests.
	valkeyImage       = "public.ecr.aws/valkey/valkey:8"
	valkeyImageEnvVar = "TEST_VALKEY_IMAGE"
)

var (
	// benchmarkStore is a singleton store used for all benchmarks
	benchmarkStore *Storage
	// benchmarkStoreOnce ensures the store is initialized only once
	benchmarkStoreOnce sync.Once
)

// initBenchmarkStore initializes the singleton store for benchmarks.
// There is no need to call Close() on the returned store, it will be reused
// for all benchmarks. Testcontainers will reuse the container if it already exists
// and will terminate it at the end of a test session.
func initBenchmarkStore(b *testing.B) {
	benchmarkStoreOnce.Do(func() {
		benchmarkStore = newTestStore(b, testredis.WithReuse("valkey-benchmark"))
	})

	// The Once runs for the first benchmark only, so a failed container left later ones with a nil store.
	if benchmarkStore == nil {
		b.Fatal("benchmark store unavailable: the container failed to start, see the first benchmark's failure")
	}
}

// newConfigFromContainer creates a Redis configuration using Testcontainers.
// It configures the container based on the provided options and returns a Config
// that can be used to connect to the container.
// The container is cleaned up when the test completes.
func newConfigFromContainer(t testing.TB, opts ...testredis.Option) Config {
	t.Helper()

	img := valkeyImage
	if imgFromEnv := os.Getenv(valkeyImageEnvVar); imgFromEnv != "" {
		img = imgFromEnv
	}

	redisCtr := testredis.Start(t, img, opts...)

	cfg := Config{
		Reset:       true,
		TLSConfig:   redisCtr.TLSConfig,
		InitAddress: redisCtr.Addrs,
		URL:         redisCtr.URL,
	}

	return cfg
}

// newTestStore creates a new Redis storage instance backed by Testcontainers.
// It configures the container based on the provided options and returns a Storage
// instance connected to the container. The caller is responsible for calling
// Close() on the returned Storage when done.
func newTestStore(t testing.TB, opts ...testredis.Option) *Storage {
	return New(newConfigFromContainer(t, opts...))
}

func Test_Valkey_Set(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)
}

func Test_Valkey_NewWithContext(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	testStore := NewWithContext(context.Background(), newConfigFromContainer(t))
	require.NotNil(t, testStore)
	defer testStore.Close()

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	result, err := testStore.Get(key)
	require.NoError(t, err)
	require.Equal(t, val, result)
}

func Test_Valkey_SetWithContext(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	testStore := newTestStore(t)
	defer testStore.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := testStore.SetWithContext(ctx, key, val, 0)
	require.ErrorIs(t, err, context.Canceled)
}

func Test_Valkey_Set_Override(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	err = testStore.Set(key, val, 0)
	require.NoError(t, err)
}

func Test_Valkey_Get(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	result, err := testStore.Get(key)
	require.NoError(t, err)
	require.Equal(t, val, result)
}

func Test_Valkey_GetWithContext(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	result, err := testStore.GetWithContext(ctx, key)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, len(result))
}

func Test_Valkey_Expiration(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
		exp = 1 * time.Second
	)

	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set(key, val, exp)
	require.NoError(t, err)

	time.Sleep(1100 * time.Millisecond)

	result, err := testStore.Get(key)
	require.NoError(t, err)
	require.Zero(t, len(result))
}

func Test_Valkey_Get_NotExist(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	result, err := testStore.Get("notexist")
	require.NoError(t, err)
	require.Zero(t, len(result))
}

func Test_Valkey_Delete(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	err = testStore.Delete(key)
	require.NoError(t, err)

	result, err := testStore.Get(key)
	require.NoError(t, err)
	require.Zero(t, len(result))
}

func Test_Valkey_DeleteWithContext(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)
	testStore := newTestStore(t)
	defer testStore.Close()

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

func Test_Valkey_Reset(t *testing.T) {
	val := []byte("doe")

	testStore := newTestStore(t)
	defer testStore.Close()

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

func Test_Valkey_ResetWithContext(t *testing.T) {
	val := []byte("doe")

	testStore := newTestStore(t)
	defer testStore.Close()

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

func Test_Valkey_Close(t *testing.T) {
	testStore := newTestStore(t)
	require.Nil(t, testStore.Close())
}

func Test_Valkey_Conn(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	require.True(t, testStore.Conn() != nil)
}

func Test_Valkey_WithTLS(t *testing.T) {
	testFn := func(t *testing.T, secureURL bool, mtlsDisabled bool) {
		t.Helper()

		testStore := newTestStore(t, testredis.WithTLS(secureURL, mtlsDisabled))
		defer testStore.Close()

		var (
			key = "clark"
			val = []byte("kent")
		)

		err := testStore.Set(key, val, 0)
		require.NoError(t, err)

		result, err := testStore.Get(key)
		require.NoError(t, err)
		require.Equal(t, val, result)

		err = testStore.Delete(key)
		require.NoError(t, err)
	}

	t.Run("insecure-url/mtls-disabled", func(t *testing.T) {
		testFn(t, false, true)
	})

	t.Run("insecure-url/mtls-enabled", func(t *testing.T) {
		testFn(t, false, false)
	})

	t.Run("secure-url/mtls-disabled", func(t *testing.T) {
		testFn(t, true, true)
	})

	t.Run("secure-url/mtls-enabled", func(t *testing.T) {
		testFn(t, true, false)
	})
}

func Test_Valkey_With_HostPort(t *testing.T) {
	testStore := newTestStore(t, testredis.WithHostPort())
	defer testStore.Close()

	var (
		key = "bruce"
		val = []byte("wayne")
	)

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	result, err := testStore.Get(key)
	require.NoError(t, err)
	require.Equal(t, val, result)

	err = testStore.Delete(key)
	require.NoError(t, err)
	require.Nil(t, testStore.Close())
}

func Test_Valkey_With_URL(t *testing.T) {
	testStore := newTestStore(t, testredis.WithAddress(), testredis.WithURL(false))
	defer testStore.Close()

	var (
		key = "bruce"
		val = []byte("wayne")
	)

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	result, err := testStore.Get(key)
	require.NoError(t, err)
	require.Equal(t, val, result)

	err = testStore.Delete(key)
	require.NoError(t, err)
	require.Nil(t, testStore.Close())
}

func Test_Valkey_With_TLS_URL(t *testing.T) {
	testStore := newTestStore(t, testredis.WithTLS(true, false), testredis.WithAddress(), testredis.WithURL(true))
	defer testStore.Close()

	var (
		key = "bruce"
		val = []byte("wayne")
	)

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	result, err := testStore.Get(key)
	require.NoError(t, err)
	require.Equal(t, val, result)

	err = testStore.Delete(key)
	require.NoError(t, err)
	require.Nil(t, testStore.Close())
}

func Test_Valkey_Cluster(t *testing.T) {
	t.Skip("TODO: Replace with containerized cluster when testcontainers-go Valkey module supports clustering")

	store := New(Config{
		InitAddress: []string{
			"localhost:7000",
			"localhost:7001",
			"localhost:7002",
			"localhost:7003",
			"localhost:7004",
			"localhost:7005",
		},
	})

	var (
		key = "bruce"
		val = []byte("wayne")
	)

	err := store.Set(key, val, 0)
	require.NoError(t, err)

	result, err := store.Get(key)
	require.NoError(t, err)
	require.Equal(t, val, result)

	err = store.Delete(key)
	require.NoError(t, err)
	require.Nil(t, store.Close())
}

func Benchmark_Valkey_Set(b *testing.B) {
	initBenchmarkStore(b)

	b.ReportAllocs()
	b.ResetTimer()

	var err error
	for i := 0; i < b.N; i++ {
		err = benchmarkStore.Set("john", []byte("doe"), 0)
	}

	require.NoError(b, err)
}

func Benchmark_Valkey_Get(b *testing.B) {
	initBenchmarkStore(b)

	err := benchmarkStore.Set("john", []byte("doe"), 0)
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		_, err = benchmarkStore.Get("john")
	}

	require.NoError(b, err)
}

func Benchmark_Valkey_SetAndDelete(b *testing.B) {
	initBenchmarkStore(b)

	b.ReportAllocs()
	b.ResetTimer()

	var err error
	for i := 0; i < b.N; i++ {
		_ = benchmarkStore.Set("john", []byte("doe"), 0)
		err = benchmarkStore.Delete("john")
	}

	require.NoError(b, err)
}

func Test_Valkey_ConfigDefault_CacheTTL(t *testing.T) {
	// Client-side caching is opt-in, since a cached Get can lag the storage's own writes.
	require.Zero(t, configDefault(Config{}).CacheTTL)

	// An explicit value is still honoured.
	require.Equal(t, 5*time.Second, configDefault(Config{CacheTTL: 5 * time.Second}).CacheTTL)
}

func Test_Valkey_Set_Huge_Expiration(t *testing.T) {
	// The count used to be turned back into a Duration, which overflowed int64 and wrapped negative.
	ms := expirationMilliseconds(time.Duration(math.MaxInt64))

	require.Positive(t, ms)
	require.Negative(t, int64(time.Duration(ms)*time.Millisecond), "the old round trip overflowed")

	// Sub-millisecond expirations round up rather than reaching zero, which the server rejects.
	require.Equal(t, int64(1), expirationMilliseconds(time.Microsecond))
	require.Equal(t, int64(2), expirationMilliseconds(1500*time.Microsecond))
	require.Equal(t, int64(1000), expirationMilliseconds(time.Second))
}

func Test_Valkey_ConfigDefault_AlwaysPipelining(t *testing.T) {
	// The documented default is on, and a zero value cannot express "off", hence the separate field.
	require.True(t, configDefault(Config{}).AlwaysPipelining)
	require.True(t, configDefault(Config{AlwaysPipelining: false}).AlwaysPipelining)
	require.False(t, configDefault(Config{DisableAlwaysPipelining: true}).AlwaysPipelining)
}

func Test_Valkey_NewFromConnection(t *testing.T) {
	owner := newTestStore(t)
	defer owner.Close()

	borrowed := NewFromConnection(owner.Conn())
	require.True(t, owner.Conn() == borrowed.Conn())

	require.NoError(t, borrowed.Set("john", []byte("doe"), 0))

	val, err := borrowed.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), val)

	// The client belongs to owner, so it must still work after borrowed was closed.
	require.NoError(t, borrowed.Close())
	require.NoError(t, owner.Set("jane", []byte("doe"), 0))

	// borrowed itself is closed: leaving the client open is not leaving the storage usable.
	_, err = borrowed.Get("john")
	require.ErrorIs(t, err, ErrClosed)

	// Reset is honoured on a borrowed client rather than quietly dropped.
	flushed := NewFromConnection(owner.Conn(), Config{Reset: true})
	defer flushed.Close()

	val, err = flushed.Get("jane")
	require.NoError(t, err)
	require.Nil(t, val)
}

func Test_Valkey_NewFromConnection_Nil(t *testing.T) {
	require.Panics(t, func() {
		NewFromConnection(nil)
	})
}

func Test_Valkey_Get_ReadsOwnWrites(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	// A cached Get raced the invalidation of the storage's own write, hence the loop.
	for i := range 200 {
		require.NoError(t, testStore.Set("john", []byte("doe"), 0))
		_, err := testStore.Get("john")
		require.NoError(t, err)

		require.NoError(t, testStore.Set("john", []byte("smith"), 0))
		val, err := testStore.Get("john")
		require.NoError(t, err)
		require.Equal(t, []byte("smith"), val, "iteration %d: Get after Set", i)

		require.NoError(t, testStore.Delete("john"))
		val, err = testStore.Get("john")
		require.NoError(t, err)
		require.Nil(t, val, "iteration %d: Get after Delete", i)
	}
}

func Test_Valkey_Get_LeavesNoTrackingRecords(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	// Only a cached read registers the key with the server's tracking table.
	tracked := func() int {
		info, err := testStore.Conn().Do(context.Background(), testStore.Conn().B().Info().Section("stats").Build()).ToString()
		require.NoError(t, err)
		for _, line := range strings.Split(info, "\r\n") {
			if n, ok := strings.CutPrefix(line, "tracking_total_keys:"); ok {
				keys, err := strconv.Atoi(n)
				require.NoError(t, err)
				return keys
			}
		}
		t.Fatal("no tracking_total_keys in INFO stats")
		return 0
	}
	before := tracked()
	for i := range 50 {
		key := "tracked-" + strconv.Itoa(i)
		require.NoError(t, testStore.Set(key, []byte("doe"), 0))
		_, err := testStore.Get(key)
		require.NoError(t, err)
		_, err = testStore.Get(key + "-missing")
		require.NoError(t, err)
	}
	require.LessOrEqual(t, tracked(), before)
}

func Test_Valkey_Get_ReturnsCopy(t *testing.T) {
	base := newConfigFromContainer(t)

	for _, ttl := range []time.Duration{0, time.Minute} {
		cfg := base
		cfg.CacheTTL = ttl
		testStore := New(cfg)

		require.NoError(t, testStore.Set("john", []byte("doe"), 0))
		val, err := testStore.Get("john")
		require.NoError(t, err)
		val[0] = 'X'

		val, err = testStore.Get("john")
		require.NoError(t, err)
		require.Equal(t, []byte("doe"), val, "CacheTTL %v", ttl)
		require.NoError(t, testStore.Close())
	}
}

// recordingClient keeps the commands it is handed instead of sending them, the way the real client
// keeps a command that is still queued when ctx ends, and a cached key, after the call returned.
type recordingClient struct {
	valkey.Client
	sent [][]string
}

func (c *recordingClient) Do(_ context.Context, cmd valkey.Completed) valkey.ValkeyResult {
	c.sent = append(c.sent, cmd.Commands())
	return valkey.ValkeyResult{}
}

func (c *recordingClient) DoCache(_ context.Context, cmd valkey.Cacheable, _ time.Duration) valkey.ValkeyResult {
	c.sent = append(c.sent, cmd.Commands())
	return valkey.ValkeyResult{}
}

func Test_Valkey_Commands_Copy_Key(t *testing.T) {
	// Nothing listens there: ForceSingleClient still returns a client, and only its command builder is used.
	offline, err := valkey.NewClient(valkey.ClientOption{InitAddress: []string{"127.0.0.1:1"}, ForceSingleClient: true})
	require.Error(t, err)
	require.NotNil(t, offline)
	defer offline.Close()

	for _, ttl := range []time.Duration{0, time.Minute} {
		client := &recordingClient{Client: offline}
		testStore := NewFromConnection(client, Config{CacheTTL: ttl})

		// Fiber passes keys that point into a request buffer, which it reuses once the call returned.
		buf := []byte("victim")
		key := unsafe.String(&buf[0], len(buf))

		// A context that can end: when it does, the real client leaves the command queued.
		ctx, cancel := context.WithCancel(context.Background())
		require.NoError(t, testStore.SetWithContext(ctx, key, []byte("doe"), 0))
		require.NoError(t, testStore.SetWithContext(ctx, key, []byte("doe"), time.Minute))
		require.NoError(t, testStore.DeleteWithContext(ctx, key))
		_, _ = testStore.GetWithContext(ctx, key)
		cancel()
		want := 4
		if ttl > 0 {
			// The cache keeps the key even when the context cannot end.
			_, _ = testStore.Get(key)
			want++
		}
		copy(buf, "attack")

		require.Len(t, client.sent, want, "CacheTTL %v", ttl)
		for _, cmd := range client.sent {
			require.Equal(t, "victim", cmd[1], "CacheTTL %v: %v", ttl, cmd)
		}
		require.NoError(t, testStore.Close())
	}
}

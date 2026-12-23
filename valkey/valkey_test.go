package valkey

import (
	"bytes"
	"context"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	err  error // returned by Do when set
}

func (c *recordingClient) Do(_ context.Context, cmd valkey.Completed) valkey.ValkeyResult {
	c.sent = append(c.sent, cmd.Commands())
	if c.err != nil {
		return valkey.NewErrorResult(c.err)
	}
	return valkey.ValkeyResult{}
}

func (c *recordingClient) DoCache(_ context.Context, cmd valkey.Cacheable, _ time.Duration) valkey.ValkeyResult {
	c.sent = append(c.sent, cmd.Commands())
	return valkey.ValkeyResult{}
}

func Test_Valkey_Commands_Copy_Key_And_Value(t *testing.T) {
	// Nothing listens there: ForceSingleClient still returns a client, and only its command builder is used.
	offline, err := valkey.NewClient(valkey.ClientOption{InitAddress: []string{"127.0.0.1:1"}, ForceSingleClient: true})
	require.Error(t, err)
	require.NotNil(t, offline)
	defer offline.Close()

	for _, ttl := range []time.Duration{0, time.Minute} {
		client := &recordingClient{Client: offline}
		testStore := NewFromConnection(client, Config{CacheTTL: ttl})

		// Fiber passes keys and values that point into request buffers, which it reuses once the call returned.
		buf := []byte("victim")
		key := unsafe.String(&buf[0], len(buf))
		val := []byte("doe")

		// A context that can end: when it does, the real client leaves the command queued.
		ctx, cancel := context.WithCancel(context.Background())
		require.NoError(t, testStore.SetWithContext(ctx, key, val, 0))
		require.NoError(t, testStore.SetWithContext(ctx, key, val, time.Minute))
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
		copy(val, "bad")

		require.Len(t, client.sent, want, "CacheTTL %v", ttl)
		for _, cmd := range client.sent {
			require.Equal(t, "victim", cmd[1], "CacheTTL %v: %v", ttl, cmd)
			if cmd[0] == "SET" {
				require.Equal(t, "doe", cmd[2], "CacheTTL %v: %v", ttl, cmd)
			}
		}
		require.NoError(t, testStore.Close())
	}
}

// The client can still be writing a command when it reports that the connection failed or that ctx ended, so
// neither the caller nor a later Set may change what the command points to.
func Test_Valkey_Set_Keeps_The_Command_Of_A_Failed_Call(t *testing.T) {
	// Nothing listens there: ForceSingleClient still returns a client, and only its command builder is used.
	offline, err := valkey.NewClient(valkey.ClientOption{InitAddress: []string{"127.0.0.1:1"}, ForceSingleClient: true})
	require.Error(t, err)
	require.NotNil(t, offline)

	// Owned like the client New makes.
	client := &recordingClient{Client: offline, err: io.ErrUnexpectedEOF}
	testStore := newStorage(context.Background(), client, true, configDefault())
	defer testStore.Close() //nolint:errcheck // best effort cleanup

	buf := []byte("victim")
	key := unsafe.String(&buf[0], len(buf))
	val := []byte("doe")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.ErrorIs(t, testStore.Set(key, val, 0), io.ErrUnexpectedEOF)
	require.ErrorIs(t, testStore.Set(key, val, time.Minute), io.ErrUnexpectedEOF)
	require.ErrorIs(t, testStore.SetWithContext(ctx, key, val, 0), io.ErrUnexpectedEOF)
	failed := client.sent

	client.sent, client.err = nil, nil
	copy(buf, "attack")
	copy(val, "bad")
	for range 10 {
		require.NoError(t, testStore.Set(key, val, 0))
	}
	require.Len(t, failed, 3)
	for _, cmd := range failed {
		require.Equal(t, []string{"SET", "victim", "doe"}, cmd[:3])
	}
}

// Set reuses its buffers, which must not mix up calls that run at the same time.
func Test_Valkey_Set_Concurrent(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close() //nolint:errcheck // best effort cleanup

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			key := strings.Repeat(strconv.Itoa(i), i+1)
			for n := range 100 {
				// Long and short in turn, with some over the size that is kept.
				want := bytes.Repeat([]byte{byte('a' + i)}, 1+n*7919%(maxPooledBuffer+4096))
				if err := testStore.Set(key, want, 0); err != nil {
					t.Errorf("Set %s: %v", key, err)
					return
				}
				got, err := testStore.Get(key)
				if err != nil || !bytes.Equal(got, want) {
					t.Errorf("Get %s: %d bytes instead of %d, %v", key, len(got), len(want), err)
					return
				}
			}
		})
	}
	wg.Wait()
}

// rawGet, rawPTTL, rawExists and rawSet read and write the server directly, past the storage.
func rawGet(t testing.TB, db valkey.Client, key string) string {
	t.Helper()
	val, err := db.Do(context.Background(), db.B().Get().Key(key).Build()).ToString()
	require.NoError(t, err)
	return val
}

func rawPTTL(t testing.TB, db valkey.Client, key string) time.Duration {
	t.Helper()
	ms, err := db.Do(context.Background(), db.B().Pttl().Key(key).Build()).AsInt64()
	require.NoError(t, err)
	// Capped as the driver caps it: a PX rounded up from the longest Duration exceeds it.
	if ms > math.MaxInt64/int64(time.Millisecond) {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(ms) * time.Millisecond
}

func rawExists(t testing.TB, db valkey.Client, key string) int64 {
	t.Helper()
	n, err := db.Do(context.Background(), db.B().Exists().Key(key).Build()).AsInt64()
	require.NoError(t, err)
	return n
}

func rawSet(t testing.TB, db valkey.Client, key, val string, exp time.Duration) {
	t.Helper()
	require.NoError(t, db.Do(context.Background(), db.B().Set().Key(key).Value(val).PxMilliseconds(exp.Milliseconds()).Build()).Error())
}

func Test_Valkey_Increment(t *testing.T) {
	testStore := newTestStore(t)
	defer func() { require.NoError(t, testStore.Close()) }()
	ctx := context.Background()
	db := testStore.Conn()

	count, ttl, err := testStore.IncrementWithContext(ctx, "n", -1, time.Minute)
	require.NoError(t, err)
	require.Zero(t, count, "a negative delta starts no counter")
	require.Zero(t, ttl)
	require.Zero(t, rawExists(t, db, "n"))

	count, ttl, err = testStore.IncrementWithContext(ctx, "n", 2, time.Minute)
	require.NoError(t, err)
	require.Equal(t, int64(2), count)
	require.Equal(t, time.Minute, ttl)

	count, ttl, err = testStore.IncrementWithContext(ctx, "n", -1, time.Hour)
	require.NoError(t, err)
	require.Equal(t, int64(1), count, "a negative delta credits a live counter")
	require.LessOrEqual(t, ttl, time.Minute, "a live counter keeps its expiry")
	require.Positive(t, ttl)

	count, _, err = testStore.IncrementWithContext(ctx, "n", -1, time.Hour)
	require.NoError(t, err)
	require.Zero(t, count, "a counter credited back to 0 stays live")
	count, ttl, err = testStore.IncrementWithContext(ctx, "n", 1, time.Hour)
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	require.LessOrEqual(t, ttl, time.Minute, "counting up from 0 does not reset the expiry")

	// A value without an expiry is no counter: a positive delta replaces it, a negative one keeps it.
	require.NoError(t, testStore.Set("plain", []byte("41"), 0))
	count, _, err = testStore.IncrementWithContext(ctx, "plain", -1, time.Minute)
	require.NoError(t, err)
	require.Zero(t, count)
	require.Equal(t, "41", rawGet(t, db, "plain"))
	count, ttl, err = testStore.IncrementWithContext(ctx, "plain", 1, time.Minute)
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	require.Equal(t, time.Minute, ttl)

	require.NoError(t, testStore.Set("text", []byte("doe"), time.Minute))
	_, _, err = testStore.IncrementWithContext(ctx, "text", 1, time.Minute)
	require.ErrorContains(t, err, "not an integer", "a live value that is no integer is the server's error")

	count, ttl, err = testStore.IncrementWithContext(ctx, "", 1, time.Minute)
	require.NoError(t, err, "an empty key is ignored")
	require.Zero(t, count)
	require.Zero(t, ttl)

	for _, exp := range []time.Duration{0, -time.Second} {
		_, _, err = testStore.IncrementWithContext(ctx, "n", 1, exp)
		require.ErrorIs(t, err, errIncrementExpiration)
	}
}

// Counts and deltas beyond 2^53 stay exact, which a Lua number would round.
func Test_Valkey_Increment_LargeValues(t *testing.T) {
	testStore := newTestStore(t)
	defer func() { require.NoError(t, testStore.Close()) }()
	ctx := context.Background()
	db := testStore.Conn()

	const big = int64(1<<53 + 1)
	count, _, err := testStore.IncrementWithContext(ctx, "delta", big, time.Minute)
	require.NoError(t, err)
	require.Equal(t, big, count)
	require.Equal(t, "9007199254740993", rawGet(t, db, "delta"))

	rawSet(t, db, "count", "9007199254740992", time.Minute)
	count, _, err = testStore.IncrementWithContext(ctx, "count", 1, time.Minute)
	require.NoError(t, err)
	require.Equal(t, big, count)
}

// Overflow in either direction is the server's error and leaves the count and its deadline as they were; sums
// that land exactly on a bound are fine.
func Test_Valkey_Increment_Overflow(t *testing.T) {
	testStore := newTestStore(t)
	defer func() { require.NoError(t, testStore.Close()) }()
	ctx := context.Background()
	db := testStore.Conn()

	for _, tc := range []struct {
		key, start string
		delta      int64
	}{
		{key: "max", start: "9223372036854775807", delta: 1},
		{key: "maxmax", start: "9223372036854775807", delta: math.MaxInt64},
	} {
		rawSet(t, db, tc.key, tc.start, time.Minute)
		_, _, err := testStore.IncrementWithContext(ctx, tc.key, tc.delta, time.Hour)
		require.ErrorContains(t, err, "overflow", tc.key)
		require.Equal(t, tc.start, rawGet(t, db, tc.key), "%s: the count is unchanged", tc.key)
		pttl := rawPTTL(t, db, tc.key)
		require.Positive(t, pttl)
		require.LessOrEqual(t, pttl, time.Minute, "%s: the deadline is unchanged", tc.key)
	}

	rawSet(t, db, "nearmax", "9223372036854775806", time.Minute)
	count, _, err := testStore.IncrementWithContext(ctx, "nearmax", 1, time.Hour)
	require.NoError(t, err)
	require.Equal(t, int64(math.MaxInt64), count)
	// A credit never takes a count below 0, so it leaves a negative one as it is.
	for _, start := range []string{"-9223372036854775808", "-1"} {
		rawSet(t, db, "neg", start, time.Minute)
		count, _, err = testStore.IncrementWithContext(ctx, "neg", math.MinInt64, time.Hour)
		require.NoError(t, err)
		require.Equal(t, start, strconv.FormatInt(count, 10))
	}

	count, _, err = testStore.IncrementWithContext(ctx, "new", math.MaxInt64, time.Minute)
	require.NoError(t, err)
	require.Equal(t, int64(math.MaxInt64), count, "a new counter may start at MaxInt64")
}

// The longest expiry a Duration can hold neither overflows the milliseconds sent to the server nor the TTL returned.
func Test_Valkey_Increment_LongExpiry(t *testing.T) {
	testStore := newTestStore(t)
	defer func() { require.NoError(t, testStore.Close()) }()
	ctx := context.Background()

	count, ttl, err := testStore.IncrementWithContext(ctx, "c", 1, time.Duration(math.MaxInt64))
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	require.Equal(t, time.Duration(math.MaxInt64), ttl, "exp is rounded up past the longest Duration")
	require.Positive(t, rawPTTL(t, testStore.Conn(), "c"))
}

func Test_Valkey_Increment_Expires(t *testing.T) {
	testStore := newTestStore(t)
	defer func() { require.NoError(t, testStore.Close()) }()
	ctx := context.Background()

	for range 3 {
		_, _, err := testStore.IncrementWithContext(ctx, "n", 1, 300*time.Millisecond)
		require.NoError(t, err)
	}
	time.Sleep(400 * time.Millisecond)
	count, ttl, err := testStore.IncrementWithContext(ctx, "n", 1, 300*time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, int64(1), count, "an expired counter starts over")
	require.Equal(t, 300*time.Millisecond, ttl)

	count, ttl, err = testStore.IncrementWithContext(ctx, "sub", 1, time.Microsecond)
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	require.Equal(t, time.Millisecond, ttl, "a sub-millisecond expiry rounds up to 1ms; PEXPIRE 0 would delete the key")
}

func Test_Valkey_Increment_ContextCanceled(t *testing.T) {
	testStore := newTestStore(t)
	defer func() { require.NoError(t, testStore.Close()) }()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := testStore.IncrementWithContext(ctx, "n", 1, time.Minute)
	require.ErrorIs(t, err, context.Canceled)
}

func Test_Valkey_Increment_ContextDeadline(t *testing.T) {
	testStore := newTestStore(t)
	defer func() { require.NoError(t, testStore.Close()) }()
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	_, _, err := testStore.IncrementWithContext(ctx, "n", 1, time.Minute)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Zero(t, rawExists(t, testStore.Conn(), "n"), "nothing is stored")
}

func Test_Valkey_Increment_Closed(t *testing.T) {
	testStore := newTestStore(t)
	require.NoError(t, testStore.Close())
	_, _, err := testStore.IncrementWithContext(context.Background(), "n", 1, time.Minute)
	require.ErrorIs(t, err, ErrClosed)
}

// Increments from several clients, as several application instances hold, are never lost: each caller
// sees a distinct count, and the counter ends at their total.
func Test_Valkey_Increment_ConcurrentClients(t *testing.T) {
	const clients, workers, perWorker = 3, 16, 25
	cfg := newConfigFromContainer(t)
	stores := make([]*Storage, clients)
	for i := range stores {
		store := New(cfg)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		stores[i] = store
	}

	total := clients * workers * perWorker
	seen := make([]bool, total+1)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, store := range stores {
		for range workers {
			wg.Go(func() {
				for range perWorker {
					count, _, err := store.IncrementWithContext(context.Background(), "shared", 1, time.Minute)
					if err != nil || count < 1 || count > int64(total) {
						t.Errorf("increment: count %d, err %v", count, err)
						return
					}
					mu.Lock()
					if seen[count] {
						t.Errorf("count %d returned twice", count)
					}
					seen[count] = true
					mu.Unlock()
				}
			})
		}
	}
	wg.Wait()
	require.Equal(t, strconv.Itoa(total), rawGet(t, stores[0].Conn(), "shared"))
}

func Benchmark_Valkey_Increment(b *testing.B) {
	testStore := newTestStore(b)
	defer func() { require.NoError(b, testStore.Close()) }()
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()

	var err error
	for b.Loop() {
		_, _, err = testStore.IncrementWithContext(ctx, "n", 1, time.Minute)
	}

	require.NoError(b, err)
}

// A credit takes a hit only from a counter with at most exp left, so one that arrives late misses the next window.
func Test_Valkey_Increment_Credit(t *testing.T) {
	testStore := newTestStore(t)
	defer func() { require.NoError(t, testStore.Close()) }()
	ctx := context.Background()

	_, ttl, err := testStore.IncrementWithContext(ctx, "c", 1, time.Minute)
	require.NoError(t, err)
	count, left, err := testStore.IncrementWithContext(ctx, "c", -1, time.Second)
	require.NoError(t, err)
	require.Equal(t, int64(1), count, "a counter with more than exp left keeps its count")
	require.LessOrEqual(t, left, ttl)
	count, _, err = testStore.IncrementWithContext(ctx, "c", -2, time.Minute)
	require.NoError(t, err)
	require.Equal(t, int64(1), count, "a credit never takes the count below 0")
	count, _, err = testStore.IncrementWithContext(ctx, "c", -1, ttl)
	require.NoError(t, err)
	require.Zero(t, count, "the ttl the counter reported bounds it")

	rawSet(t, testStore.Conn(), "big", "9223372036854775806", time.Minute)
	count, _, err = testStore.IncrementWithContext(ctx, "big", -math.MaxInt64, time.Hour)
	require.NoError(t, err)
	require.Equal(t, int64(9223372036854775806), count, "the floor is exact beyond 2^53")
	count, _, err = testStore.IncrementWithContext(ctx, "big", -9223372036854775806, time.Hour)
	require.NoError(t, err)
	require.Zero(t, count)

	const exp = 10*time.Second + 500*time.Microsecond
	_, _, err = testStore.IncrementWithContext(ctx, "r", 1, exp)
	require.NoError(t, err)
	count, _, err = testStore.IncrementWithContext(ctx, "r", -1, exp)
	require.NoError(t, err)
	require.Zero(t, count, "a sub-millisecond bound rounds up to the PTTL it is compared with")
}

// After SCRIPT FLUSH, as after a failover, the EVAL runs the script once and caches it again. The digest
// comes from SCRIPT LOAD: hashing it here would panic under GODEBUG=fips140=only.
func Test_Valkey_Increment_ScriptFlush(t *testing.T) {
	testStore := newTestStore(t)
	defer func() { require.NoError(t, testStore.Close()) }()
	ctx := context.Background()
	db := testStore.Conn()
	sha, err := db.Do(ctx, db.B().ScriptLoad().Script(incrementLua).Build()).ToString()
	require.NoError(t, err)

	for _, tc := range []struct {
		delta, want int64
	}{{delta: 2, want: 2}, {delta: -1, want: 1}} {
		require.NoError(t, db.Do(ctx, db.B().ScriptFlush().Build()).Error())
		loaded, err := db.Do(ctx, db.B().ScriptExists().Sha1(sha).Build()).AsIntSlice()
		require.NoError(t, err)
		require.Equal(t, []int64{0}, loaded, "the server has no copy of the script")

		count, _, err := testStore.IncrementWithContext(ctx, "n", tc.delta, time.Minute)
		require.NoError(t, err)
		require.Equal(t, tc.want, count)
		require.Equal(t, strconv.FormatInt(tc.want, 10), rawGet(t, db, "n"), "the script ran once")

		loaded, err = db.Do(ctx, db.B().ScriptExists().Sha1(sha).Build()).AsIntSlice()
		require.NoError(t, err)
		require.Equal(t, []int64{1}, loaded, "EVAL cached the script")
	}
}

// A counter given its expiry outside this driver, beyond the longest Duration, reports the longest Duration
// rather than a negative one, and keeps its expiry.
func Test_Valkey_Increment_FarExpiry(t *testing.T) {
	testStore := newTestStore(t)
	defer func() { require.NoError(t, testStore.Close()) }()
	ctx := context.Background()
	db := testStore.Conn()
	const farMs = math.MaxInt64/int64(time.Millisecond) + 1000
	require.NoError(t, db.Do(ctx, db.B().Set().Key("far").Value("5").PxMilliseconds(farMs).Build()).Error())

	count, ttl, err := testStore.IncrementWithContext(ctx, "far", 1, time.Minute)
	require.NoError(t, err)
	require.Equal(t, int64(6), count)
	require.Equal(t, time.Duration(math.MaxInt64), ttl)
	count, ttl, err = testStore.IncrementWithContext(ctx, "far", -1, time.Minute)
	require.NoError(t, err)
	require.Equal(t, int64(6), count, "the counter has more than exp left")
	require.Equal(t, time.Duration(math.MaxInt64), ttl)
	pttl, err := db.Do(ctx, db.B().Pttl().Key("far").Build()).AsInt64()
	require.NoError(t, err)
	require.Greater(t, pttl, math.MaxInt64/int64(time.Millisecond), "the stored expiry is unchanged")
}

// The script needs EVAL, PTTL, GET, SET and INCRBY only: a user denied PEXPIRE, EVALSHA and SCRIPT counts,
// and a user denied SET leaves no counter behind.
func Test_Valkey_Increment_ACL(t *testing.T) {
	img := valkeyImage
	if imgFromEnv := os.Getenv(valkeyImageEnvVar); imgFromEnv != "" {
		img = imgFromEnv
	}
	ctr := testredis.Start(t, img, testredis.WithHostPort())
	addr := net.JoinHostPort(ctr.Host, strconv.Itoa(ctr.Port))
	admin := New(Config{InitAddress: []string{addr}})
	defer func() { require.NoError(t, admin.Close()) }()
	ctx := context.Background()
	db := admin.Conn()
	user := func(name string, rules ...string) *Storage {
		args := append([]string{"SETUSER", name, "on", ">pw", "~*", "+@all"}, rules...)
		require.NoError(t, db.Do(ctx, db.B().Arbitrary("ACL").Args(args...).Build()).Error())
		store := New(Config{InitAddress: []string{addr}, Username: name, Password: "pw"})
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		return store
	}

	store := user("counter", "-pexpire", "-evalsha", "-script")
	count, ttl, err := store.IncrementWithContext(ctx, "n", 1, time.Minute)
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	require.Equal(t, time.Minute, ttl)
	require.Positive(t, rawPTTL(t, db, "n"), "the counter has its expiry")
	count, _, err = store.IncrementWithContext(ctx, "n", -1, time.Minute)
	require.NoError(t, err)
	require.Zero(t, count)

	_, _, err = user("noset", "-set").IncrementWithContext(ctx, "m", 1, time.Minute)
	require.ErrorContains(t, err, "no permissions")
	require.Zero(t, rawExists(t, db, "m"), "a refused SET leaves no counter")
}

// The package loads and counts under GODEBUG=fips140=only, where client-side SHA-1 panics: this runs
// Test_Valkey_Increment again in a child process in that mode.
func Test_Valkey_Increment_FIPS140Only(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^Test_Valkey_Increment$", "-test.v") //nolint:gosec // the test binary itself
	cmd.Env = append(os.Environ(), "GODEBUG=fips140=only")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.Contains(t, string(out), "--- PASS: Test_Valkey_Increment ", "the child ran the test")
}

// lostReplyProxy forwards a client's connections to the server at addr. Once armed, it closes the
// connection that carries the next script call instead of passing on that call's reply, so the server
// has run the script and the client never hears back. It follows RESP frames and matches replies to
// requests in order, so neither split nor coalesced reads can make it miss the call or its reply.
type lostReplyProxy struct {
	ln      net.Listener
	addr    string
	armed   atomic.Bool
	dropped atomic.Bool
}

func newLostReplyProxy(t *testing.T, addr string) *lostReplyProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &lostReplyProxy{ln: ln, addr: addr}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		require.NoError(t, ln.Close())
		wg.Wait()
	})
	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() { p.serve(conn) })
		}
	})
	return p
}

// proxyReadSize is how much the proxy reads at a time.
var proxyReadSize = 64 << 10

func (p *lostReplyProxy) serve(client net.Conn) {
	defer client.Close() //nolint:errcheck // closing a proxied connection
	server, err := net.Dial("tcp", p.addr)
	if err != nil {
		return
	}
	defer server.Close() //nolint:errcheck // closing a proxied connection

	// One entry per request, in order: whether it is a script call sent while armed.
	var mu sync.Mutex
	var pending []bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer server.Close() //nolint:errcheck // ends the reply loop below
		var buf []byte
		chunk := make([]byte, proxyReadSize)
		for {
			n, err := client.Read(chunk)
			buf = append(buf, chunk[:n]...)
			// Recorded before the request's last bytes reach the server, so its reply cannot come first.
			for end, ok := respFrameEnd(buf, 0); ok; end, ok = respFrameEnd(buf, 0) {
				name := respCommandName(buf[:end])
				mu.Lock()
				pending = append(pending, p.armed.Load() && (name == "EVAL" || name == "EVALSHA"))
				mu.Unlock()
				buf = buf[end:]
			}
			if n > 0 {
				if _, err := server.Write(chunk[:n]); err != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	var buf []byte
	chunk := make([]byte, proxyReadSize)
replies:
	for {
		n, err := server.Read(chunk)
		buf = append(buf, chunk[:n]...)
		for end, ok := respFrameEnd(buf, 0); ok; end, ok = respFrameEnd(buf, 0) {
			if buf[0] != '>' { // a push frame answers no request
				mu.Lock()
				script := len(pending) > 0 && pending[0]
				if len(pending) > 0 {
					pending = pending[1:]
				}
				mu.Unlock()
				if script && p.armed.CompareAndSwap(true, false) {
					p.dropped.Store(true)
					client.Close() //nolint:errcheck,gosec // ends the request loop above
					<-done
					return
				}
			}
			if _, err := client.Write(buf[:end]); err != nil {
				break replies
			}
			buf = buf[end:]
		}
		if err != nil {
			break
		}
	}
	client.Close() //nolint:errcheck,gosec // ends the request loop above
	<-done
}

// respFrameEnd returns where the RESP2 or RESP3 frame that starts at b[i] ends, and false while b holds
// only part of it. An attribute and the reply it annotates count as one frame.
func respFrameEnd(b []byte, i int) (int, bool) {
	if i >= len(b) {
		return 0, false
	}
	line := bytes.Index(b[i:], []byte("\r\n"))
	if line < 0 {
		return 0, false
	}
	next := i + line + 2
	switch b[i] {
	case '$', '!', '=': // blob string, blob error, verbatim string: a length, then that many bytes
		n, err := strconv.Atoi(string(b[i+1 : i+line]))
		if err != nil || n < 0 { // a RESP2 null has no body
			return next, err == nil
		}
		if len(b) < next+n+2 {
			return 0, false
		}
		return next + n + 2, true
	case '*', '~', '>', '%', '|': // array, set, push, map, attribute: a count, then that many frames
		n, err := strconv.Atoi(string(b[i+1 : i+line]))
		if err != nil {
			return 0, false
		}
		if b[i] == '%' || b[i] == '|' {
			n *= 2
		}
		for range max(n, 0) {
			var ok bool
			if next, ok = respFrameEnd(b, next); !ok {
				return 0, false
			}
		}
		if b[i] == '|' {
			return respFrameEnd(b, next)
		}
		return next, true
	default: // simple string, error, integer, null, boolean, double, big number: one line
		return next, true
	}
}

// respCommandName returns the upper-cased name of a request frame, such as "EVALSHA".
func respCommandName(frame []byte) string {
	parts := bytes.SplitN(frame, []byte("\r\n"), 4)
	if frame[0] != '*' || len(parts) < 3 {
		return ""
	}
	return strings.ToUpper(string(parts[2]))
}

// A reply lost after the server ran the script is the caller's error, and the script ran once: the client
// sends it once, so a lost reply never gives back or counts a second hit. DisableRetry does not change that.
func Test_Valkey_Increment_LostReply(t *testing.T) {
	img := valkeyImage
	if imgFromEnv := os.Getenv(valkeyImageEnvVar); imgFromEnv != "" {
		img = imgFromEnv
	}
	ctr := testredis.Start(t, img, testredis.WithHostPort())
	direct := New(Config{URL: ctr.URL})
	defer func() { require.NoError(t, direct.Close()) }()

	for _, tc := range []struct {
		name         string
		delta        int64
		want         string
		disableRetry bool
	}{
		{name: "a credit", delta: -1, want: "2"},
		{name: "a hit", delta: 1, want: "4"},
		{name: "a credit with DisableRetry", delta: -1, want: "2", disableRetry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := newLostReplyProxy(t, net.JoinHostPort(ctr.Host, strconv.Itoa(ctr.Port)))
			store := New(Config{InitAddress: []string{proxy.ln.Addr().String()}, DisableRetry: tc.disableRetry})
			defer func() { require.NoError(t, store.Close()) }()
			ctx := context.Background()
			key := "lost:" + tc.name

			count, _, err := store.IncrementWithContext(ctx, key, 3, time.Minute)
			require.NoError(t, err)
			require.Equal(t, int64(3), count)

			proxy.armed.Store(true)
			_, _, err = store.IncrementWithContext(ctx, key, tc.delta, time.Minute)
			require.Error(t, err, "the lost reply is the caller's error")
			require.True(t, proxy.dropped.Load(), "the proxy dropped the script's reply")
			require.Equal(t, tc.want, rawGet(t, direct.Conn(), key), "the script ran once")

			count, _, err = store.IncrementWithContext(ctx, key, 1, time.Minute)
			require.NoError(t, err, "the store reconnects")
			want, err := strconv.ParseInt(tc.want, 10, 64)
			require.NoError(t, err)
			require.Equal(t, want+1, count)
		})
	}
}

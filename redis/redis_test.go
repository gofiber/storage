package redis

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"testing"
	"time"

	testredis "github.com/gofiber/storage/testhelpers/redis"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

const (
	// redisImage is the default image used for running Redis in tests.
	redisImage       = "public.ecr.aws/docker/library/redis:7"
	redisImageEnvVar = "TEST_REDIS_IMAGE"
)

// newConfigFromContainer creates a Redis configuration using Testcontainers.
// It configures the container based on the provided options and returns a Config
// that can be used to connect to the container.
// The container is cleaned up when the test completes.
func newConfigFromContainer(t testing.TB, opts ...testredis.Option) Config {
	t.Helper()

	img := redisImage
	if imgFromEnv := os.Getenv(redisImageEnvVar); imgFromEnv != "" {
		img = imgFromEnv
	}

	redisCtr := testredis.Start(t, img, opts...)

	cfg := Config{
		Reset:     true,
		TLSConfig: redisCtr.TLSConfig,
		Host:      redisCtr.Host,
		Port:      redisCtr.Port,
		Addrs:     redisCtr.Addrs,
		URL:       redisCtr.URL,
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

func Test_Redis_Set(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)
}

func Test_Redis_NewWithContext(t *testing.T) {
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

func Test_Redis_SetWithContext(t *testing.T) {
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

func Test_Redis_Set_Override(t *testing.T) {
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

	keys, err := testStore.Keys()
	require.NoError(t, err)
	require.Len(t, keys, 1)
}

func Test_Redis_Get(t *testing.T) {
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

	keys, err := testStore.Keys()
	require.NoError(t, err)
	require.Len(t, keys, 1)
}

func Test_Redis_GetWithContext(t *testing.T) {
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

func Test_Redis_Expiration(t *testing.T) {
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

	keys, err := testStore.Keys()
	require.NoError(t, err)
	require.Nil(t, keys)
}

func Test_Redis_Get_NotExist(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	result, err := testStore.Get("notexist")
	require.NoError(t, err)
	require.Zero(t, len(result))
}

func Test_Redis_Delete(t *testing.T) {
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

	keys, err := testStore.Keys()
	require.NoError(t, err)
	require.Nil(t, keys)
}

func Test_Redis_DeleteWithContext(t *testing.T) {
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

func Test_Redis_Reset(t *testing.T) {
	val := []byte("doe")

	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set("john1", val, 0)
	require.NoError(t, err)

	err = testStore.Set("john2", val, 0)
	require.NoError(t, err)

	keys, err := testStore.Keys()
	require.NoError(t, err)
	require.Len(t, keys, 2)

	err = testStore.Reset()
	require.NoError(t, err)

	result, err := testStore.Get("john1")
	require.NoError(t, err)
	require.Zero(t, len(result))

	result, err = testStore.Get("john2")
	require.NoError(t, err)
	require.Zero(t, len(result))

	keys, err = testStore.Keys()
	require.NoError(t, err)
	require.Nil(t, keys)
}

func Test_Redis_ResetWithContext(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	val := []byte("doe")

	err := testStore.Set("john1", val, 0)
	require.NoError(t, err)

	err = testStore.Set("john2", val, 0)
	require.NoError(t, err)

	keys, err := testStore.Keys()
	require.NoError(t, err)
	require.Len(t, keys, 2)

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

func Test_Redis_Close(t *testing.T) {
	testStore := newTestStore(t)
	require.NoError(t, testStore.Close())

	require.NotPanics(t, func() {
		require.NoError(t, testStore.Close())
	})
}

func Test_Redis_Close_DoesNotCloseBorrowedClient(t *testing.T) {
	owner := newTestStore(t)
	defer owner.Close() //nolint:errcheck // best effort cleanup

	borrowed := NewFromConnection(owner.Conn())
	require.NoError(t, borrowed.Close())

	// The client belongs to owner, so it must still work after borrowed was closed.
	require.NoError(t, owner.Set("john", []byte("doe"), 0))
	val, err := owner.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), val)

	// borrowed itself is closed: leaving the client open is not leaving the storage usable.
	_, err = borrowed.Get("john")
	require.ErrorIs(t, err, ErrClosed)
	require.ErrorIs(t, borrowed.Set("jane", []byte("doe"), 0), ErrClosed)
	require.ErrorIs(t, borrowed.Delete("john"), ErrClosed)
	require.ErrorIs(t, borrowed.Reset(), ErrClosed)
	_, err = borrowed.Keys()
	require.ErrorIs(t, err, ErrClosed)
}

func Test_Redis_Conn(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	require.True(t, testStore.Conn() != nil)
}

func Test_Redis_Initialize_WithHostPort(t *testing.T) {
	var (
		key = "clark"
		val = []byte("kent")
	)

	testStore := newTestStore(t, testredis.WithHostPort())
	defer testStore.Close()

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	result, err := testStore.Get(key)
	require.NoError(t, err)
	require.Equal(t, val, result)

	err = testStore.Delete(key)
	require.NoError(t, err)
}

func Test_Redis_Initialize_WithURL_TLS_Verify(t *testing.T) {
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

		keys, err := testStore.Keys()
		require.NoError(t, err)
		require.Nil(t, keys)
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

func Test_Redis_Universal_Addrs(t *testing.T) {
	// This should failover and create a Single Node connection.
	testStoreUniversal := newTestStore(t, testredis.WithAddress())
	defer testStoreUniversal.Close()
	var (
		key = "bruce"
		val = []byte("wayne")
	)

	err := testStoreUniversal.Set(key, val, 0)
	require.NoError(t, err)

	result, err := testStoreUniversal.Get(key)
	require.NoError(t, err)
	require.Equal(t, val, result)

	err = testStoreUniversal.Delete(key)
	require.NoError(t, err)

	keys, err := testStoreUniversal.Keys()
	require.NoError(t, err)
	require.Nil(t, keys)
}

func Test_Redis_Universal_With_URL_Undefined(t *testing.T) {
	// This should failover to creating a regular *redis.Client
	// The URL should get ignored since it's empty
	// the withURL option goes last to include it in the config
	testStoreUniversal := newTestStore(t, testredis.WithAddress(), testredis.WithURL(false))
	defer testStoreUniversal.Close()
	var (
		key = "bruce"
		val = []byte("wayne")
	)

	err := testStoreUniversal.Set(key, val, 0)
	require.NoError(t, err)

	result, err := testStoreUniversal.Get(key)
	require.NoError(t, err)
	require.Equal(t, val, result)

	err = testStoreUniversal.Delete(key)
	require.NoError(t, err)

	keys, err := testStoreUniversal.Keys()
	require.NoError(t, err)
	require.Nil(t, keys)
}

func Test_Redis_Universal_With_URL_Defined(t *testing.T) {
	// This should failover to creating a regular *redis.Client
	// The Addrs field should get ignored since URL is defined
	testStoreUniversal := newTestStore(t, testredis.WithAddress(), testredis.WithURL(true))
	defer testStoreUniversal.Close()

	var (
		key = "bruce"
		val = []byte("wayne")
	)

	err := testStoreUniversal.Set(key, val, 0)
	require.NoError(t, err)

	result, err := testStoreUniversal.Get(key)
	require.NoError(t, err)
	require.Equal(t, val, result)

	err = testStoreUniversal.Delete(key)
	require.NoError(t, err)

	keys, err := testStoreUniversal.Keys()
	require.NoError(t, err)
	require.Nil(t, keys)
}

func Test_Redis_Universal_With_HostPort(t *testing.T) {
	// This should failover to creating a regular *redis.Client
	// The Host and Port should get ignored since Addrs is defined
	testStoreUniversal := newTestStore(t, testredis.WithAddress(), testredis.WithHostPort(), testredis.WithURL(false))
	defer testStoreUniversal.Close()
	var (
		key = "bruce"
		val = []byte("wayne")
	)

	err := testStoreUniversal.Set(key, val, 0)
	require.NoError(t, err)

	result, err := testStoreUniversal.Get(key)
	require.NoError(t, err)
	require.Equal(t, val, result)

	err = testStoreUniversal.Delete(key)
	require.NoError(t, err)

	keys, err := testStoreUniversal.Keys()
	require.NoError(t, err)
	require.Nil(t, keys)
}

func Test_Redis_Universal_With_HostPort_And_URL(t *testing.T) {
	// This should failover to creating a regular *redis.Client
	// The Host and Port should get ignored since Addrs is defined
	testStoreUniversal := newTestStore(t, testredis.WithAddress(), testredis.WithHostPort(), testredis.WithURL(true))
	defer testStoreUniversal.Close()

	var (
		key = "bruce"
		val = []byte("wayne")
	)

	err := testStoreUniversal.Set(key, val, 0)
	require.NoError(t, err)

	result, err := testStoreUniversal.Get(key)
	require.NoError(t, err)
	require.Equal(t, val, result)

	err = testStoreUniversal.Delete(key)
	require.NoError(t, err)

	keys, err := testStoreUniversal.Keys()
	require.NoError(t, err)
	require.Nil(t, keys)
}

func Test_Redis_Cluster(t *testing.T) {
	t.Skip("TODO: Replace with containerized cluster when testcontainers-go Redis module supports clustering")

	testStoreUniversal := New(Config{
		Addrs: []string{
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

	err := testStoreUniversal.Set(key, val, 0)
	require.NoError(t, err)

	result, err := testStoreUniversal.Get(key)
	require.NoError(t, err)
	require.Equal(t, val, result)

	err = testStoreUniversal.Delete(key)
	require.NoError(t, err)

	keys, err := testStoreUniversal.Keys()
	require.NoError(t, err)
	require.Nil(t, keys)

	require.Nil(t, testStoreUniversal.Close())
}

func Benchmark_Redis_Set(b *testing.B) {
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

func Benchmark_Redis_Get(b *testing.B) {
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

func Benchmark_Redis_SetAndDelete(b *testing.B) {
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

func Test_Redis_NewFromConnection(t *testing.T) {
	t.Parallel()

	connection := New(newConfigFromContainer(t))
	// Close on a storage built from an existing client is a no-op, so the client stays this test's to close.
	defer connection.Close() //nolint:errcheck // best effort cleanup

	testStore := NewFromConnection(connection.Conn())
	defer testStore.Close()

	err := testStore.Set("foo", []byte("bar"), 0)
	require.NoError(t, err, "failed to set key in Redis storage")

	val, err := testStore.Get("foo")
	require.NoError(t, err, "failed to get key from Redis storage")
	require.Equal(t, []byte("bar"), val, "value mismatch in Redis storage")

	err = testStore.Delete("foo")
	require.NoError(t, err, "failed to delete key in Redis storage")

	val, err = testStore.Get("foo")
	require.NoError(t, err)
	require.Nil(t, val, "expected value to be nil after deletion")
}

func Test_Redis_NewFromConnectionWithContext(t *testing.T) {
	t.Parallel()

	connection := newTestStore(t)
	defer connection.Close() //nolint:errcheck // best effort cleanup

	// Reset must flush entries already on the server.
	require.NoError(t, connection.Set("stale", []byte("value"), 0))

	testStore := NewFromConnectionWithContext(context.Background(), connection.Conn(), Config{Reset: true})
	defer testStore.Close()

	val, err := testStore.Get("stale")
	require.NoError(t, err)
	require.Nil(t, val)

	require.NoError(t, testStore.Set("foo", []byte("bar"), 0))
	val, err = testStore.Get("foo")
	require.NoError(t, err)
	require.Equal(t, []byte("bar"), val)

	// A reset under an already cancelled context must fail construction, not skip the flush.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.Panics(t, func() {
		NewFromConnectionWithContext(ctx, connection.Conn(), Config{Reset: true})
	})
}

func Test_Redis_NewFromConnection_Nil(t *testing.T) {
	t.Parallel()

	require.Panics(t, func() {
		NewFromConnection(nil)
	})
}

func Test_Redis_SkipConnectionCheck(t *testing.T) {
	// 127.0.0.1:1 is guaranteed closed, so New would panic on the PING if the check were not skipped.
	cfg := Config{
		Host:                "127.0.0.1",
		Port:                1,
		SkipConnectionCheck: true,
	}

	var testStore *Storage
	require.NotPanics(t, func() {
		testStore = New(cfg)
	}, "New must not panic when the connection check is skipped")

	require.NotNil(t, testStore)
	defer testStore.Close() //nolint:errcheck // the server is unreachable

	// The connection error is reported by the first operation instead.
	_, err := testStore.Get("foo")
	require.Error(t, err, "an unreachable server must fail on use")
}

func Test_Redis_SkipConnectionCheck_WithReset(t *testing.T) {
	// Reset asks New to flush, which cannot reach a closed port either, and must not panic.
	cfg := Config{
		Host:                "127.0.0.1",
		Port:                1,
		Reset:               true,
		SkipConnectionCheck: true,
	}

	var testStore *Storage
	require.NotPanics(t, func() {
		testStore = New(cfg)
	}, "New must not panic when the connection check is skipped")

	require.NotNil(t, testStore)
	defer testStore.Close() //nolint:errcheck // the server is unreachable

	require.NotNil(t, testStore.Conn())
}

func Test_Redis_New_InvalidURL_Panics(t *testing.T) {
	t.Parallel()

	require.Panics(t, func() {
		New(Config{URL: "not-a-redis-url://nowhere"})
	})
}

func Test_Redis_New_URL_DefaultsTLSFromScheme(t *testing.T) {
	t.Parallel()

	// A rediss:// URL carries TLS settings the config did not supply; they must reach the client.
	var store *Storage
	require.NotPanics(t, func() {
		store = New(Config{
			URL:                 "rediss://user:secret@127.0.0.1:1/3",
			SkipConnectionCheck: true,
		})
	})
	defer store.Close() //nolint:errcheck // the server is unreachable

	client, ok := store.Conn().(*goredis.Client)
	require.True(t, ok)

	opts := client.Options()
	require.NotNil(t, opts.TLSConfig)
	require.Equal(t, "127.0.0.1:1", opts.Addr)
	require.Equal(t, "user", opts.Username)
	require.Equal(t, "secret", opts.Password)
	require.Equal(t, 3, opts.DB)
}

func Test_Redis_New_ConnectionCheckFailure_Panics(t *testing.T) {
	t.Parallel()

	// Nothing listens on port 1, so the PING must fail construction instead of returning a broken storage.
	require.Panics(t, func() {
		New(Config{Host: "127.0.0.1", Port: 1})
	})
}

func Test_Redis_New_ResetFailure_Panics(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	addr := newConfigFromContainer(t, testredis.WithAddress()).Addrs[0]

	// A user that may run everything but FLUSHDB: its connection check passes, its reset is refused.
	admin := goredis.NewClient(&goredis.Options{Addr: addr})
	defer admin.Close() //nolint:errcheck // best effort cleanup
	require.NoError(t, admin.Do(ctx, "ACL", "SETUSER", "limited", "on", ">secret", "~*", "+@all", "-flushdb").Err())

	// The wording of the refusal differs between servers, so ask the server for it.
	limited := goredis.NewClient(&goredis.Options{Addr: addr, Username: "limited", Password: "secret"})
	defer limited.Close() //nolint:errcheck // best effort cleanup
	refusal := limited.FlushDB(ctx).Err()
	require.ErrorContains(t, refusal, "NOPERM")

	// A requested reset that fails must not be swallowed, nor its error replaced.
	require.PanicsWithError(t, refusal.Error(), func() {
		New(Config{Addrs: []string{addr}, Username: "limited", Password: "secret", Reset: true})
	})
}

func Test_Redis_NewFromConnection_TypedNil_Panics(t *testing.T) {
	t.Parallel()

	var client *goredis.Client
	require.PanicsWithValue(t, "redis: nil client", func() {
		NewFromConnection(client)
	})
}

func Test_Redis_EmptyKeyAndValue(t *testing.T) {
	t.Parallel()

	testStore := newTestStore(t)
	defer testStore.Close()

	// Empty keys are ignored by every operation.
	val, err := testStore.Get("")
	require.NoError(t, err)
	require.Nil(t, val)

	require.NoError(t, testStore.Set("", []byte("doe"), 0))
	require.NoError(t, testStore.Delete(""))

	// An empty value is not stored either.
	require.NoError(t, testStore.Set("john", nil, 0))
	require.NoError(t, testStore.Set("john", []byte{}, 0))

	keys, err := testStore.Keys()
	require.NoError(t, err)
	require.Nil(t, keys)

	val, err = testStore.Get("john")
	require.NoError(t, err)
	require.Nil(t, val)
}

func Test_Redis_Set_NegativeExpirationClearsTTL(t *testing.T) {
	t.Parallel()

	testStore := newTestStore(t)
	defer testStore.Close()

	ctx := context.Background()

	require.NoError(t, testStore.Set("john", []byte("doe"), time.Hour))
	ttl, err := testStore.Conn().TTL(ctx, "john").Result()
	require.NoError(t, err)
	require.Greater(t, ttl, time.Duration(0))

	// A negative expiration means no expiry; it must not keep the previous TTL (go-redis KeepTTL).
	require.NoError(t, testStore.Set("john", []byte("smith"), -time.Second))
	ttl, err = testStore.Conn().TTL(ctx, "john").Result()
	require.NoError(t, err)
	require.Equal(t, time.Duration(-1), ttl, "key must have no expiry")

	val, err := testStore.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("smith"), val)
}

func Test_Redis_Operations_ClientClosedUnderneath(t *testing.T) {
	t.Parallel()

	owner := newTestStore(t)
	require.NoError(t, owner.Set("john", []byte("doe"), 0))

	// A borrowed storage is not marked closed when the client dies under it, so the
	// underlying client's errors must surface from every operation.
	borrowed := NewFromConnection(owner.Conn())
	require.NoError(t, owner.Conn().Close())

	keys, err := borrowed.Keys()
	require.ErrorIs(t, err, goredis.ErrClosed)
	require.Nil(t, keys)

	_, err = borrowed.Get("john")
	require.ErrorIs(t, err, goredis.ErrClosed)
	require.ErrorIs(t, borrowed.Set("john", []byte("doe"), 0), goredis.ErrClosed)
	require.ErrorIs(t, borrowed.Delete("john"), goredis.ErrClosed)
	require.ErrorIs(t, borrowed.Reset(), goredis.ErrClosed)

	// Closing the owner reports the already-closed client but still latches the storage.
	require.ErrorIs(t, owner.Close(), goredis.ErrClosed)
	_, err = owner.Get("john")
	require.ErrorIs(t, err, ErrClosed)
}

func Test_Redis_Cluster_FansOutToEveryMaster(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	addrs := []string{
		newConfigFromContainer(t, testredis.WithAddress()).Addrs[0],
		newConfigFromContainer(t, testredis.WithAddress()).Addrs[0],
	}

	// ClusterSlots lets standalone servers stand in for a cluster: two masters splitting the slots.
	cluster := goredis.NewClusterClient(&goredis.ClusterOptions{
		ClusterSlots: func(context.Context) ([]goredis.ClusterSlot, error) {
			return []goredis.ClusterSlot{
				{Start: 0, End: 8191, Nodes: []goredis.ClusterNode{{Addr: addrs[0]}}},
				{Start: 8192, End: 16383, Nodes: []goredis.ClusterNode{{Addr: addrs[1]}}},
			}, nil
		},
	})
	defer cluster.Close() //nolint:errcheck // best effort cleanup

	// Each master is also read directly, so a command that reached only one of them shows.
	nodes := make([]*goredis.Client, 0, len(addrs))
	for _, addr := range addrs {
		node := goredis.NewClient(&goredis.Options{Addr: addr})
		t.Cleanup(func() { _ = node.Close() })
		nodes = append(nodes, node)
	}
	dbSize := func(node *goredis.Client) int64 {
		t.Helper()
		size, err := node.DBSize(ctx).Result()
		require.NoError(t, err)
		return size
	}

	// The reset on construction reaches both masters.
	for _, node := range nodes {
		require.NoError(t, node.Set(ctx, "stale", "value", 0).Err())
	}
	store := NewFromConnection(cluster, Config{Reset: true})
	for _, node := range nodes {
		require.Zero(t, dbSize(node))
	}

	// Keys gathers every SCAN page from both masters, and the keys are spread over both.
	var want [][]byte
	for i := range 25 {
		key := fmt.Sprintf("key-%d", i)
		require.NoError(t, store.Set(key, []byte("value"), 0))
		want = append(want, []byte(key))
	}
	for _, node := range nodes {
		require.Positive(t, dbSize(node))
	}
	keys, err := store.Keys()
	require.NoError(t, err)
	require.ElementsMatch(t, want, keys)

	// An explicit reset reaches both masters too.
	require.NoError(t, store.Reset())
	for _, node := range nodes {
		require.Zero(t, dbSize(node))
	}
}

func Test_Redis_Cluster_UnreachableReturnsError(t *testing.T) {
	t.Parallel()

	store := New(Config{
		Addrs:               []string{"127.0.0.1:1"},
		IsClusterMode:       true,
		SkipConnectionCheck: true,
	})
	defer store.Close() //nolint:errcheck // the cluster is unreachable

	_, ok := store.Conn().(*goredis.ClusterClient)
	require.True(t, ok)

	// The topology cannot be loaded, so fanning out must report that instead of silently doing nothing.
	require.Error(t, store.Reset())

	keys, err := store.Keys()
	require.Error(t, err)
	require.Nil(t, keys)
}

func Test_Redis_Cluster_DatabaseIsNotIgnored(t *testing.T) {
	t.Parallel()

	addr := newConfigFromContainer(t, testredis.WithAddress()).Addrs[0]

	// A standalone server will do: the database is selected on connect, before the topology is asked for.
	for _, cfg := range []Config{
		{Addrs: []string{addr}, Database: 999, IsClusterMode: true},
		{Addrs: []string{addr, addr}, Database: 999},
		{URL: "redis://" + addr + "/999", IsClusterMode: true},
	} {
		cfg.SkipConnectionCheck = true

		store := New(cfg)

		_, ok := store.Conn().(*goredis.ClusterClient)
		require.True(t, ok)

		// The server has 16 databases: its refusal has to surface rather than the entry landing in database 0.
		require.ErrorContains(t, store.Set("john", []byte("doe"), 0), "DB index is out of range")
		require.NoError(t, store.Close())
	}
}

func Test_Redis_Increment(t *testing.T) {
	testStore := newTestStore(t)
	defer func() { require.NoError(t, testStore.Close()) }()
	ctx := context.Background()
	db := testStore.Conn()

	count, ttl, err := testStore.IncrementWithContext(ctx, "n", -1, time.Minute)
	require.NoError(t, err)
	require.Zero(t, count, "a negative delta starts no counter")
	require.Zero(t, ttl)
	require.Zero(t, db.Exists(ctx, "n").Val())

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
	require.Equal(t, "41", db.Get(ctx, "plain").Val())
	count, ttl, err = testStore.IncrementWithContext(ctx, "plain", 1, time.Minute)
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	require.Equal(t, time.Minute, ttl)

	require.NoError(t, testStore.Set("text", []byte("doe"), time.Minute))
	_, _, err = testStore.IncrementWithContext(ctx, "text", 1, time.Minute)
	require.ErrorContains(t, err, "not an integer", "a live value that is no integer is Redis's error")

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
func Test_Redis_Increment_LargeValues(t *testing.T) {
	testStore := newTestStore(t)
	defer func() { require.NoError(t, testStore.Close()) }()
	ctx := context.Background()

	const big = int64(1<<53 + 1)
	count, _, err := testStore.IncrementWithContext(ctx, "delta", big, time.Minute)
	require.NoError(t, err)
	require.Equal(t, big, count)
	require.Equal(t, "9007199254740993", testStore.Conn().Get(ctx, "delta").Val())

	require.NoError(t, testStore.Conn().Set(ctx, "count", "9007199254740992", time.Minute).Err())
	count, _, err = testStore.IncrementWithContext(ctx, "count", 1, time.Minute)
	require.NoError(t, err)
	require.Equal(t, big, count)
}

// Overflow in either direction is Redis's error and leaves the count and its deadline as they were; sums that
// land exactly on a bound are fine.
func Test_Redis_Increment_Overflow(t *testing.T) {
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
		require.NoError(t, db.Set(ctx, tc.key, tc.start, time.Minute).Err())
		_, _, err := testStore.IncrementWithContext(ctx, tc.key, tc.delta, time.Hour)
		require.ErrorContains(t, err, "overflow", tc.key)
		require.Equal(t, tc.start, db.Get(ctx, tc.key).Val(), "%s: the count is unchanged", tc.key)
		pttl := db.PTTL(ctx, tc.key).Val()
		require.Positive(t, pttl)
		require.LessOrEqual(t, pttl, time.Minute, "%s: the deadline is unchanged", tc.key)
	}

	require.NoError(t, db.Set(ctx, "nearmax", "9223372036854775806", time.Minute).Err())
	count, _, err := testStore.IncrementWithContext(ctx, "nearmax", 1, time.Hour)
	require.NoError(t, err)
	require.Equal(t, int64(math.MaxInt64), count)
	// A credit never takes a count below 0, so it leaves a negative one as it is.
	for _, start := range []string{"-9223372036854775808", "-1"} {
		require.NoError(t, db.Set(ctx, "neg", start, time.Minute).Err())
		count, _, err = testStore.IncrementWithContext(ctx, "neg", math.MinInt64, time.Hour)
		require.NoError(t, err)
		require.Equal(t, start, strconv.FormatInt(count, 10))
	}

	count, _, err = testStore.IncrementWithContext(ctx, "new", math.MaxInt64, time.Minute)
	require.NoError(t, err)
	require.Equal(t, int64(math.MaxInt64), count, "a new counter may start at MaxInt64")
}

// The longest expiry a Duration can hold neither overflows the milliseconds sent to Redis nor the TTL returned.
func Test_Redis_Increment_LongExpiry(t *testing.T) {
	testStore := newTestStore(t)
	defer func() { require.NoError(t, testStore.Close()) }()
	ctx := context.Background()

	count, ttl, err := testStore.IncrementWithContext(ctx, "c", 1, time.Duration(math.MaxInt64))
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	require.Equal(t, time.Duration(math.MaxInt64), ttl, "exp is rounded up past the longest Duration")
	// The raw reply: go-redis's PTTL returns a Duration, which the rounded-up expiry can overflow.
	pttl, err := testStore.Conn().Do(ctx, "PTTL", "c").Int64()
	require.NoError(t, err)
	require.Positive(t, pttl)
}

func Test_Redis_Increment_Expires(t *testing.T) {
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

	for exp, want := range map[time.Duration]time.Duration{
		1:                      time.Millisecond, // PX 0 would be an error
		500 * time.Microsecond: time.Millisecond,
		time.Millisecond:       time.Millisecond,
		time.Millisecond + 1:   2 * time.Millisecond,
	} {
		count, ttl, err = testStore.IncrementWithContext(ctx, "round:"+exp.String(), 1, exp)
		require.NoError(t, err)
		require.Equal(t, int64(1), count)
		require.Equal(t, want, ttl, "%s rounds up to whole milliseconds", exp)
	}
}

func Test_Redis_Increment_ContextCanceled(t *testing.T) {
	testStore := newTestStore(t)
	defer func() { require.NoError(t, testStore.Close()) }()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := testStore.IncrementWithContext(ctx, "n", 1, time.Minute)
	require.ErrorIs(t, err, context.Canceled)
}

func Test_Redis_Increment_ContextDeadline(t *testing.T) {
	testStore := newTestStore(t)
	defer func() { require.NoError(t, testStore.Close()) }()
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	_, _, err := testStore.IncrementWithContext(ctx, "n", 1, time.Minute)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Zero(t, testStore.Conn().Exists(context.Background(), "n").Val(), "nothing is stored")
}

func Test_Redis_Increment_Closed(t *testing.T) {
	testStore := newTestStore(t)
	require.NoError(t, testStore.Close())
	_, _, err := testStore.IncrementWithContext(context.Background(), "n", 1, time.Minute)
	require.ErrorIs(t, err, ErrClosed)
}

// Increments from several clients, as several application instances hold, are never lost: each caller
// sees a distinct count, and the counter ends at their total.
func Test_Redis_Increment_ConcurrentClients(t *testing.T) {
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
	require.Equal(t, fmt.Sprint(total), stores[0].Conn().Get(context.Background(), "shared").Val())
}

// Hits and credits from many goroutines cancel out exactly, and credits beyond the count stop at 0.
func Test_Redis_Increment_ConcurrentCredits(t *testing.T) {
	const workers, perWorker = 16, 25
	testStore := newTestStore(t)
	defer func() { require.NoError(t, testStore.Close()) }()
	ctx := context.Background()
	run := func(deltas ...int64) {
		var wg sync.WaitGroup
		for _, delta := range deltas {
			for range workers {
				wg.Go(func() {
					for range perWorker {
						if count, _, err := testStore.IncrementWithContext(ctx, "n", delta, time.Minute); err != nil || count < 0 {
							t.Errorf("delta %d: count %d, err %v", delta, count, err)
							return
						}
					}
				})
			}
		}
		wg.Wait()
	}

	// Seeded with every credit below, so none is refused.
	const seed = workers * perWorker
	_, _, err := testStore.IncrementWithContext(ctx, "n", seed, time.Minute)
	require.NoError(t, err)
	run(1, -1)
	require.Equal(t, strconv.Itoa(seed), testStore.Conn().Get(ctx, "n").Val())

	run(-1, -1) // twice as many credits as hits left
	require.Equal(t, "0", testStore.Conn().Get(ctx, "n").Val())
}

func Benchmark_Redis_Increment(b *testing.B) {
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
func Test_Redis_Increment_Credit(t *testing.T) {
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

	require.NoError(t, testStore.Conn().Set(ctx, "big", "9223372036854775806", time.Minute).Err())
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

// After SCRIPT FLUSH, as after a failover, the script still runs once per call, and EVAL caches it again. The
// digest comes from SCRIPT LOAD: hashing it here would panic under GODEBUG=fips140=only.
func Test_Redis_Increment_ScriptFlush(t *testing.T) {
	testStore := newTestStore(t)
	defer func() { require.NoError(t, testStore.Close()) }()
	ctx := context.Background()
	db := testStore.Conn()
	sha, err := db.ScriptLoad(ctx, incrementLua).Result()
	require.NoError(t, err)

	for _, tc := range []struct {
		delta, want int64
	}{{delta: 2, want: 2}, {delta: -1, want: 1}} {
		require.NoError(t, db.ScriptFlush(ctx).Err())
		loaded, err := db.ScriptExists(ctx, sha).Result()
		require.NoError(t, err)
		require.Equal(t, []bool{false}, loaded, "the server has no copy of the script")

		count, _, err := testStore.IncrementWithContext(ctx, "n", tc.delta, time.Minute)
		require.NoError(t, err)
		require.Equal(t, tc.want, count)
		require.Equal(t, strconv.FormatInt(tc.want, 10), db.Get(ctx, "n").Val(), "the script ran once")

		loaded, err = db.ScriptExists(ctx, sha).Result()
		require.NoError(t, err)
		require.Equal(t, []bool{true}, loaded, "EVAL cached the script")
	}
}

// A counter given its expiry outside this driver, beyond the longest Duration, reports the longest Duration
// rather than a negative one, and keeps its expiry.
func Test_Redis_Increment_FarExpiry(t *testing.T) {
	testStore := newTestStore(t)
	defer func() { require.NoError(t, testStore.Close()) }()
	ctx := context.Background()
	db := testStore.Conn()
	const longestMs = math.MaxInt64 / int64(time.Millisecond)
	require.NoError(t, db.Do(ctx, "SET", "far", "5", "PX", longestMs+time.Hour.Milliseconds()).Err())

	count, ttl, err := testStore.IncrementWithContext(ctx, "far", 1, time.Minute)
	require.NoError(t, err)
	require.Equal(t, int64(6), count)
	require.Equal(t, time.Duration(math.MaxInt64), ttl)
	count, ttl, err = testStore.IncrementWithContext(ctx, "far", -1, time.Minute)
	require.NoError(t, err)
	require.Equal(t, int64(6), count, "the counter has more than exp left")
	require.Equal(t, time.Duration(math.MaxInt64), ttl)
	pttl, err := db.Do(ctx, "PTTL", "far").Int64()
	require.NoError(t, err)
	require.Greater(t, pttl, longestMs, "the stored expiry is unchanged")
}

// The script needs EVAL, PTTL, GET, SET and INCRBY only, and a user denied SET leaves no counter behind.
func Test_Redis_Increment_ACL(t *testing.T) {
	ctx := context.Background()
	addr := newConfigFromContainer(t, testredis.WithAddress()).Addrs[0]
	admin := goredis.NewClient(&goredis.Options{Addr: addr})
	defer func() { require.NoError(t, admin.Close()) }()
	user := func(name string, rules ...any) *Storage {
		args := append([]any{"ACL", "SETUSER", name, "on", ">secret", "~counter:*", "-@all"}, rules...)
		require.NoError(t, admin.Do(ctx, args...).Err())
		// The connection check sends PING, which the user may not run.
		store := New(Config{Addrs: []string{addr}, Username: name, Password: "secret", SkipConnectionCheck: true})
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		return store
	}

	store := user("counter", "+eval", "+pttl", "+get", "+set", "+incrby")
	for _, tc := range []struct {
		delta, want int64
	}{{delta: 1, want: 1}, {delta: 2, want: 3}, {delta: -1, want: 2}} {
		count, _, err := store.IncrementWithContext(ctx, "counter:n", tc.delta, time.Minute)
		require.NoError(t, err)
		require.Equal(t, tc.want, count)
		require.Positive(t, admin.PTTL(ctx, "counter:n").Val(), "the counter has an expiry")
	}

	require.NoError(t, admin.Set(ctx, "counter:plain", "41", 0).Err())
	count, ttl, err := store.IncrementWithContext(ctx, "counter:plain", 1, time.Minute)
	require.NoError(t, err)
	require.Equal(t, int64(1), count, "a key without an expiry is replaced")
	require.Equal(t, time.Minute, ttl)
	require.Positive(t, admin.PTTL(ctx, "counter:plain").Val())

	_, _, err = user("noset", "+eval", "+pttl", "+get", "+incrby").IncrementWithContext(ctx, "counter:m", 1, time.Minute)
	require.ErrorContains(t, err, "no permissions")
	require.Zero(t, admin.Exists(ctx, "counter:m").Val(), "a refused SET leaves no counter")
}

// The package loads and counts under GODEBUG=fips140=only, where hashing the script on the client panics: this
// runs Test_Redis_Increment again in a child process in that mode.
func Test_Redis_Increment_FIPS140Only(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^Test_Redis_Increment$", "-test.v") //nolint:gosec // the test binary itself
	cmd.Env = append(os.Environ(), "GODEBUG=fips140=only")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.Contains(t, string(out), "--- PASS: Test_Redis_Increment ", "the child ran the test")
}

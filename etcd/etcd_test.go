package etcd

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/etcd"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// etcdImage is the default image used for running etcd in tests.
	etcdImage              = "gcr.io/etcd-development/etcd:v3.7.1"
	etcdImageEnvVar string = "TEST_ETCD_IMAGE"
)

func newTestStore(t testing.TB) *Storage {
	t.Helper()

	img := etcdImage
	if imgFromEnv := os.Getenv(etcdImageEnvVar); imgFromEnv != "" {
		img = imgFromEnv
	}

	ctx := context.Background()

	// create a 1-node cluster
	c, err := etcd.Run(ctx, img)

	// for benchmarks, we do not want to cleanup the container
	switch t.(type) {
	case *testing.B:
		// do not cleanup the container for benchmarks
	default:
		testcontainers.CleanupContainer(t, c)
	}

	require.NoError(t, err)

	hostPort, err := c.ClientEndpoint(ctx)
	require.NoError(t, err)

	return New(Config{
		Endpoints: []string{hostPort},
	})
}

func TestSetEtcd_ShouldReturnNoError(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)
}

func TestGetEtcd_ShouldReturnNil_WhenDocumentNotFound(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	val, err := testStore.Get("not_found_key")

	require.NoError(t, err)
	require.Zero(t, len(val))
}

func TestSetAndGet_GetShouldReturn_SettedValueWithoutError(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set("test", []byte("fiber_test_value"), 0)
	require.NoError(t, err)

	val, err := testStore.Get("test")

	require.NoError(t, err)
	require.Equal(t, val, []byte("fiber_test_value"))
}

func TestSetWithContext(t *testing.T) {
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

func TestSetAndGetWithContext(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	testStore := newTestStore(t)
	defer testStore.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	result, err := testStore.GetWithContext(ctx, key)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, result)
}

func TestSetAndGet_GetShouldReturnNil_WhenTTLExpired(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set("test", []byte("fiber_test_value"), 3*time.Second)
	require.NoError(t, err)

	time.Sleep(6 * time.Second)

	val, err := testStore.Get("test")

	require.NoError(t, err)
	require.Zero(t, len(val))
}

func TestSetAndDelete_DeleteShouldReturn_NoError(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set("test", []byte("fiber_test_value"), 0)
	require.NoError(t, err)

	err = testStore.Delete("test")
	require.NoError(t, err)

	_, err = testStore.Get("test")
	require.NoError(t, err)
}

func TestDeleteWithContext(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set("test", []byte("fiber_test_value"), 0)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err = testStore.DeleteWithContext(ctx, "test")
	require.ErrorIs(t, err, context.Canceled)

	val, err := testStore.Get("test")
	require.NoError(t, err)
	require.Equal(t, val, []byte("fiber_test_value"))
}

func TestSetAndReset_ResetShouldReturn_NoError(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set("test", []byte("fiber_test_value"), 0)
	require.NoError(t, err)

	err = testStore.Reset()
	require.NoError(t, err)

	_, err = testStore.Get("test")
	require.NoError(t, err)
}

func TestResetWithContext(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set("test", []byte("fiber_test_value"), 0)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err = testStore.ResetWithContext(ctx)
	require.ErrorIs(t, err, context.Canceled)

	val, err := testStore.Get("test")
	require.NoError(t, err)
	require.Equal(t, val, []byte("fiber_test_value"))
}

func TestClose_CloseShouldReturn_NoError(t *testing.T) {
	testStore := newTestStore(t)
	err := testStore.Close()
	require.NoError(t, err)
}

func TestGetConn_ReturnsNotNill(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	require.True(t, testStore.Conn() != nil)
}

//
// Benchmarking
//
// Please note that this is not thread-safe:
// Each benchmark reuses the same etcd store instance,
// setting and deleting keys between benchmarks.
// If you add more benchmarks, make sure to delete the key after the benchmark.

var (
	benchmarkStore *Storage
	benchmarkOnce  sync.Once
)

func getBenchmarkStore(b *testing.B) *Storage {
	benchmarkOnce.Do(func() {
		benchmarkStore = newTestStore(b)
	})

	return benchmarkStore
}

func Benchmark_Etcd_Set(b *testing.B) {
	key := "john1"
	testStore := getBenchmarkStore(b)

	b.ReportAllocs()
	b.ResetTimer()

	var err error
	for i := 0; i < b.N; i++ {
		err = testStore.Set(key, []byte("doe"), 0)
	}

	require.NoError(b, err)

	// Clean up the key after benchmark
	require.NoError(b, testStore.Delete(key))
}

func Benchmark_Etcd_Get(b *testing.B) {
	key := "john2"
	testStore := getBenchmarkStore(b)

	err := testStore.Set(key, []byte("doe"), 0)
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		_, err = testStore.Get(key)
	}

	require.NoError(b, err)

	// Clean up after benchmark
	require.NoError(b, testStore.Delete(key))
}

func Benchmark_Etcd_SetAndDelete(b *testing.B) {
	key := "john3"
	testStore := getBenchmarkStore(b)

	b.ReportAllocs()
	b.ResetTimer()

	var err error
	for i := 0; i < b.N; i++ {
		_ = testStore.Set(key, []byte("doe"), 0)
		err = testStore.Delete(key)
	}

	require.NoError(b, err)

	// Clean up after benchmark
	b.StopTimer()
	_ = testStore.Delete(key)
	b.StartTimer()
}

func Test_Etcd_TTLSeconds(t *testing.T) {
	tests := []struct {
		name     string
		exp      time.Duration
		expected int64
	}{
		{name: "sub second rounds up", exp: 500 * time.Millisecond, expected: 1},
		{name: "one nanosecond rounds up", exp: time.Nanosecond, expected: 1},
		{name: "whole seconds", exp: 90 * time.Second, expected: 90},
		{name: "fractional rounds up", exp: 1500 * time.Millisecond, expected: 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.expected, ttlSeconds(tt.exp))
		})
	}
}

func TestEtcd_NewFromConnection(t *testing.T) {
	owner := newTestStore(t)
	defer owner.Close()

	store := NewFromConnection(owner.Conn())
	require.Same(t, owner.Conn(), store.Conn())

	require.NoError(t, store.Set("john", []byte("doe"), 0))

	result, err := store.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), result)

	// The client is the caller's, so closing this storage must leave it usable.
	require.NoError(t, store.Close())
	require.NoError(t, owner.Set("jane", []byte("doe"), 0))
	require.ErrorIs(t, store.Set("jane", []byte("doe"), 0), ErrClosed)
}

// The storage must leave alone what another application keeps on the same cluster.
func TestEtcd_Prefix_IsolatesKeys(t *testing.T) {
	store := newTestStore(t)
	defer store.Close()

	ctx := context.Background()
	foreign := store.Conn()
	lease, err := foreign.Grant(ctx, 300)
	require.NoError(t, err)
	for _, key := range []string{"/services/node-1", "/services/leader"} {
		_, err = foreign.Put(ctx, key, "10.0.0.1", clientv3.WithLease(lease.ID))
		require.NoError(t, err)
	}
	countForeign := func() int64 {
		resp, err := foreign.Get(ctx, "/services/", clientv3.WithPrefix(), clientv3.WithCountOnly())
		require.NoError(t, err)
		return resp.Count
	}

	val, err := store.Get("/services/node-1")
	require.NoError(t, err)
	require.Nil(t, val)

	require.NoError(t, store.Set("/services/node-1", []byte("doe"), 0))
	require.NoError(t, store.Delete("/services/node-1"))
	require.Equal(t, int64(2), countForeign(), "the lease of another application was revoked")

	other := NewFromConnection(store.Conn(), Config{Prefix: "other/"})
	require.NoError(t, other.Set("john", []byte("other"), 0))
	require.NoError(t, store.Set("john", []byte("doe"), 0))

	require.NoError(t, store.Reset())
	require.Equal(t, int64(2), countForeign(), "Reset deleted the keys of another application")

	val, err = store.Get("john")
	require.NoError(t, err)
	require.Nil(t, val)
	val, err = other.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("other"), val)
}

// newFlakyPutStore returns a storage on a client of owner's server whose next Put, while fail is set, ends in an
// error: after the server applied it if applied is set, as when its response is lost, and before otherwise.
func newFlakyPutStore(t *testing.T, owner *Storage, fail, applied *atomic.Bool) *Storage {
	t.Helper()

	client, err := clientv3.New(clientv3.Config{
		Endpoints:   owner.Conn().Endpoints(),
		DialTimeout: 5 * time.Second,
		DialOptions: []grpc.DialOption{grpc.WithChainUnaryInterceptor(
			func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
				if method != "/etcdserverpb.KV/Put" || !fail.CompareAndSwap(true, false) {
					return invoker(ctx, method, req, reply, cc, opts...)
				}
				if applied.Load() {
					if err := invoker(ctx, method, req, reply, cc, opts...); err != nil {
						return err
					}
				}
				// The client retries a deadline error while the caller's context lives, so the loss reports another.
				return status.Error(codes.Internal, "the response to the Put was lost")
			},
		)},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() }) //nolint:errcheck // best effort cleanup

	store := NewFromConnection(client)
	t.Cleanup(func() { _ = store.Close() }) //nolint:errcheck // best effort cleanup
	return store
}

// A Put the server applied can still report an error; the lease then holds the entry and must stay.
func TestEtcd_SetWithTTL_FailedPut_KeepsAppliedEntry(t *testing.T) {
	owner := newTestStore(t)
	defer owner.Close()

	var fail, applied atomic.Bool
	store := newFlakyPutStore(t, owner, &fail, &applied)

	fail.Store(true)
	applied.Store(true)
	require.Error(t, store.Set("john", []byte("doe"), time.Minute))

	result, err := store.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), result, "the entry the server stored was deleted")
}

// A Put that never reached the server leaves its lease unused, which is revoked rather than left until its TTL.
func TestEtcd_SetWithTTL_FailedPut_RevokesUnusedLease(t *testing.T) {
	owner := newTestStore(t)
	defer owner.Close()

	var fail, applied atomic.Bool
	store := newFlakyPutStore(t, owner, &fail, &applied)

	fail.Store(true)
	require.Error(t, store.Set("john", []byte("doe"), time.Hour))

	leases, err := owner.Conn().Leases(context.Background())
	require.NoError(t, err)
	require.Empty(t, leases.Leases, "the unused lease was left on the server")
}

func TestEtcd_NewFromConnection_Nil(t *testing.T) {
	require.Panics(t, func() {
		NewFromConnection(nil)
	})
}

// unreachableEndpoint is a loopback port nothing listens on, so a dial is refused immediately.
const unreachableEndpoint = "127.0.0.1:1"

// newOfflineStore returns a Storage whose endpoint refuses connections, so no container is needed.
func newOfflineStore(t testing.TB) *Storage {
	t.Helper()

	store := New(Config{Endpoints: []string{unreachableEndpoint}})
	t.Cleanup(func() { _ = store.Close() })

	return store
}

func Test_Etcd_ConfigDefault_Replaced_Keeps_A_Prefix(t *testing.T) {
	original := ConfigDefault
	t.Cleanup(func() { ConfigDefault = original })
	ConfigDefault = Config{Endpoints: original.Endpoints}

	require.Equal(t, defaultPrefix, configDefault().Prefix)
	require.Equal(t, defaultPrefix, configDefault(Config{}).Prefix)

	ConfigDefault.Prefix = "app/"
	require.Equal(t, "app/", configDefault().Prefix)
	require.Equal(t, "app/", configDefault(Config{}).Prefix)
}

func Test_Etcd_ConfigDefault(t *testing.T) {
	t.Run("no config", func(t *testing.T) {
		require.Equal(t, ConfigDefault, configDefault())
	})

	t.Run("zero values fall back to defaults", func(t *testing.T) {
		cfg := configDefault(Config{Endpoints: []string{"example:2379"}})
		require.Equal(t, []string{"example:2379"}, cfg.Endpoints)
		require.Equal(t, ConfigDefault.DialTimeout, cfg.DialTimeout)
		require.Equal(t, ConfigDefault.Username, cfg.Username)
		require.Equal(t, ConfigDefault.Password, cfg.Password)
		require.Equal(t, ConfigDefault.Prefix, cfg.Prefix)
	})

	t.Run("provided values are kept", func(t *testing.T) {
		want := Config{
			Endpoints:   []string{"example:2379"},
			DialTimeout: time.Minute,
			Username:    "user",
			Password:    "pass",
			Prefix:      "app/",
		}
		require.Equal(t, want, configDefault(want))
	})
}

func TestEtcd_New_Panics_WithoutEndpoints(t *testing.T) {
	require.Panics(t, func() {
		New(Config{Endpoints: []string{}})
	})
}

func TestEtcd_OperationsAfterClose_ReturnErrClosed(t *testing.T) {
	store := newOfflineStore(t)
	require.NoError(t, store.Close())

	val, err := store.Get("john")
	require.ErrorIs(t, err, ErrClosed)
	require.Nil(t, val)

	require.ErrorIs(t, store.Set("john", []byte("doe"), 0), ErrClosed)
	require.ErrorIs(t, store.Set("john", []byte("doe"), time.Minute), ErrClosed)
	require.ErrorIs(t, store.Delete("john"), ErrClosed)
	require.ErrorIs(t, store.Reset(), ErrClosed)
}

func TestEtcd_EmptyKeyOrValue_AreNoOps(t *testing.T) {
	// The endpoint is unreachable: these calls must return before touching the network.
	store := newOfflineStore(t)

	val, err := store.Get("")
	require.NoError(t, err)
	require.Nil(t, val)

	require.NoError(t, store.Set("", []byte("doe"), 0))
	require.NoError(t, store.Set("john", nil, 0))
	require.NoError(t, store.Set("john", []byte{}, time.Minute))
	require.NoError(t, store.Delete(""))
}

func TestEtcd_UnreachableServer_ReturnsErrors(t *testing.T) {
	store := newOfflineStore(t)

	// A budget per call: a shared one would be spent by the first, failing the rest without a dial.
	callCtx := func() context.Context {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		t.Cleanup(cancel)
		return ctx
	}

	val, err := store.GetWithContext(callCtx(), "john")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, val)

	require.ErrorIs(t, store.SetWithContext(callCtx(), "john", []byte("doe"), 0), context.DeadlineExceeded)
	require.ErrorIs(t, store.DeleteWithContext(callCtx(), "john"), context.DeadlineExceeded)
	require.ErrorIs(t, store.ResetWithContext(callCtx()), context.DeadlineExceeded)
}

func TestEtcd_SetWithContext_GrantFails_WhenContextCancelled(t *testing.T) {
	store := newOfflineStore(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := store.SetWithContext(ctx, "john", []byte("doe"), time.Minute)
	require.ErrorIs(t, err, context.Canceled)
}

func TestEtcd_SetWithTTL(t *testing.T) {
	store := newTestStore(t)
	defer store.Close()

	t.Run("lease is revoked when the put fails", func(t *testing.T) {
		before, err := store.Conn().Leases(context.Background())
		require.NoError(t, err)

		// Larger than etcd's default request size limit (1.5 MiB): the lease is granted, then the put is rejected.
		tooLarge := make([]byte, 2*1024*1024)

		err = store.Set("big", tooLarge, time.Minute)
		require.Error(t, err)

		val, err := store.Get("big")
		require.NoError(t, err)
		require.Nil(t, val)

		// The lease granted for the failed put must not be left occupying the server.
		require.Eventually(t, func() bool {
			leases, err := store.Conn().Leases(context.Background())
			return err == nil && len(leases.Leases) <= len(before.Leases)
		}, 5*time.Second, 50*time.Millisecond)
	})

	t.Run("sub-second TTL is readable immediately", func(t *testing.T) {
		require.NoError(t, store.Set("john", []byte("doe"), 500*time.Millisecond))

		val, err := store.Get("john")
		require.NoError(t, err)
		require.Equal(t, []byte("doe"), val)
	})

	t.Run("overwrite and delete revoke the replaced lease", func(t *testing.T) {
		ctx := context.Background()

		leaseOf := func(key string) clientv3.LeaseID {
			resp, err := store.Conn().Get(ctx, ConfigDefault.Prefix+key)
			require.NoError(t, err)
			require.Len(t, resp.Kvs, 1)
			id := clientv3.LeaseID(resp.Kvs[0].Lease)
			// TimeToLive reports -1 for NoLease too, which would make requireRevoked pass vacuously.
			require.NotEqual(t, clientv3.NoLease, id)
			return id
		}
		requireRevoked := func(id clientv3.LeaseID) {
			ttl, err := store.Conn().TimeToLive(ctx, id)
			require.NoError(t, err)
			require.Equal(t, int64(-1), ttl.TTL, "lease %x is still alive", id)
		}

		require.NoError(t, store.Set("leased", []byte("v1"), time.Hour))
		first := leaseOf("leased")

		require.NoError(t, store.Set("leased", []byte("v2"), time.Hour))
		requireRevoked(first)
		second := leaseOf("leased")

		require.NoError(t, store.Set("leased", []byte("v3"), 0))
		requireRevoked(second)

		require.NoError(t, store.Set("leased", []byte("v4"), time.Hour))
		third := leaseOf("leased")
		require.NoError(t, store.Delete("leased"))
		requireRevoked(third)
	})

	t.Run("a put the client sends twice keeps its entry", func(t *testing.T) {
		kv := store.Conn().KV
		store.Conn().KV = resentPutKV{kv}
		defer func() { store.Conn().KV = kv }()

		require.NoError(t, store.Set("resent", []byte("v1"), time.Hour))

		// The second put replaced the first, so the lease it reports as replaced is the one holding the entry.
		val, err := store.Get("resent")
		require.NoError(t, err)
		require.Equal(t, []byte("v1"), val)

		resp, err := store.Conn().Get(context.Background(), ConfigDefault.Prefix+"resent")
		require.NoError(t, err)
		require.Len(t, resp.Kvs, 1)
		require.NotEqual(t, clientv3.NoLease, clientv3.LeaseID(resp.Kvs[0].Lease))
	})
}

// resentPutKV sends every Put twice and returns the second reply, as the client's retry does for a Put whose
// attempt ended in a deadline or cancellation that was not the caller's.
type resentPutKV struct {
	clientv3.KV
}

func (kv resentPutKV) Put(ctx context.Context, key, val string, opts ...clientv3.OpOption) (*clientv3.PutResponse, error) {
	if _, err := kv.KV.Put(ctx, key, val, opts...); err != nil {
		return nil, err
	}
	return kv.KV.Put(ctx, key, val, opts...)
}

// keepingKV keeps the values it is given, as a wrapper with a cache of its own does.
type keepingKV struct {
	clientv3.KV
	vals []string
}

func (kv *keepingKV) Put(_ context.Context, _, val string, _ ...clientv3.OpOption) (*clientv3.PutResponse, error) {
	kv.vals = append(kv.vals, val)
	return &clientv3.PutResponse{}, nil
}

func TestEtcd_NewFromConnection_CopiesValue(t *testing.T) {
	kv := &keepingKV{}
	client := clientv3.NewCtxClient(context.Background())
	client.KV = kv
	store := NewFromConnection(client)

	val := []byte("doe")
	require.NoError(t, store.Set("john", val, 0))
	copy(val, "bad")
	require.Equal(t, []string{"doe"}, kv.vals)
}

func TestEtcd_Conn_ReplacedKV_CopiesValue(t *testing.T) {
	// A client New opened can get another KV as well, as etcd documents it for prefixed keys.
	store := newOfflineStore(t)
	kv := &keepingKV{}
	store.Conn().KV = kv

	val := []byte("doe")
	require.NoError(t, store.Set("john", val, 0))
	copy(val, "bad")
	require.Equal(t, []string{"doe"}, kv.vals)
}

func TestEtcd_Close_ReportsClientCloseError_Once(t *testing.T) {
	store := newOfflineStore(t)

	// Closing the client behind the storage's back makes the storage's own close fail.
	_ = store.Conn().Close()

	require.Error(t, store.Close())
	// Latched: later closes are no-ops.
	require.NoError(t, store.Close())
}

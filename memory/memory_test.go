package memory

import (
	"context"
	"math"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func Test_Storage_Memory_Set(t *testing.T) {
	var (
		testStore = New()
		key       = "john"
		val       = []byte("doe")
	)

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	keys, err := testStore.Keys()
	require.NoError(t, err)
	require.Len(t, keys, 1)
}

func Test_Storage_Memory_Set_Override(t *testing.T) {
	var (
		testStore = New()
		key       = "john"
		val       = []byte("doe")
	)

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	err = testStore.Set(key, val, 0)
	require.NoError(t, err)

	keys, err := testStore.Keys()
	require.NoError(t, err)
	require.Len(t, keys, 1)
}

func Test_Storage_Memory_Get(t *testing.T) {
	var (
		testStore = New()
		key       = "john"
		val       = []byte("doe")
	)

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	result, err := testStore.Get(key)
	require.NoError(t, err)
	require.Equal(t, val, result)

	keys, err := testStore.Keys()
	require.NoError(t, err)
	require.Len(t, keys, 1)
}

// requireExpires polls until key is gone, or fails once within is exhausted.
func requireExpires(t *testing.T, testStore *Storage, key string, within time.Duration) {
	t.Helper()

	deadline := time.Now().Add(within)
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

func Test_Storage_Memory_Set_Expiration(t *testing.T) {
	var (
		testStore = New()
		key       = "john"
		val       = []byte("doe")
		exp       = 1 * time.Second
	)

	err := testStore.Set(key, val, exp)
	require.NoError(t, err)

	requireExpires(t, testStore, key, 5*time.Second)

	keys, err := testStore.Keys()
	require.NoError(t, err)
	require.Nil(t, keys)
}

func Test_Storage_Memory_Set_Long_Expiration_with_Keys(t *testing.T) {
	var (
		testStore = New()
		key       = "john"
		val       = []byte("doe")
		exp       = 5 * time.Second
	)

	keys, err := testStore.Keys()
	require.NoError(t, err)
	require.Nil(t, keys)

	err = testStore.Set(key, val, exp)
	require.NoError(t, err)

	time.Sleep(1100 * time.Millisecond)

	keys, err = testStore.Keys()
	require.NoError(t, err)
	require.Len(t, keys, 1)

	requireExpires(t, testStore, key, 9*time.Second)

	keys, err = testStore.Keys()
	require.NoError(t, err)
	require.Nil(t, keys)
}

func Test_Storage_Memory_Get_NotExist(t *testing.T) {
	testStore := New()
	result, err := testStore.Get("notexist")
	require.NoError(t, err)
	require.Zero(t, len(result))

	keys, err := testStore.Keys()
	require.NoError(t, err)
	require.Nil(t, keys)
}

func Test_Storage_Memory_Delete(t *testing.T) {
	var (
		testStore = New()
		key       = "john"
		val       = []byte("doe")
	)

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	keys, err := testStore.Keys()
	require.NoError(t, err)
	require.Len(t, keys, 1)

	err = testStore.Delete(key)
	require.NoError(t, err)

	result, err := testStore.Get(key)
	require.NoError(t, err)
	require.Zero(t, len(result))

	keys, err = testStore.Keys()
	require.NoError(t, err)
	require.Nil(t, keys)
}

func Test_Storage_Memory_Reset(t *testing.T) {
	testStore := New()
	val := []byte("doe")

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

func Test_Storage_Memory_Close(t *testing.T) {
	testStore := New()
	require.Nil(t, testStore.Close())
}

func Test_Storage_Memory_Conn(t *testing.T) {
	testStore := New()
	require.True(t, testStore.Conn() != nil)
}

func Benchmark_Memory_Set(b *testing.B) {
	testStore := New()
	b.ReportAllocs()
	b.ResetTimer()

	var err error
	for i := 0; i < b.N; i++ {
		err = testStore.Set("john", []byte("doe"), 0)
	}

	require.NoError(b, err)
}

func Benchmark_Memory_Get(b *testing.B) {
	testStore := New()
	err := testStore.Set("john", []byte("doe"), 0)
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		_, err = testStore.Get("john")
	}

	require.NoError(b, err)
}

func Benchmark_Memory_SetAndDelete(b *testing.B) {
	testStore := New()
	b.ReportAllocs()
	b.ResetTimer()

	var err error
	for i := 0; i < b.N; i++ {
		_ = testStore.Set("john", []byte("doe"), 0)
		err = testStore.Delete("john")
	}

	require.NoError(b, err)
}

func Test_Storage_Memory_Close_Twice(t *testing.T) {
	testStore := New()

	require.NoError(t, testStore.Close())
	require.NotPanics(t, func() {
		require.NoError(t, testStore.Close())
	})
}

func Test_Storage_Memory_Get_Returns_Copy(t *testing.T) {
	testStore := New()
	defer testStore.Close() //nolint:errcheck // best effort cleanup

	val := []byte("doe")
	require.NoError(t, testStore.Set("john", val, 0))

	// Mutating the slice handed to Set must not corrupt the stored entry.
	val[0] = 'X'

	result, err := testStore.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), result)

	result[0] = 'X'

	result, err = testStore.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), result)
}

func Test_Storage_Memory_WithContext_Canceled(t *testing.T) {
	testStore := New()
	defer testStore.Close() //nolint:errcheck // best effort cleanup

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	require.ErrorIs(t, testStore.SetWithContext(ctx, "john", []byte("doe"), 0), context.Canceled)

	_, err := testStore.GetWithContext(ctx, "john")
	require.ErrorIs(t, err, context.Canceled)

	require.ErrorIs(t, testStore.DeleteWithContext(ctx, "john"), context.Canceled)
	require.ErrorIs(t, testStore.ResetWithContext(ctx), context.Canceled)
}

func Test_Storage_Memory_Set_Negative_Expiration(t *testing.T) {
	testStore := New()
	defer testStore.Close() //nolint:errcheck // best effort cleanup

	// A negative expiration means none: no far-future deadline, and no immediate expiry either.
	require.NoError(t, testStore.Set("john", []byte("doe"), -time.Hour))

	result, err := testStore.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), result)
}

func Test_Storage_Memory_Set_Short_Expiration(t *testing.T) {
	testStore := New()
	defer testStore.Close() //nolint:errcheck // best effort cleanup

	// A short expiration must be honoured exactly, not rounded up nor treated as immediate.
	require.NoError(t, testStore.Set("john", []byte("doe"), 100*time.Millisecond))

	result, err := testStore.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), result)

	start := time.Now()
	requireExpires(t, testStore, "john", time.Second)
	require.Less(t, time.Since(start), 500*time.Millisecond, "a 100ms expiration must not outlive it by much")
}

func Test_Storage_Memory_Set_Huge_Expiration(t *testing.T) {
	testStore := New()
	defer testStore.Close() //nolint:errcheck // best effort cleanup

	// A deadline past what a nanosecond timestamp holds must saturate rather than wrap into the past.
	require.NoError(t, testStore.Set("john", []byte("doe"), time.Duration(math.MaxInt64)))

	result, err := testStore.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), result)
}

func Test_Storage_Memory_Config_SubSecond_GCInterval(t *testing.T) {
	// A sub-second interval used to truncate to zero and be replaced by the ten second default.
	require.Equal(t, 50*time.Millisecond, configDefault(Config{GCInterval: 50 * time.Millisecond}).GCInterval)

	require.Equal(t, ConfigDefault.GCInterval, configDefault(Config{GCInterval: 0}).GCInterval)
	require.Equal(t, ConfigDefault.GCInterval, configDefault(Config{GCInterval: -time.Second}).GCInterval)
	require.Equal(t, ConfigDefault.GCInterval, configDefault().GCInterval)
}

func Test_Storage_Memory_GC_Reclaims_Expired(t *testing.T) {
	testStore := New(Config{GCInterval: 50 * time.Millisecond})
	defer testStore.Close() //nolint:errcheck // best effort cleanup

	require.NoError(t, testStore.Set("john", []byte("doe"), 50*time.Millisecond))

	require.Eventually(t, func() bool {
		testStore.mux.RLock()
		defer testStore.mux.RUnlock()
		return len(testStore.db) == 0
	}, 2*time.Second, 25*time.Millisecond, "the collector should reclaim the expired entry")
}

func Benchmark_Memory_Get_WithExpiration(b *testing.B) {
	testStore := New()
	defer testStore.Close() //nolint:errcheck // best effort cleanup

	err := testStore.Set("john", []byte("doe"), time.Hour)
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		_, err = testStore.Get("john")
	}

	require.NoError(b, err)
}

func Test_Storage_Memory_Conn_Returns_Snapshot(t *testing.T) {
	testStore := New()
	defer testStore.Close() //nolint:errcheck // best effort cleanup

	require.NoError(t, testStore.Set("john", []byte("doe"), 0))

	conn := testStore.Conn()
	require.Len(t, conn, 1)

	// The snapshot is the caller's, mutating it must not reach the storage.
	delete(conn, "john")

	result, err := testStore.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), result)
}

func Test_Memory_Operations_After_Close(t *testing.T) {
	store := New()
	require.NoError(t, store.Close())

	// The collector has stopped, so an entry stored now would never be reclaimed; operations report that.
	require.ErrorIs(t, store.Set("john", []byte("doe"), 0), ErrClosed)

	_, err := store.Get("john")
	require.ErrorIs(t, err, ErrClosed)

	require.ErrorIs(t, store.Delete("john"), ErrClosed)
	require.ErrorIs(t, store.Reset(), ErrClosed)

	_, err = store.Keys()
	require.ErrorIs(t, err, ErrClosed)
}

func Test_Memory_Close_Races_With_Set(t *testing.T) {
	// Set checks the flag then locks, so a Close in between could store an unreclaimable entry; the contract test covers it.
	for range 50 {
		store := New(Config{GCInterval: time.Hour})

		var wg sync.WaitGroup
		wg.Add(2)

		go func() {
			defer wg.Done()
			for i := range 200 {
				err := store.Set(strconv.Itoa(i), []byte("v"), time.Minute)
				if err != nil {
					require.ErrorIs(t, err, ErrClosed)
				}
			}
		}()

		go func() {
			defer wg.Done()
			require.NoError(t, store.Close())
		}()

		wg.Wait()

		// Once closed the storage refuses every write, so the map cannot grow past what landed before.
		require.ErrorIs(t, store.Set("late", []byte("v"), time.Minute), ErrClosed)
	}
}

func Test_Storage_Memory_Increment(t *testing.T) {
	testStore := New()
	defer testStore.Close()
	ctx := context.Background()

	count, ttl, err := testStore.IncrementWithContext(ctx, "n", -1, time.Minute)
	require.NoError(t, err)
	require.Zero(t, count, "a negative delta starts no counter")
	require.Zero(t, ttl)
	keys, err := testStore.Keys()
	require.NoError(t, err)
	require.Nil(t, keys)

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
	val, err := testStore.Get("plain")
	require.NoError(t, err)
	require.Equal(t, []byte("41"), val)
	count, ttl, err = testStore.IncrementWithContext(ctx, "plain", 1, time.Minute)
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	require.Equal(t, time.Minute, ttl)

	require.NoError(t, testStore.Set("text", []byte("doe"), time.Minute))
	_, _, err = testStore.IncrementWithContext(ctx, "text", 1, time.Minute)
	require.ErrorIs(t, err, errNotCounter, "a live value that is no integer is an error, as in Redis")

	const big = int64(1<<53 + 1)
	count, _, err = testStore.IncrementWithContext(ctx, "big", big, time.Minute)
	require.NoError(t, err)
	require.Equal(t, big, count, "counts stay exact beyond 2^53")

	count, ttl, err = testStore.IncrementWithContext(ctx, "", 1, time.Minute)
	require.NoError(t, err, "an empty key is ignored")
	require.Zero(t, count)
	require.Zero(t, ttl)

	for _, exp := range []time.Duration{0, -time.Second} {
		_, _, err = testStore.IncrementWithContext(ctx, "n", 1, exp)
		require.ErrorIs(t, err, errIncrementExpiration)
	}
}

func Test_Storage_Memory_Increment_Expires(t *testing.T) {
	testStore := New()
	defer testStore.Close()
	ctx := context.Background()

	for range 3 {
		_, _, err := testStore.IncrementWithContext(ctx, "n", 1, 50*time.Millisecond)
		require.NoError(t, err)
	}
	time.Sleep(80 * time.Millisecond)
	count, ttl, err := testStore.IncrementWithContext(ctx, "n", 1, 50*time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, int64(1), count, "an expired counter starts over")
	require.Equal(t, 50*time.Millisecond, ttl)
}

func Test_Storage_Memory_Increment_ContextAndClose(t *testing.T) {
	testStore := New()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := testStore.IncrementWithContext(ctx, "n", 1, time.Minute)
	require.ErrorIs(t, err, context.Canceled)

	require.NoError(t, testStore.Close())
	_, _, err = testStore.IncrementWithContext(context.Background(), "n", 1, time.Minute)
	require.ErrorIs(t, err, ErrClosed)
}

// Concurrent increments are never lost: each caller sees a distinct count, and the counter ends at their total.
func Test_Storage_Memory_Increment_Concurrent(t *testing.T) {
	const workers, perWorker = 32, 50
	testStore := New()
	defer testStore.Close()

	total := workers * perWorker
	seen := make([]bool, total+1)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for range perWorker {
				count, _, err := testStore.IncrementWithContext(context.Background(), "shared", 1, time.Minute)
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
	wg.Wait()
	val, err := testStore.Get("shared")
	require.NoError(t, err)
	require.Equal(t, []byte(strconv.Itoa(total)), val)
}

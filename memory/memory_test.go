package memory

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strconv"
	"sync"
	"testing"
	"time"
	"unsafe"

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
		return len(testStore.Conn()) == 0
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
	defer func() { require.NoError(t, testStore.Close()) }()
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
	defer func() { require.NoError(t, testStore.Close()) }()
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
	defer func() { require.NoError(t, testStore.Close()) }()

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

func Benchmark_Memory_Increment(b *testing.B) {
	testStore := New()
	defer func() { require.NoError(b, testStore.Close()) }()
	ctx := context.Background()

	b.ReportAllocs()

	var err error
	for b.Loop() {
		_, _, err = testStore.IncrementWithContext(ctx, "counter", 1, time.Minute)
	}

	require.NoError(b, err)
}

// One hot key under contention: every increment serializes on the store's lock.
func Benchmark_Memory_Increment_Parallel(b *testing.B) {
	testStore := New()
	defer func() { require.NoError(b, testStore.Close()) }()
	ctx := context.Background()

	b.ReportAllocs()

	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, _, err := testStore.IncrementWithContext(ctx, "counter", 1, time.Minute); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

// Overflow in either direction is an error that leaves the count and its deadline as they were, as Redis's
// INCRBY does; sums that land exactly on a bound are fine.
func Test_Storage_Memory_Increment_Overflow(t *testing.T) {
	const maxS, minS = "9223372036854775807", "-9223372036854775808"
	for _, tc := range []struct {
		err   error
		name  string
		start string // a live counter, Set with an expiry
		delta int64
		count int64
	}{
		{name: "MaxInt64 + 1", start: maxS, delta: 1, err: errCounterOverflow},
		{name: "MaxInt64 + MaxInt64", start: maxS, delta: math.MaxInt64, err: errCounterOverflow},
		{name: "1 + MaxInt64", start: "1", delta: math.MaxInt64, err: errCounterOverflow},
		{name: "MaxInt64-1 + 1 reaches MaxInt64", start: "9223372036854775806", delta: 1, count: math.MaxInt64},
		{name: "a credit leaves MinInt64 as it is", start: minS, delta: -1, count: math.MinInt64},
		{name: "a credit leaves -1 as it is", start: "-1", delta: math.MinInt64, count: -1},
		{name: "a credit leaves MinInt64+1 as it is", start: "-9223372036854775807", delta: -1, count: math.MinInt64 + 1},
		{name: "a credit never takes 0 below 0", start: "0", delta: math.MinInt64, count: 0},
		{name: "MaxInt64 - MaxInt64 is 0", start: maxS, delta: -math.MaxInt64, count: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testStore := New()
			defer func() { require.NoError(t, testStore.Close()) }()
			require.NoError(t, testStore.Set("c", []byte(tc.start), time.Minute))
			before := testStore.Conn()["c"]

			count, ttl, err := testStore.IncrementWithContext(context.Background(), "c", tc.delta, time.Hour)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
				require.Zero(t, count)
				require.Zero(t, ttl)
				require.Equal(t, before, testStore.Conn()["c"], "the count and its deadline are unchanged")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.count, count)
			require.Positive(t, ttl)
			require.LessOrEqual(t, ttl, time.Minute, "a live counter keeps its deadline")
			require.Equal(t, before.expiry, testStore.Conn()["c"].expiry)
		})
	}

	// A new counter may start at MaxInt64; a delta below 1, MinInt64 included, starts none.
	testStore := New()
	defer func() { require.NoError(t, testStore.Close()) }()
	count, _, err := testStore.IncrementWithContext(context.Background(), "max", math.MaxInt64, time.Minute)
	require.NoError(t, err)
	require.Equal(t, int64(math.MaxInt64), count)
	_, _, err = testStore.IncrementWithContext(context.Background(), "max", 1, time.Minute)
	require.ErrorIs(t, err, errCounterOverflow)
	count, ttl, err := testStore.IncrementWithContext(context.Background(), "min", math.MinInt64, time.Minute)
	require.NoError(t, err)
	require.Zero(t, count)
	require.Zero(t, ttl)
}

// A deadline clamped to the largest time reports its real lifetime, not the requested duration.
func Test_Storage_Memory_Increment_ClampedExpiry(t *testing.T) {
	testStore := New()
	defer func() { require.NoError(t, testStore.Close()) }()
	ctx := context.Background()

	before := time.Now().UnixNano()
	count, ttl, err := testStore.IncrementWithContext(ctx, "c", 1, time.Duration(math.MaxInt64))
	after := time.Now().UnixNano()
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	require.Equal(t, int64(math.MaxInt64), testStore.Conn()["c"].expiry, "the deadline is clamped")
	require.Less(t, ttl, time.Duration(math.MaxInt64), "not the un-clamped request")
	require.GreaterOrEqual(t, int64(ttl), int64(math.MaxInt64)-after)
	require.LessOrEqual(t, int64(ttl), int64(math.MaxInt64)-before)

	_, next, err := testStore.IncrementWithContext(ctx, "c", 1, time.Minute)
	require.NoError(t, err)
	require.LessOrEqual(t, next, ttl, "the next increment reports the same deadline")

	_, ttl, err = testStore.IncrementWithContext(ctx, "unclamped", 1, time.Hour)
	require.NoError(t, err)
	require.Equal(t, time.Hour, ttl, "without a clamp the requested duration is the lifetime")
}

// Lifetimes below a second are reported exactly, and a counter whose deadline passed starts over.
func Test_Storage_Memory_Increment_SubSecond(t *testing.T) {
	testStore := New()
	defer func() { require.NoError(t, testStore.Close()) }()
	ctx := context.Background()

	_, ttl, err := testStore.IncrementWithContext(ctx, "c", 1, 300*time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, 300*time.Millisecond, ttl)
	time.Sleep(100 * time.Millisecond)
	count, ttl, err := testStore.IncrementWithContext(ctx, "c", 1, time.Minute)
	require.NoError(t, err)
	require.Equal(t, int64(2), count)
	require.Positive(t, ttl)
	require.Less(t, ttl, 300*time.Millisecond, "the remaining sub-second lifetime, not rounded to a second")

	count, ttl, err = testStore.IncrementWithContext(ctx, "n", 1, time.Nanosecond)
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	require.Equal(t, time.Nanosecond, ttl)
	time.Sleep(time.Millisecond)
	count, ttl, err = testStore.IncrementWithContext(ctx, "n", 1, time.Minute)
	require.NoError(t, err)
	require.Equal(t, int64(1), count, "a 1ns counter has expired and starts over")
	require.Equal(t, time.Minute, ttl)
}

func Test_Storage_Memory_Increment_ContextDeadline(t *testing.T) {
	testStore := New()
	defer func() { require.NoError(t, testStore.Close()) }()
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	_, _, err := testStore.IncrementWithContext(ctx, "n", 1, time.Minute)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	keys, err := testStore.Keys()
	require.NoError(t, err)
	require.Nil(t, keys, "nothing is stored")
}

// Increments and credit-backs racing on one counter cancel out exactly.
func Test_Storage_Memory_Increment_ConcurrentMixed(t *testing.T) {
	const workers, perWorker = 16, 500
	testStore := New()
	defer func() { require.NoError(t, testStore.Close()) }()
	// Seeded with every credit, so none meets the floor at 0 whatever order the workers run in.
	start := []byte(strconv.Itoa(workers * perWorker))
	require.NoError(t, testStore.Set("c", start, time.Minute))

	var wg sync.WaitGroup
	for i := range 2 * workers {
		delta := int64(1)
		if i%2 == 1 {
			delta = -1
		}
		wg.Go(func() {
			for range perWorker {
				if _, _, err := testStore.IncrementWithContext(context.Background(), "c", delta, time.Minute); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	val, err := testStore.Get("c")
	require.NoError(t, err)
	require.Equal(t, start, val)
}

// Many keys counted concurrently each end at their own total.
func Test_Storage_Memory_Increment_ConcurrentKeys(t *testing.T) {
	const keys, perKey = 64, 100
	testStore := New()
	defer func() { require.NoError(t, testStore.Close()) }()

	var wg sync.WaitGroup
	for k := range keys {
		key := "k" + strconv.Itoa(k)
		wg.Go(func() {
			for range perKey {
				if _, _, err := testStore.IncrementWithContext(context.Background(), key, 1, time.Minute); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	for k := range keys {
		val, err := testStore.Get("k" + strconv.Itoa(k))
		require.NoError(t, err)
		require.Equal(t, []byte(strconv.Itoa(perKey)), val)
	}
}

// Close racing with increments: each increment either counts or reports ErrClosed, and none counts after Close.
func Test_Storage_Memory_Increment_CloseRace(t *testing.T) {
	testStore := New()
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			<-start
			for range 200 {
				_, _, err := testStore.IncrementWithContext(context.Background(), "c", 1, time.Minute)
				if err != nil && !errors.Is(err, ErrClosed) {
					t.Error(err)
					return
				}
			}
		})
	}
	close(start)
	require.NoError(t, testStore.Close())
	wg.Wait()
	_, _, err := testStore.IncrementWithContext(context.Background(), "c", 1, time.Minute)
	require.ErrorIs(t, err, ErrClosed)
}

// A credit takes a hit only from a counter with at most exp left, so one that arrives late misses the next window.
func Test_Storage_Memory_Increment_Credit(t *testing.T) {
	testStore := New()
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

	require.NoError(t, testStore.Set("big", []byte("9223372036854775806"), time.Minute))
	count, _, err = testStore.IncrementWithContext(ctx, "big", -math.MaxInt64, time.Hour)
	require.NoError(t, err)
	require.Equal(t, int64(9223372036854775806), count, "the floor is exact beyond 2^53")
	count, _, err = testStore.IncrementWithContext(ctx, "big", -9223372036854775806, time.Hour)
	require.NoError(t, err)
	require.Zero(t, count)
}

func Test_Storage_Memory_ShardCount(t *testing.T) {
	for cpus, want := range map[int]int{1: 4, 2: 8, 3: 16, 4: 16, 6: 32, 64: 256, 1000: maxShards} {
		require.Equal(t, want, shardCount(cpus), "%d CPUs", cpus)
	}
}

// The store must own what it keeps on both sides of the size up to which key and value share an allocation.
func Test_Storage_Memory_Set_Copies_Key_And_Value(t *testing.T) {
	const keyLen = 8
	for _, valLen := range []int{1, maxJoined - keyLen, maxJoined - keyLen + 1, 4 * maxJoined} {
		testStore := New()

		buf := bytes.Repeat([]byte("k"), keyLen)
		val := bytes.Repeat([]byte("v"), valLen)
		// Shares buf's memory, as the strings Fiber hands out share its pooled buffers.
		require.NoError(t, testStore.Set(unsafe.String(unsafe.SliceData(buf), len(buf)), val, 0))
		clear(buf)
		clear(val)

		got, err := testStore.Get("kkkkkkkk")
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat([]byte("v"), valLen), got)

		keys, err := testStore.Keys()
		require.NoError(t, err)
		require.Equal(t, [][]byte{[]byte("kkkkkkkk")}, keys)
		require.NoError(t, testStore.Close())
	}
}

// Conn, Keys, Reset and the collector work on the whole store, whichever shards the keys fall into.
func Test_Storage_Memory_All_Shards(t *testing.T) {
	const n = 1000
	testStore := New(Config{GCInterval: 20 * time.Millisecond})
	defer testStore.Close() //nolint:errcheck // best effort cleanup

	want := make([][]byte, 0, n)
	for i := range n {
		key := strconv.Itoa(i)
		want = append(want, []byte(key))
		require.NoError(t, testStore.Set(key, []byte("live"), 0))
		require.NoError(t, testStore.Set("expired:"+key, []byte("gone"), time.Millisecond))
	}

	require.Eventually(t, func() bool {
		return len(testStore.Conn()) == n
	}, 5*time.Second, 10*time.Millisecond, "the collector should reclaim every shard's expired entries")

	keys, err := testStore.Keys()
	require.NoError(t, err)
	require.ElementsMatch(t, want, keys)

	require.NoError(t, testStore.Reset())
	require.Empty(t, testStore.Conn())
}

func Benchmark_Memory_Get_Parallel(b *testing.B) {
	testStore := New()
	defer testStore.Close() //nolint:errcheck // best effort cleanup

	keys := make([]string, 256)
	for i := range keys {
		keys[i] = "session:" + strconv.Itoa(i)
		require.NoError(b, testStore.Set(keys[i], []byte("doe"), time.Hour))
	}

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for i := 0; pb.Next(); i++ {
			if _, err := testStore.Get(keys[i%len(keys)]); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

func Benchmark_Memory_Set_Parallel(b *testing.B) {
	testStore := New()
	defer testStore.Close() //nolint:errcheck // best effort cleanup

	keys := make([]string, 256)
	for i := range keys {
		keys[i] = "session:" + strconv.Itoa(i)
	}
	val := []byte("doe")

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for i := 0; pb.Next(); i++ {
			if err := testStore.Set(keys[i%len(keys)], val, time.Hour); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

// requireEntries checks that a store with MaxEntries holds exactly keys, and that it keeps track of nothing else.
func requireEntries(t *testing.T, testStore *Storage, keys ...string) {
	t.Helper()
	db := testStore.Conn()
	require.Len(t, db, len(keys))
	for _, key := range keys {
		require.Contains(t, db, key)
	}
	require.Equal(t, len(keys), testStore.shards[0].order.Len())
	require.Len(t, testStore.shards[0].places, len(keys))
	require.Len(t, testStore.shards[0].expiries, len(keys))
}

func Test_Storage_Memory_MaxEntries(t *testing.T) {
	testStore := New(Config{MaxEntries: 2})

	// Setting b again makes c the oldest.
	for _, key := range []string{"a", "b", "c", "b", "d"} {
		require.NoError(t, testStore.Set(key, []byte("doe"), 0))
	}
	requireEntries(t, testStore, "b", "d")

	// Setting a key the full store already holds drops nothing.
	require.NoError(t, testStore.Set("d", []byte("doe"), 0))
	requireEntries(t, testStore, "b", "d")

	require.NoError(t, testStore.Delete("d"))
	requireEntries(t, testStore, "b")

	require.NoError(t, testStore.Reset())
	requireEntries(t, testStore)

	require.NoError(t, testStore.Close())
}

// A counter that is still in use must outlive idle ones, or new keys could reset the rate limit of an active client.
func Test_Storage_Memory_MaxEntries_Increment(t *testing.T) {
	testStore := New(Config{MaxEntries: 2})

	for _, key := range []string{"active", "idle", "active", "new"} {
		_, _, err := testStore.IncrementWithContext(context.Background(), key, 1, time.Minute)
		require.NoError(t, err)
	}
	requireEntries(t, testStore, "active", "new")

	require.NoError(t, testStore.Close())
}

// An entry that expired but was not collected yet is dropped before a live one.
func Test_Storage_Memory_MaxEntries_Expired(t *testing.T) {
	testStore := New(Config{MaxEntries: 3, GCInterval: time.Hour})

	require.NoError(t, testStore.Set("oldest", []byte("doe"), 0))
	require.NoError(t, testStore.Set("live", []byte("doe"), time.Millisecond))
	require.NoError(t, testStore.Set("expired", []byte("doe"), time.Hour))
	// Setting a key again changes when it expires.
	require.NoError(t, testStore.Set("live", []byte("doe"), time.Hour))
	require.NoError(t, testStore.Set("expired", []byte("doe"), time.Millisecond))
	time.Sleep(20 * time.Millisecond)

	require.NoError(t, testStore.Set("new", []byte("doe"), 0))
	requireEntries(t, testStore, "oldest", "live", "new")

	// Nothing has expired now, so the oldest goes.
	require.NoError(t, testStore.Set("newer", []byte("doe"), 0))
	requireEntries(t, testStore, "live", "new", "newer")

	require.NoError(t, testStore.Close())
}

func Test_Storage_Memory_MaxEntries_GC(t *testing.T) {
	testStore := New(Config{MaxEntries: 3000, GCInterval: 20 * time.Millisecond})

	for i := range 3000 {
		require.NoError(t, testStore.Set(strconv.Itoa(i), []byte("doe"), time.Millisecond))
	}
	require.Eventually(t, func() bool { return len(testStore.Conn()) == 0 }, 5*time.Second, 10*time.Millisecond)
	requireEntries(t, testStore)

	require.NoError(t, testStore.Close())
}

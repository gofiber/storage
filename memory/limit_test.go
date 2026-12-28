package memory

import (
	"context"
	"math/rand/v2"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// newLimited returns a storage limited to maxEntries whose collector does not run during the test.
func newLimited(tb testing.TB, maxEntries int) *Storage {
	tb.Helper()
	testStore := New(Config{MaxEntries: maxEntries, GCInterval: 24 * time.Hour})
	tb.Cleanup(func() { require.NoError(tb, testStore.Close()) })
	return testStore
}

// requireKeys fails unless testStore holds want keys that have not expired.
func requireKeys(tb testing.TB, testStore *Storage, want int) {
	tb.Helper()
	keys, err := testStore.Keys()
	require.NoError(tb, err)
	require.Len(tb, keys, want)
}

// A full storage refuses new keys only: the ones it holds can still be read, replaced, counted and deleted.
func Test_Storage_Memory_MaxEntries(t *testing.T) {
	ctx := context.Background()
	testStore := newLimited(t, 2)
	require.NoError(t, testStore.Set("a", []byte("1"), time.Minute))
	require.NoError(t, testStore.Set("b", []byte("2"), 0))

	require.ErrorIs(t, testStore.Set("c", []byte("3"), time.Minute), ErrFull)
	_, _, err := testStore.IncrementWithContext(ctx, "c", 1, time.Minute)
	require.ErrorIs(t, err, ErrFull)
	val, err := testStore.Get("c")
	require.NoError(t, err)
	require.Nil(t, val)

	require.NoError(t, testStore.Set("b", []byte("4"), time.Minute))
	count, _, err := testStore.IncrementWithContext(ctx, "a", 1, time.Minute)
	require.NoError(t, err)
	require.Equal(t, int64(2), count)
	val, err = testStore.Get("b")
	require.NoError(t, err)
	require.Equal(t, []byte("4"), val)

	// Deleting a key it does not hold makes no room, deleting one it holds makes room for one.
	require.NoError(t, testStore.Delete("missing"))
	require.ErrorIs(t, testStore.Set("c", []byte("3"), 0), ErrFull)
	require.NoError(t, testStore.Delete("a"))
	require.NoError(t, testStore.Set("c", []byte("3"), 0))
	require.ErrorIs(t, testStore.Set("d", []byte("4"), 0), ErrFull)

	require.NoError(t, testStore.Reset())
	require.NoError(t, testStore.Set("d", []byte("4"), 0))
	require.NoError(t, testStore.Set("e", []byte("5"), 0))
	require.ErrorIs(t, testStore.Set("f", []byte("6"), 0), ErrFull)
}

func Test_Storage_Memory_MaxEntries_Unlimited(t *testing.T) {
	for _, maxEntries := range []int{0, -1} {
		testStore := newLimited(t, maxEntries)
		for i := range 1000 {
			require.NoError(t, testStore.Set(strconv.Itoa(i), []byte("v"), time.Minute))
		}
		requireKeys(t, testStore, 1000)
	}
}

// A new key takes the place of an expired one at once, without waiting for the collector.
func Test_Storage_Memory_MaxEntries_Expired_Makes_Room(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		testStore := newLimited(t, 2)
		require.NoError(t, testStore.Set("a", []byte("1"), time.Second))
		require.NoError(t, testStore.Set("b", []byte("2"), 2*time.Second))
		require.ErrorIs(t, testStore.Set("c", []byte("3"), time.Minute), ErrFull)

		time.Sleep(time.Second)
		require.NoError(t, testStore.Set("c", []byte("3"), time.Minute))
		require.ErrorIs(t, testStore.Set("d", []byte("4"), time.Minute), ErrFull)

		time.Sleep(time.Second)
		_, _, err := testStore.IncrementWithContext(context.Background(), "d", 1, time.Minute)
		require.NoError(t, err)
		require.ErrorIs(t, testStore.Set("e", []byte("5"), time.Minute), ErrFull)
	})
}

// Making room goes by the expiration an entry has now, not by one it had before.
func Test_Storage_Memory_MaxEntries_Changed_Expiration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		testStore := newLimited(t, 3)
		require.NoError(t, testStore.Set("longer", []byte("1"), time.Second))
		require.NoError(t, testStore.Set("longer", []byte("1"), time.Hour))
		require.NoError(t, testStore.Set("forever", []byte("1"), time.Second))
		require.NoError(t, testStore.Set("forever", []byte("1"), 0))
		require.NoError(t, testStore.Set("shorter", []byte("1"), time.Hour))
		require.NoError(t, testStore.Set("shorter", []byte("1"), 2*time.Second))

		time.Sleep(time.Second)
		require.ErrorIs(t, testStore.Set("new", []byte("1"), 0), ErrFull)
		time.Sleep(time.Second)
		require.NoError(t, testStore.Set("new", []byte("1"), 0))
		for _, key := range []string{"longer", "forever", "new"} {
			val, err := testStore.Get(key)
			require.NoError(t, err)
			require.Equal(t, []byte("1"), val, key)
		}
	})
}

func Test_Storage_Memory_MaxEntries_GC(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		testStore := New(Config{MaxEntries: 100, GCInterval: time.Second})
		defer func() { require.NoError(t, testStore.Close()) }()
		for i := range 100 {
			require.NoError(t, testStore.Set(strconv.Itoa(i), []byte("v"), time.Duration(i%2+1)*time.Minute))
		}
		time.Sleep(time.Minute + 2*time.Second)
		require.Len(t, testStore.Conn(), 50)
		time.Sleep(time.Minute)
		require.Empty(t, testStore.Conn())

		// What the collector deleted is no longer counted.
		for i := range 100 {
			require.NoError(t, testStore.Set(strconv.Itoa(i), []byte("v"), 0))
		}
		require.ErrorIs(t, testStore.Set("new", []byte("v"), 0), ErrFull)
	})
}

func Test_Storage_Memory_MaxEntries_Close(t *testing.T) {
	testStore := newLimited(t, 1)
	require.NoError(t, testStore.Set("a", []byte("1"), 0))
	require.NoError(t, testStore.Close())
	require.ErrorIs(t, testStore.Set("b", []byte("2"), 0), ErrClosed)
}

// Updating, deleting and expiring keys leaves no pile of old deadlines behind.
func Test_Storage_Memory_MaxEntries_Stale_Deadlines(t *testing.T) {
	const keys = 100
	synctest.Test(t, func(t *testing.T) {
		testStore := newLimited(t, keys)
		requireBounded := func() {
			t.Helper()
			for i := range testStore.shards {
				sh := &testStore.shards[i]
				require.LessOrEqual(t, len(sh.deadlines), 2*len(sh.db))
			}
		}
		set := func(exp time.Duration) {
			t.Helper()
			for i := range keys {
				require.NoError(t, testStore.Set(strconv.Itoa(i), []byte("v"), exp))
			}
			requireBounded()
		}

		for i := range 10 {
			set(time.Hour + time.Duration(i)*time.Second)
		}
		for i := range keys {
			require.NoError(t, testStore.Delete(strconv.Itoa(i)))
			requireBounded()
		}

		set(time.Hour)
		set(time.Second)
		time.Sleep(time.Second)
		require.NoError(t, testStore.Set("new", []byte("v"), time.Minute))
		for i := range testStore.shards {
			testStore.expire(&testStore.shards[i], time.Now().UnixNano())
		}
		requireBounded()
	})
}

// Random operations on a fake clock behave as on a plain map that forgets a key the moment it expires.
func Test_Storage_Memory_MaxEntries_Model(t *testing.T) {
	const maxEntries, keys, steps = 20, 40, 20_000
	synctest.Test(t, func(t *testing.T) {
		rnd := rand.New(rand.NewPCG(1, 2))
		testStore := newLimited(t, maxEntries)
		type item struct {
			expires time.Time // zero if never
			count   int
		}
		model := make(map[string]item)
		for step := range steps {
			now := time.Now()
			for key, it := range model {
				if !it.expires.IsZero() && !it.expires.After(now) {
					delete(model, key)
				}
			}

			key := strconv.Itoa(rnd.IntN(keys))
			held, ok := model[key]
			full := !ok && len(model) == maxEntries
			exp := time.Duration(rnd.IntN(30)) * time.Second
			switch op := rnd.IntN(10); {
			case op < 4:
				err := testStore.Set(key, []byte("1"), exp)
				if full {
					require.ErrorIs(t, err, ErrFull, step)
					break
				}
				require.NoError(t, err, step)
				it := item{count: 1}
				if exp > 0 {
					it.expires = now.Add(exp)
				}
				model[key] = it
			case op < 7:
				exp += time.Second
				count, _, err := testStore.IncrementWithContext(context.Background(), key, 1, exp)
				if full {
					require.ErrorIs(t, err, ErrFull, step)
					break
				}
				require.NoError(t, err, step)
				// A value without an expiration is no counter, so a new one replaces it.
				if !ok || held.expires.IsZero() {
					held = item{expires: now.Add(exp)}
				}
				held.count++
				model[key] = held
				require.Equal(t, int64(held.count), count, step)
			case op < 9:
				require.NoError(t, testStore.Delete(key), step)
				delete(model, key)
			default:
				time.Sleep(time.Duration(rnd.IntN(3000)) * time.Millisecond)
				continue
			}
			requireKeys(t, testStore, len(model))
		}
	})
}

// However many calls race for the last places, exactly MaxEntries of them get one.
func Test_Storage_Memory_MaxEntries_Concurrent(t *testing.T) {
	const maxEntries, workers, perWorker = 500, 16, 200
	testStore := newLimited(t, maxEntries)

	for range 5 {
		var stored atomic.Int64
		var wg sync.WaitGroup
		for w := range workers {
			wg.Go(func() {
				for i := range perWorker {
					key := strconv.Itoa(w*perWorker + i)
					var err error
					if i%2 == 0 {
						err = testStore.Set(key, []byte("v"), time.Hour)
					} else {
						_, _, err = testStore.IncrementWithContext(context.Background(), key, 1, time.Hour)
					}
					switch err {
					case nil:
						stored.Add(1)
					case ErrFull:
					default:
						t.Error(err)
					}
				}
			})
		}
		wg.Wait()
		require.Equal(t, int64(maxEntries), stored.Load())
		requireKeys(t, testStore, maxEntries)

		// Emptied by several calls per key, which must free each place once.
		keys, err := testStore.Keys()
		require.NoError(t, err)
		for range workers {
			wg.Go(func() {
				for _, key := range keys {
					if err := testStore.Delete(string(key)); err != nil {
						t.Error(err)
					}
				}
			})
		}
		wg.Wait()
	}
}

// Calls that race to replace expired entries all succeed, also when one of them finds that another has deleted them.
func Test_Storage_Memory_MaxEntries_Concurrent_Reclaim(t *testing.T) {
	const maxEntries, workers, rounds = 200, 8, 200
	synctest.Test(t, func(t *testing.T) {
		testStore := newLimited(t, maxEntries)
		// All in one shard, so a single call deletes every expired entry.
		var expiring []string
		for i := 0; len(expiring) < maxEntries; i++ {
			if key := strconv.Itoa(i); testStore.shard(key) == &testStore.shards[0] {
				expiring = append(expiring, key)
			}
		}

		for range rounds {
			for _, key := range expiring {
				require.NoError(t, testStore.Set(key, []byte("v"), time.Second))
			}
			time.Sleep(time.Second)

			var wg sync.WaitGroup
			for w := range workers {
				wg.Go(func() {
					if err := testStore.Set("new"+strconv.Itoa(w), []byte("v"), 0); err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			require.NoError(t, testStore.Reset())
		}
	})
}

// Entries that expire while calls race for their places never let the storage exceed its limit or lose a place.
func Test_Storage_Memory_MaxEntries_Concurrent_Expiration(t *testing.T) {
	const maxEntries, workers = 50, 8
	testStore := New(Config{MaxEntries: maxEntries, GCInterval: time.Millisecond})
	defer func() { require.NoError(t, testStore.Close()) }()

	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			for i := range 5000 {
				key := strconv.Itoa(w*1000 + i%100)
				err := testStore.Set(key, []byte("v"), time.Duration(i%50+1)*10*time.Microsecond)
				if err != nil && err != ErrFull {
					t.Error(err)
				}
				if i%7 == 0 {
					if err := testStore.Delete(key); err != nil {
						t.Error(err)
					}
				}
				if i%1000 == 0 {
					if err := testStore.Reset(); err != nil {
						t.Error(err)
					}
				}
				if i%100 == 0 {
					if n := len(testStore.Conn()); n > maxEntries {
						t.Errorf("%d entries", n)
					}
				}
			}
		})
	}
	wg.Wait()

	time.Sleep(10 * time.Millisecond)
	for i := range maxEntries {
		require.NoError(t, testStore.Set("new"+strconv.Itoa(i), []byte("v"), 0))
	}
	require.ErrorIs(t, testStore.Set("one too many", []byte("v"), 0), ErrFull)
}

// Refusing a flood of new keys on a full storage has to stay cheap.
func Benchmark_Memory_Set_Full(b *testing.B) {
	const maxEntries = 100_000
	testStore := newLimited(b, maxEntries)
	for i := range maxEntries {
		require.NoError(b, testStore.Set(strconv.Itoa(i), []byte("v"), time.Hour))
	}
	b.ReportAllocs()

	var err error
	for b.Loop() {
		err = testStore.Set("new", []byte("v"), time.Hour)
	}

	require.ErrorIs(b, err, ErrFull)
}

// New keys on several goroutines, with and without a limit.
func Benchmark_Memory_Set_New_Parallel(b *testing.B) {
	for _, maxEntries := range []int{0, 1 << 30} {
		b.Run("MaxEntries="+strconv.Itoa(maxEntries), func(b *testing.B) {
			testStore := newLimited(b, maxEntries)
			var worker atomic.Int64
			b.ReportAllocs()
			b.RunParallel(func(pb *testing.PB) {
				key := strconv.AppendInt(nil, worker.Add(1), 10)
				key = append(key, '-')
				prefix := len(key)
				for i := int64(0); pb.Next(); i++ {
					key = strconv.AppendInt(key[:prefix], i, 10)
					if err := testStore.Set(string(key), []byte("v"), time.Hour); err != nil {
						b.Error(err)
						return
					}
				}
			})
		})
	}
}

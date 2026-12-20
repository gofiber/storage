package compression

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mapStore is a Storage that keeps exactly the bytes it is given, as a driver does. Like the Memory driver, its
// context methods give up on a context that is already done.
type mapStore struct {
	data   map[string][]byte
	exps   map[string]time.Duration
	err    error
	mu     sync.Mutex
	closed bool
}

func newMapStore() *mapStore {
	return &mapStore{data: map[string][]byte{}, exps: map[string]time.Duration{}}
}

// raw returns the bytes the store holds under key, nil when it holds none.
func (m *mapStore) raw(key string) []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.data[key]
}

// exp returns the expiration the store was given for key.
func (m *mapStore) exp(key string) time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.exps[key]
}

// put stores val under key without going through the wrapper.
func (m *mapStore) put(key string, val []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[key] = val
}

func (m *mapStore) isClosed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed
}

func (m *mapStore) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return m.Get(key)
}

func (m *mapStore) Get(key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return nil, m.err
	}
	return slices.Clone(m.data[key]), nil
}

func (m *mapStore) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return m.Set(key, val, exp)
}

func (m *mapStore) Set(key string, val []byte, exp time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	if key == "" || len(val) == 0 {
		return nil
	}
	m.data[key] = slices.Clone(val)
	m.exps[key] = exp
	return nil
}

func (m *mapStore) DeleteWithContext(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return m.Delete(key)
}

func (m *mapStore) Delete(key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	delete(m.data, key)
	delete(m.exps, key)
	return nil
}

func (m *mapStore) ResetWithContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return m.Reset()
}

func (m *mapStore) Reset() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	clear(m.data)
	clear(m.exps)
	return nil
}

func (m *mapStore) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	m.closed = true
	return nil
}

// counterStore is a mapStore with atomic counters, as the Redis and Memory drivers have.
type counterStore struct{ *mapStore }

func (c counterStore) IncrementWithContext(_ context.Context, key string, delta int64, exp time.Duration) (int64, time.Duration, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var count int64
	if v, ok := c.data[key]; ok {
		n, err := strconv.ParseInt(string(v), 10, 64)
		if err != nil {
			return 0, 0, err
		}
		count = n
	}
	count += delta
	c.data[key] = strconv.AppendInt(nil, count, 10)
	c.exps[key] = exp
	return count, exp, nil
}

// ctxMarker is a context key whose value shows which context a store method was called with.
type ctxMarker struct{}

// storeCall is what recordingStore saw in one method: the ctxMarker value of its context (nil when the method takes
// no context) and the expiration it was given.
type storeCall struct {
	marker any
	exp    time.Duration
}

// recordingStore is a counterStore that records, per method, the context and expiration it was called with.
type recordingStore struct {
	counterStore
	calls map[string]storeCall
	mu    sync.Mutex
}

func newRecordingStore() *recordingStore {
	return &recordingStore{counterStore: counterStore{newMapStore()}, calls: map[string]storeCall{}}
}

func (r *recordingStore) record(method string, c storeCall) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls[method] = c
}

func (r *recordingStore) seen() map[string]storeCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.calls)
}

func (r *recordingStore) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	r.record("GetWithContext", storeCall{marker: ctx.Value(ctxMarker{})})
	return r.counterStore.GetWithContext(ctx, key)
}

func (r *recordingStore) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	r.record("SetWithContext", storeCall{marker: ctx.Value(ctxMarker{}), exp: exp})
	return r.counterStore.SetWithContext(ctx, key, val, exp)
}

func (r *recordingStore) Set(key string, val []byte, exp time.Duration) error {
	r.record("Set", storeCall{exp: exp})
	return r.counterStore.Set(key, val, exp)
}

func (r *recordingStore) DeleteWithContext(ctx context.Context, key string) error {
	r.record("DeleteWithContext", storeCall{marker: ctx.Value(ctxMarker{})})
	return r.counterStore.DeleteWithContext(ctx, key)
}

func (r *recordingStore) ResetWithContext(ctx context.Context) error {
	r.record("ResetWithContext", storeCall{marker: ctx.Value(ctxMarker{})})
	return r.counterStore.ResetWithContext(ctx)
}

func (r *recordingStore) IncrementWithContext(ctx context.Context, key string, delta int64, exp time.Duration) (int64, time.Duration, error) {
	r.record("IncrementWithContext", storeCall{marker: ctx.Value(ctxMarker{}), exp: exp})
	return r.counterStore.IncrementWithContext(ctx, key, delta, exp)
}

func Test_New_Panics(t *testing.T) {
	t.Parallel()
	require.PanicsWithValue(t, "compression: nil store", func() { New(nil) })
	require.PanicsWithError(t, "compression: unknown algorithm 9", func() { New(newMapStore(), Config{Algorithm: 9}) })
}

func Test_New_UnknownLevelCompressesAtTheDefault(t *testing.T) {
	t.Parallel()
	inner, val := newMapStore(), textValue(16<<10)
	require.NoError(t, New(inner, Config{Level: 7}).Set("k", val, 0))
	require.Equal(t, []byte("\xc1GFZ\x01"), inner.raw("k")[:5])
	require.Equal(t, mustCodec(t, Config{}).encode(val), inner.raw("k"))
}

// Not parallel: it changes ConfigDefault.
func Test_New_AChangedDefaultKeepsTheMaxSizeBound(t *testing.T) {
	saved := ConfigDefault
	defer func() { ConfigDefault = saved }()
	inner, small, big := newMapStore(), textValue(64<<10), textValue(9<<20)
	require.NoError(t, New(inner).Set("small", small, 0))
	require.NoError(t, New(inner, Config{MaxSize: 16 << 20}).Set("big", big, 0))
	require.Equal(t, []byte("\xc1GFZ\x01"), inner.raw("big")[:5])
	// A MaxSize of zero or less means the default, so a ConfigDefault changed to one means the built-in 8 MiB.
	for _, maxSize := range []int{-1, 0} {
		ConfigDefault.MaxSize = maxSize
		store := New(inner)
		got, err := store.Get("small")
		require.NoError(t, err, "ConfigDefault.MaxSize = %d", maxSize)
		require.Equal(t, small, got)
		_, err = store.Get("big")
		require.ErrorIs(t, err, ErrTooLarge, "ConfigDefault.MaxSize = %d must not turn the 8 MiB bound off", maxSize)
		require.NoError(t, store.Set("again", small, 0))
		require.Equal(t, []byte("\xc1GFZ\x01"), inner.raw("again")[:5], "ConfigDefault.MaxSize = %d", maxSize)
	}
}

// Not parallel: it changes ConfigDefault.
func Test_New_AChangedDefaultLevelOutOfRangeFallsBack(t *testing.T) {
	saved := ConfigDefault
	defer func() { ConfigDefault = saved }()
	val := textValue(16 << 10)
	want := mustCodec(t, Config{Level: LevelDefault}).encode(val)
	ConfigDefault.Level = 99
	for name, newStore := range map[string]func(Storage) Storage{
		"no Config":     func(s Storage) Storage { return New(s) },
		"Level 7 given": func(s Storage) Storage { return New(s, Config{Level: 7}) },
	} {
		inner := newMapStore()
		require.NotPanics(t, func() { require.NoError(t, newStore(inner).Set("k", val, 0)) }, name)
		require.Equal(t, want, inner.raw("k"), "%s: compressed at LevelDefault, as New's doc says", name)
	}
}

func Test_Storage_CompressesLargeValues(t *testing.T) {
	t.Parallel()
	inner, ctx := newMapStore(), context.Background()
	store, val := New(inner), textValue(16<<10)
	require.NoError(t, store.Set("k", val, time.Minute))
	require.NoError(t, store.SetWithContext(ctx, "c", val, 0))
	for _, key := range []string{"k", "c"} {
		require.Equal(t, []byte("\xc1GFZ\x01"), inner.raw(key)[:5])
		require.Less(t, len(inner.raw(key)), len(val))
	}
	require.Equal(t, time.Minute, inner.exp("k"))
	got, err := store.Get("k")
	require.NoError(t, err)
	require.Equal(t, val, got)
	got, err = store.GetWithContext(ctx, "c")
	require.NoError(t, err)
	require.Equal(t, val, got)
}

func Test_Storage_StoresSmallValuesAsIs(t *testing.T) {
	t.Parallel()
	inner, val := newMapStore(), textValue(100)
	require.NoError(t, New(inner).Set("k", val, 0))
	require.Equal(t, val, inner.raw("k"))
}

func Test_Storage_ReadsValuesItDidNotWrite(t *testing.T) {
	t.Parallel()
	inner, legacy := newMapStore(), textValue(16<<10)
	inner.put("legacy", legacy)
	inner.put("counter", []byte("12"))
	store := New(inner)
	got, err := store.Get("legacy")
	require.NoError(t, err)
	require.Equal(t, legacy, got)
	got, err = store.Get("counter")
	require.NoError(t, err)
	require.Equal(t, []byte("12"), got)
}

func Test_Storage_ReportsCorruptValues(t *testing.T) {
	t.Parallel()
	inner := newMapStore()
	inner.put("bad", []byte("\xc1GFZ\x09junk"))
	got, err := New(inner).Get("bad")
	require.ErrorIs(t, err, ErrCorrupt)
	require.Nil(t, got)
}

func Test_Storage_ReadsWhateverAlgorithmWrote(t *testing.T) {
	t.Parallel()
	inner, val := newMapStore(), textValue(16<<10)
	for _, a := range allAlgorithms {
		require.NoError(t, New(inner, Config{Algorithm: a, Level: LevelBestCompression, MinSize: 1}).Set(a.String(), val, 0))
	}
	for _, reader := range []Storage{New(inner, Config{Algorithm: LZ4, MinSize: 4096}), New(inner, Config{Level: LevelDisabled})} {
		for _, a := range allAlgorithms {
			got, err := reader.Get(a.String())
			require.NoError(t, err)
			require.Equal(t, val, got)
		}
	}
	require.NoError(t, New(inner, Config{Level: LevelDisabled}).Set("raw", val, 0))
	require.Equal(t, val, inner.raw("raw"))
}

func Test_Storage_MissingAndEmpty(t *testing.T) {
	t.Parallel()
	inner := newMapStore()
	store := New(inner)
	got, err := store.Get("missing")
	require.NoError(t, err)
	require.Nil(t, got)
	require.NoError(t, store.Set("empty", nil, 0))
	require.Nil(t, inner.raw("empty"))
	inner.put("blank", []byte{})
	got, err = store.Get("blank")
	require.NoError(t, err)
	require.Equal(t, []byte{}, got)
}

func Test_Storage_ForwardsDeleteResetAndClose(t *testing.T) {
	t.Parallel()
	inner, ctx := newMapStore(), context.Background()
	store, val := New(inner), textValue(4096)
	require.NoError(t, store.Set("a", val, 0))
	require.NoError(t, store.Set("b", val, 0))
	require.NoError(t, store.Delete("a"))
	require.Nil(t, inner.raw("a"))
	require.NoError(t, store.DeleteWithContext(ctx, "b"))
	require.Nil(t, inner.raw("b"))
	require.NoError(t, store.Set("c", val, 0))
	require.NoError(t, store.Reset())
	require.Nil(t, inner.raw("c"))
	require.NoError(t, store.Set("d", val, 0))
	require.NoError(t, store.ResetWithContext(ctx))
	require.Nil(t, inner.raw("d"))
	require.NoError(t, store.Close())
	require.True(t, inner.isClosed())
}

// Every write in Fiber's cache, session, csrf, idempotency and limiter middleware is SetWithContext with an expiration,
// so the context and expiration of each call must reach the wrapped store unchanged.
func Test_Storage_ForwardsContextAndExpiration(t *testing.T) {
	t.Parallel()
	inner := newRecordingStore()
	store := New(inner)
	c, ok := store.(counters)
	require.True(t, ok)
	ctx := context.WithValue(context.Background(), ctxMarker{}, "request")
	val := textValue(4096)
	require.NoError(t, store.SetWithContext(ctx, "k", val, 3*time.Minute))
	require.NoError(t, store.Set("s", val, 5*time.Minute))
	_, err := store.GetWithContext(ctx, "k")
	require.NoError(t, err)
	_, _, err = c.IncrementWithContext(ctx, "n", 1, 7*time.Minute)
	require.NoError(t, err)
	require.NoError(t, store.DeleteWithContext(ctx, "k"))
	require.NoError(t, store.ResetWithContext(ctx))
	require.Equal(t, map[string]storeCall{
		"SetWithContext":       {marker: "request", exp: 3 * time.Minute},
		"Set":                  {exp: 5 * time.Minute},
		"GetWithContext":       {marker: "request"},
		"IncrementWithContext": {marker: "request", exp: 7 * time.Minute},
		"DeleteWithContext":    {marker: "request"},
		"ResetWithContext":     {marker: "request"},
	}, inner.seen())
}

func Test_Storage_PassesContextThrough(t *testing.T) {
	t.Parallel()
	inner, val := newMapStore(), textValue(4096)
	store := New(inner)
	require.NoError(t, store.Set("k", val, 0))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err := store.GetWithContext(ctx, "k")
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, got)
	require.ErrorIs(t, store.SetWithContext(ctx, "other", val, 0), context.Canceled)
	require.Nil(t, inner.raw("other"))
	require.ErrorIs(t, store.DeleteWithContext(ctx, "k"), context.Canceled)
	require.ErrorIs(t, store.ResetWithContext(ctx), context.Canceled)
	require.NotNil(t, inner.raw("k"))
}

func Test_Storage_MaxSize(t *testing.T) {
	t.Parallel()
	inner, val := newMapStore(), textValue(16<<10)
	small := New(inner, Config{MaxSize: 8 << 10})
	require.NoError(t, small.Set("raw", val, 0))
	require.Equal(t, val, inner.raw("raw"), "a value over MaxSize is stored as it is")
	require.NoError(t, New(inner).Set("big", val, 0))
	require.True(t, hasMagic(inner.raw("big")), "the default MaxSize compresses it")
	// A reader with a smaller MaxSize refuses it before allocating; one with the default reads it.
	got, err := small.Get("big")
	require.ErrorIs(t, err, ErrTooLarge)
	require.Nil(t, got)
	got, err = New(inner).Get("big")
	require.NoError(t, err)
	require.Equal(t, val, got)
}

func Test_Storage_SetWithContextChecksTheContextFirst(t *testing.T) {
	t.Parallel()
	inner := newMapStore()
	w, ok := New(inner).(*wrapper)
	require.True(t, ok)
	calls := 0
	compress := w.codec.compress
	w.codec.compress = func(dst, src []byte) ([]byte, error) {
		calls++
		return compress(dst, src)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, w.SetWithContext(ctx, "k", textValue(64<<10), 0), context.Canceled)
	require.Zero(t, calls, "a done context must not pay for compression")
	require.Nil(t, inner.raw("k"))
}

func Test_Storage_StoresIntegersAsIs(t *testing.T) {
	t.Parallel()
	// An integer stays readable by a store's IncrementWithContext even where MinSize lets it be compressed; zlib's
	// higher levels would otherwise shrink these.
	for _, l := range allLevels {
		inner := newMapStore()
		store := New(inner, Config{Algorithm: Zlib, Level: l, MinSize: 1})
		for _, v := range []string{"1111111111111111111", "-1111111111111111111", "0000000000000000000"} {
			require.NoError(t, store.Set("n", []byte(v), 0))
			require.Equal(t, []byte(v), inner.raw("n"), "level %d %q", l, v)
		}
	}
	// A longer run of digits is no int64, and compresses like any other value (zlib's faster levels store inputs this
	// short as they are, so the best level shows it).
	inner := newMapStore()
	store := New(inner, Config{Algorithm: Zlib, Level: LevelBestCompression, MinSize: 1})
	require.NoError(t, store.Set("n", bytes.Repeat([]byte("1"), 64), 0))
	require.Equal(t, byte(Zlib), inner.raw("n")[4])
}

func Test_Storage_StoresZeroPaddedIntegersAsIs(t *testing.T) {
	t.Parallel()
	// strconv.ParseInt, which the Memory store's IncrementWithContext uses, reads any number of leading zeros, so these
	// are integers however long they are.
	inner := newMapStore()
	store := New(inner)
	zeros := func(n int) []byte { return bytes.Repeat([]byte("0"), n) }
	for _, v := range [][]byte{
		zeros(1024),
		append(append([]byte("-"), zeros(2000)...), "42"...),
		append(append([]byte("+"), zeros(4096)...), "9223372036854775807"...),
	} {
		require.NoError(t, store.Set("n", v, 0))
		require.Equal(t, v, inner.raw("n"), "%.12q... (%d bytes)", v, len(v))
	}
	// One more than the largest int64 is no integer, and compresses like any other value.
	require.NoError(t, store.Set("n", append(zeros(1024), "9223372036854775808"...), 0))
	require.Equal(t, byte(Zstd), inner.raw("n")[4])
}

// isIntegerCases are inputs where a classifier and strconv.ParseInt could disagree.
var isIntegerCases = []string{
	"", "-", "+", "0", "-0", "+0", "000", "007", "-007", "+007", "00-1", "00+5", "0-0", "+-1", "--1", "-+1",
	"9223372036854775807", "9223372036854775808", "-9223372036854775808", "-9223372036854775809",
	"0009223372036854775807", "-0009223372036854775808", "1_000", " 1", "1 ", "0x10", "\u0661",
	strings.Repeat("0", 1024) + "-1", strings.Repeat("0", 1024) + "+1", strings.Repeat("0", 1024) + "42",
	"-" + strings.Repeat("0", 1024) + "9223372036854775808",
}

func Test_IsInteger_AgreesWithParseInt(t *testing.T) {
	t.Parallel()
	for _, v := range isIntegerCases {
		_, err := strconv.ParseInt(v, 10, 64)
		require.Equal(t, err == nil, isInteger([]byte(v)), "%.40q", v)
	}
}

func FuzzIsInteger(f *testing.F) {
	for _, v := range isIntegerCases {
		f.Add(v)
	}
	f.Fuzz(func(t *testing.T, v string) {
		_, err := strconv.ParseInt(v, 10, 64)
		require.Equal(t, err == nil, isInteger([]byte(v)), "%.40q", v)
	})
}

func Test_Storage_SetIntegersStayIncrementable(t *testing.T) {
	t.Parallel()
	// zlib's higher levels shrink a run of 19 digits, which IncrementWithContext could then no longer parse.
	store := New(counterStore{newMapStore()}, Config{Algorithm: Zlib, Level: LevelBestCompression, MinSize: 1})
	require.NoError(t, store.Set("n", []byte("1111111111111111111"), time.Minute))
	c, ok := store.(counters)
	require.True(t, ok)
	count, _, err := c.IncrementWithContext(context.Background(), "n", 1, time.Minute)
	require.NoError(t, err)
	require.Equal(t, int64(1111111111111111112), count)
}

func Test_Storage_ReturnsInnerErrors(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	inner, ctx, val := newMapStore(), context.Background(), textValue(4096)
	inner.err = boom
	store := New(inner)
	_, err := store.Get("k")
	require.ErrorIs(t, err, boom)
	_, err = store.GetWithContext(ctx, "k")
	require.ErrorIs(t, err, boom)
	for _, err := range []error{
		store.Set("k", val, 0), store.SetWithContext(ctx, "k", val, 0),
		store.Delete("k"), store.DeleteWithContext(ctx, "k"),
		store.Reset(), store.ResetWithContext(ctx), store.Close(),
	} {
		require.ErrorIs(t, err, boom)
	}
}

func Test_Storage_ForwardsCounters(t *testing.T) {
	t.Parallel()
	type counters interface {
		IncrementWithContext(ctx context.Context, key string, delta int64, exp time.Duration) (int64, time.Duration, error)
	}
	_, ok := New(newMapStore()).(counters)
	require.False(t, ok)
	store := New(counterStore{newMapStore()})
	c, ok := store.(counters)
	require.True(t, ok)
	count, ttl, err := c.IncrementWithContext(context.Background(), "hits", 1, time.Minute)
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	require.Equal(t, time.Minute, ttl)
	count, _, err = c.IncrementWithContext(context.Background(), "hits", 2, time.Minute)
	require.NoError(t, err)
	require.Equal(t, int64(3), count)
	got, err := store.Get("hits")
	require.NoError(t, err)
	require.Equal(t, []byte("3"), got)
}

func Test_Storage_Concurrent(t *testing.T) {
	t.Parallel()
	inner := newMapStore()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for j := range 50 {
				store := New(inner, Config{Algorithm: allAlgorithms[(i+j)%len(allAlgorithms)]})
				// Each value starts with its own key, so a buffer leaking between values shows.
				key := fmt.Sprint(i, "-", j)
				val := append([]byte(key+":"), textValue(1024+97*(i+j))...)
				if !assert.NoError(t, store.Set(key, val, 0)) {
					return
				}
				got, err := store.Get(key)
				assert.NoError(t, err)
				assert.Equal(t, val, got)
			}
		})
	}
	wg.Wait()
}

func Benchmark_Compression_Set(b *testing.B) {
	for _, a := range allAlgorithms {
		for _, size := range []int{1 << 10, 16 << 10} {
			b.Run(fmt.Sprintf("%s/%dKiB", a, size>>10), func(b *testing.B) {
				store, val := New(newMapStore(), Config{Algorithm: a}), textValue(size)
				b.ReportAllocs()
				b.SetBytes(int64(size))
				for b.Loop() {
					_ = store.Set("k", val, 0)
				}
			})
		}
	}
}

func Benchmark_Compression_Get(b *testing.B) {
	for _, a := range allAlgorithms {
		for _, size := range []int{1 << 10, 16 << 10} {
			b.Run(fmt.Sprintf("%s/%dKiB", a, size>>10), func(b *testing.B) {
				store := New(newMapStore(), Config{Algorithm: a})
				require.NoError(b, store.Set("k", textValue(size), 0))
				b.ReportAllocs()
				b.SetBytes(int64(size))
				for b.Loop() {
					_, _ = store.Get("k")
				}
			})
		}
	}
}

// Benchmark_Compression_Get_Raw reads a value below MinSize, which is stored as it is.
func Benchmark_Compression_Get_Raw(b *testing.B) {
	store := New(newMapStore())
	require.NoError(b, store.Set("k", textValue(100), 0))
	b.ReportAllocs()
	for b.Loop() {
		_, _ = store.Get("k")
	}
}

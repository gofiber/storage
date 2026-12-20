package compression

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/gofiber/storage/memory/v2"
	"github.com/stretchr/testify/require"
)

// The tests in this file run over the Memory driver, a real store: unlike the fakes in storage_test.go, it expires
// keys, refuses calls once closed and has the counter rules of fiber.IncrementStorage.

func Test_Memory_RoundTripsCompressedValues(t *testing.T) {
	t.Parallel()
	for _, a := range allAlgorithms {
		t.Run(a.String(), func(t *testing.T) {
			t.Parallel()
			inner := memory.New()
			defer func() { require.NoError(t, inner.Close()) }()
			store, ctx, val := New(inner, Config{Algorithm: a}), context.Background(), textValue(16<<10)
			require.NoError(t, store.SetWithContext(ctx, "k", val, time.Minute))
			raw, err := inner.Get("k")
			require.NoError(t, err)
			require.Equal(t, append([]byte("\xc1GFZ"), byte(a)), raw[:5], "the driver holds the compressed value")
			require.Less(t, len(raw), len(val))
			got, err := store.GetWithContext(ctx, "k")
			require.NoError(t, err)
			require.Equal(t, val, got)
		})
	}
}

func Test_Memory_CompressedValuesExpire(t *testing.T) {
	t.Parallel()
	inner := memory.New()
	defer func() { require.NoError(t, inner.Close()) }()
	store, val := New(inner), textValue(16<<10)
	require.NoError(t, store.SetWithContext(context.Background(), "k", val, 200*time.Millisecond))
	got, err := store.Get("k")
	require.NoError(t, err)
	require.Equal(t, val, got)
	require.Eventually(t, func() bool {
		got, err := store.Get("k")
		return err == nil && got == nil
	}, 5*time.Second, 20*time.Millisecond, "the expiration given to SetWithContext reaches the driver")
}

func Test_Memory_CountersCountThroughTheWrapper(t *testing.T) {
	t.Parallel()
	inner := memory.New()
	defer func() { require.NoError(t, inner.Close()) }()
	store, ctx := New(inner), context.Background()
	c, ok := store.(counters)
	require.True(t, ok, "the Memory driver has counters, so the wrapper has them")
	count, ttl, err := c.IncrementWithContext(ctx, "hits", 1, time.Minute)
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	require.Greater(t, ttl, 59*time.Second)
	count, _, err = c.IncrementWithContext(ctx, "hits", 2, time.Minute)
	require.NoError(t, err)
	require.Equal(t, int64(3), count)
	// An integer written with Set stays a counter the driver can increment, even one long enough to compress.
	long := append(bytes.Repeat([]byte("0"), 4096), "41"...)
	require.NoError(t, store.Set("padded", long, time.Minute))
	count, _, err = c.IncrementWithContext(ctx, "padded", 1, time.Minute)
	require.NoError(t, err)
	require.Equal(t, int64(42), count)
}

func Test_Memory_ClosingTheWrapperClosesTheDriver(t *testing.T) {
	t.Parallel()
	inner := memory.New()
	store, val := New(inner), textValue(16<<10)
	require.NoError(t, store.Set("k", val, 0))
	require.NoError(t, store.Close())
	_, err := store.Get("k")
	require.ErrorIs(t, err, memory.ErrClosed)
	require.ErrorIs(t, store.Set("k", val, 0), memory.ErrClosed)
	_, err = inner.Get("k")
	require.ErrorIs(t, err, memory.ErrClosed)
}

package parquet

import (
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func openBench(b *testing.B, cfg Config) *Storage {
	b.Helper()
	cfg.Path = filepath.Join(b.TempDir(), "bench.parquet")
	s := New(cfg)
	b.Cleanup(func() { _ = s.Close() })
	return s
}

func Benchmark_Parquet_Set(b *testing.B) {
	for _, off := range []bool{false, true} {
		b.Run(fmt.Sprintf("DisableWriteThrough=%v", off), func(b *testing.B) {
			s := openBench(b, Config{DisableWriteThrough: off})
			b.ReportAllocs()
			var err error
			for b.Loop() {
				err = s.Set("john", []byte("doe"), 0)
			}
			require.NoError(b, err)
		})
	}
}

func Benchmark_Parquet_Get(b *testing.B) {
	s := openBench(b, Config{})
	err := s.Set("john", []byte("doe"), 0)
	require.NoError(b, err)
	b.ReportAllocs()
	for b.Loop() {
		_, err = s.Get("john")
	}
	require.NoError(b, err)
}

func Benchmark_Parquet_SetAndDelete(b *testing.B) {
	s := openBench(b, Config{})
	b.ReportAllocs()
	var err error
	for b.Loop() {
		_ = s.Set("john", []byte("doe"), 0)
		err = s.Delete("john")
	}
	require.NoError(b, err)
}

func Benchmark_Parquet_Flush(b *testing.B) {
	s := openBench(b, Config{DisableWriteThrough: true, FlushInterval: time.Hour})
	data := noise(10_000_000) // no two values alike, or the file would be a fraction of their size
	for i := range 10_000 {
		require.NoError(b, s.Set(strconv.Itoa(i), data[i*1000:(i+1)*1000], 0))
	}
	for b.Loop() {
		require.NoError(b, s.Set("john", []byte("doe"), 0))
		require.NoError(b, s.Flush())
	}
}

// waits are how long calls took. They are logged, not reported: the benchmark workflow takes every number that is
// reported for one to watch, and these jump.
type waits []time.Duration

func (w *waits) measure(call func() error) error {
	start := time.Now()
	err := call()
	*w = append(*w, time.Since(start))
	return err
}

// log prints what one call in a thousand exceeds, the slowest, and the calls of 5 ms and more with their share of the
// time. The slowest alone says little: now and then Go pauses a goroutine for some milliseconds that waits for nobody.
// The percentile cannot show stalls, because the loop makes no calls while it is stuck: a stall is one call, however
// long it lasts. The share of the time shows it.
func (w waits) log(b *testing.B, name string) {
	slices.Sort(w)
	first, _ := slices.BinarySearch(w, 5*time.Millisecond)
	var long time.Duration
	for _, d := range w[first:] {
		long += d
	}
	b.Logf("%s: %d calls, 99.9%% within %v, slowest %v, %d of 5ms and more took %.1f%% of the time", name, len(w),
		w[len(w)-1-len(w)/1000], w[len(w)-1], len(w)-first, 100*long.Seconds()/b.Elapsed().Seconds())
}

// Logs how long Set and Get take while a file of 300 MB is written.
func Benchmark_Parquet_DuringFlush(b *testing.B) {
	for _, off := range []bool{false, true} {
		b.Run(fmt.Sprintf("DisableWriteThrough=%v", off), func(b *testing.B) {
			s := openBench(b, Config{DisableWriteThrough: off, FlushInterval: time.Hour})
			data := noise(300_000_000)
			for i := range 300_000 {
				_ = s.entries.change(opSet, strconv.Itoa(i), entry{value: data[i*1000 : (i+1)*1000]}, nil)
			}
			var set, get waits
			for b.Loop() {
				require.NoError(b, s.Set("john", []byte("doe"), 0))
				done := make(chan error, 1)
				go func() { done <- s.Flush() }()
				for running := true; running; {
					select {
					case err := <-done:
						require.NoError(b, err)
						running = false
					default:
						// From anywhere in data: one value under every key would shrink the file as the write goes on.
						key, at := strconv.Itoa(rand.IntN(300_000)), rand.IntN(len(data)-1000)
						require.NoError(b, set.measure(func() error { return s.Set(key, data[at:at+1000], 0) }))
						require.NoError(b, get.measure(func() error { _, err := s.Get(key); return err }))
					}
				}
			}
			set.log(b, "Set")
			get.log(b, "Get")
		})
	}
}

// Logs how long it takes to change one of a million entries while they are copied again and again, as a file write and
// a query do, and while they are not.
func Benchmark_Parquet_DuringCopy(b *testing.B) {
	s := newEntries()
	for i := range 1_000_000 {
		_ = s.change(opSet, strconv.Itoa(i), entry{value: []byte("x")}, nil)
	}
	for _, copying := range []bool{false, true} {
		b.Run(fmt.Sprintf("copying=%v", copying), func(b *testing.B) {
			stop, stopped := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(stopped)
				for i := 0; copying; i++ {
					select {
					case <-stop:
						return
					default:
						s.part(nil, i%partCount, 0)
					}
				}
			}()
			var set waits
			for b.Loop() {
				key := strconv.Itoa(rand.IntN(1_000_000))
				_ = set.measure(func() error { return s.change(opSet, key, entry{value: []byte("y")}, nil) })
			}
			close(stop)
			<-stopped
			set.log(b, "set")
		})
	}
}

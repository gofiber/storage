package parquet

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"runtime"
	"strconv"
	"testing"
	"unsafe"
	"weak"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	datafusion "github.com/datafusion-contrib/datafusion-go"
	"github.com/datafusion-contrib/datafusion-go/providertest"
	"github.com/stretchr/testify/require"
)

// The tests in this file need no native library: they call the table the way DataFusion does.

// The rules that datafusion-go has for a table.
func Test_Parquet_Scan_KeepsTheRules(t *testing.T) {
	providertest.Run(t, func(t *testing.T) datafusion.TableProvider {
		s := openTest(t, Config{DisableWriteThrough: true, Columns: []Column{{Name: "n", Type: Int}}})
		for i := range maxBatchRows + 1 { // two batches
			require.NoError(t, s.Set(strconv.Itoa(i), []byte(`{"n":1}`), 0))
		}
		return s.table
	})
}

// filled opens a store with n entries, as many in one part as in any other or one more.
func filled(t *testing.T, n int) *Storage {
	t.Helper()
	s := openTest(t, Config{DisableWriteThrough: true})
	for i, have := 0, 0; have < n; i++ {
		if key := strconv.Itoa(i); len(s.entries.of(key).m) <= have/partCount {
			require.NoError(t, s.Set(key, []byte("old "+key), 0))
			have++
		}
	}
	return s
}

// read returns all entries that a scan gives, and the number of batches.
func read(t *testing.T, s *Storage, between func()) (got map[string]string, batches int) {
	t.Helper()
	r, err := s.table.Scan(t.Context())
	require.NoError(t, err)
	defer r.Release()
	got = map[string]string{}
	rows := 0
	for between(); r.Next(); between() {
		keys, values := r.RecordBatch().Column(0).(*array.String), r.RecordBatch().Column(1).(*array.Binary)
		for i := range keys.Len() {
			got[keys.Value(i)] = string(values.Value(i))
		}
		rows += keys.Len()
		batches++
	}
	require.NoError(t, r.Err())
	require.Len(t, got, rows, "no entry comes twice")
	return got, batches
}

// The larger stores have entries in every part, so that none can be left out unnoticed. An app may change the store while
// it reads a result, and must not meet its own changes in there.
func Test_Parquet_Scan_Complete(t *testing.T) {
	for _, entries := range []int{0, 1, maxBatchRows, maxBatchRows + 1, 3 * maxBatchRows} {
		s := filled(t, entries)
		before := contents(s)
		got, batches := read(t, s, func() {
			require.NoError(t, s.Reset())
			for key := range before {
				require.NoError(t, s.Set(key, []byte("new"), 0))
			}
		})
		require.Equal(t, before, got, entries)
		require.LessOrEqual(t, batches, entries/maxBatchRows+1)
	}
	// Parts too large to share a list. All entries of the first two have expired, but their empty lists are not the end.
	s := filled(t, 0)
	for i, expires := range []int64{1, 1, 0} {
		for j := range maxBatchRows + 1 + i {
			s.entries.parts[i].m[fmt.Sprint(i, " ", j)] = entry{value: []byte("x"), expires: expires}
		}
	}
	got, _ := read(t, s, func() {})
	require.Len(t, got, maxBatchRows+3)
}

// Garbage on top of what a copy needs keeps the collector so busy that an unlucky Get or Set waits for it.
func Test_Parquet_Scan_Garbage(t *testing.T) {
	const many = 10 * maxBatchRows
	for n, most := range map[int]int{5: 4 << 10, many: many * int(unsafe.Sizeof(row{})) * 5 / 4} {
		s, least := filled(t, n), math.MaxInt
		for range 5 { // others count too, such as Go itself: starting a thread takes 3 KB
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			r, err := s.table.Scan(t.Context())
			runtime.ReadMemStats(&after)
			require.NoError(t, err)
			r.Release()
			least = min(least, int(after.TotalAlloc-before.TotalAlloc))
		}
		require.LessOrEqual(t, least, most, "bytes for %d entries", n)
	}
}

// askedContext gets its error from a function.
type askedContext struct {
	context.Context
	err func() error
}

func (c askedContext) Err() error { return c.err() }

// No call may wait until all entries are copied, so a scan holds one part at a time. It asks its context ahead of every
// part. Then all of them have to be free. What is added to the part before must not show up, because that has been copied,
// and what is added to the next one must. When a query is cancelled, datafusion-go lets its scan run on, and closing waits
// for it, so it has to stop by itself.
func Test_Parquet_Scan_PartByPart(t *testing.T) {
	for _, cancelled := range []int{1, 2, 0} { // the question that is answered with yes, 0 for none
		s, asked := filled(t, 2*maxBatchRows), 0
		r, err := s.table.Scan(askedContext{t.Context(), func() error {
			asked++
			for i := range s.entries.parts {
				part := s.entries.parts[i]
				if !part.mu.TryLock() {
					t.Fatalf("part %d is locked at question %d", i, asked)
				}
				switch i {
				case asked - 1:
					part.m["early"] = entry{value: []byte("x")}
				case asked - 2:
					part.m["late"] = entry{value: []byte("x")}
				}
				part.mu.Unlock()
			}
			if cancelled > 0 && asked >= cancelled {
				return context.Canceled
			}
			return nil
		}})
		require.NoError(t, err)
		require.Equal(t, cmp.Or(cancelled, partCount), asked)
		rows := 0
		for r.Next() {
			rows += int(r.RecordBatch().NumRows())
		}
		r.Release()
		if cancelled > 0 {
			require.ErrorIs(t, r.Err(), context.Canceled, "some of the rows must not pass for all of them")
			require.Zero(t, rows)
		} else {
			require.NoError(t, r.Err())
			require.Equal(t, 2*maxBatchRows+partCount, rows, "a part was not copied between two questions")
		}
	}
}

// A reader closes what it reads from once: at the end, after an error, or if it is given up before that. Then it holds
// nothing any more, because DataFusion can keep it for as long as a query runs.
func Test_Parquet_Reader(t *testing.T) {
	schema := arrow.NewSchema([]arrow.Field{{Name: "n", Type: arrow.PrimitiveTypes.Int64}}, nil)
	broken := errors.New("broken")
	for name, tc := range map[string]struct {
		read int   // calls of Next, for two batches
		last error // what comes behind them
		want error
	}{
		"read to the end":  {4, io.EOF, nil},
		"given up halfway": {1, io.EOF, nil},
		"never read":       {0, io.EOF, nil},
		"broken":           {4, broken, broken},
	} {
		mem, left, closed, source := memory.NewCheckedAllocator(memory.DefaultAllocator), 2, 0, new([1 << 10]byte)
		held := weak.Make(source)
		r := newReader(schema, func() (arrow.RecordBatch, error) {
			if source[0] = 1; left == 0 {
				return nil, tc.last
			}
			left--
			b := array.NewRecordBuilder(mem, schema)
			defer b.Release()
			b.Field(0).(*array.Int64Builder).Append(1)
			return b.NewRecordBatch(), nil
		}, func() { closed++ })
		r.Retain()
		var kept arrow.RecordBatch
		for i := range tc.read {
			require.Equal(t, i < 2, r.Next(), name)
			if i == 0 {
				kept = r.RecordBatch()
				kept.Retain()
			}
		}
		r.Release()
		require.Equal(t, tc.read > 2, closed == 1, "%s: it still has an owner, but closes as soon as it has ended", name)
		require.Equal(t, tc.want, r.Err(), name)
		r.Release()
		if kept != nil {
			require.Equal(t, "1", kept.Column(0).ValueStr(0), "%s: a batch that is retained stays", name)
			kept.Release()
		}
		mem.AssertSize(t, 0)
		runtime.GC()
		require.Nil(t, held.Value(), name)
		r.Release() // once too often
		require.False(t, r.Next(), name)
		require.Equal(t, 1, closed, name)
	}
}

// DataFusion frees its memory with the batch, so an app must not get any of it. Behind a sort or a grouping, a batch can
// be a small window on text that all batches share.
func Test_Parquet_QueryArrow_Copies(t *testing.T) {
	mem := memory.NewCheckedAllocator(memory.DefaultAllocator)
	b := array.NewRecordBuilder(mem, arrow.NewSchema([]arrow.Field{{Name: "text", Type: arrow.BinaryTypes.String}}, nil))
	for i := range 1000 {
		b.Field(0).(*array.StringBuilder).Append(fmt.Sprint("row ", i))
	}
	all := b.NewRecordBatch()
	b.Release()
	var stream bytes.Buffer
	var copies [3]arrow.RecordBatch
	for i := range copies {
		var err error
		copies[i], err = goBatch(&stream, all.NewSlice(int64(i), int64(i+2)))
		require.NoError(t, err)
	}
	all.Release()
	mem.AssertSize(t, 0)
	for i, c := range copies {
		require.Equal(t, fmt.Sprintf(`["row %d" "row %d"]`, i, i+1), fmt.Sprint(c.Column(0)), "a later one must not change it")
		require.Less(t, c.Column(0).Data().Buffers()[2].Len(), 100, "bytes of text for two rows")
	}
}

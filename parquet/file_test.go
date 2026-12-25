package parquet

import (
	"bytes"
	"errors"
	"fmt"
	"iter"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet/compress"
	"github.com/apache/arrow-go/v18/parquet/file"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"github.com/stretchr/testify/require"
)

func rowsOf(rows ...row) iter.Seq[[]row] { return slices.Values([][]row{rows}) }

// noise returns n bytes that do not compress.
func noise(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(b)
	return b
}

func readAll(t *testing.T, path string) map[string]entry {
	t.Helper()
	got, n := map[string]entry{}, 0
	require.NoError(t, readFile(path, func(key string, e entry) {
		got[key] = e
		n++
	}))
	require.Equal(t, n, len(got), "an entry is there twice")
	return got
}

// schemaIn returns the schema that arrow-go finds in the file at path.
func schemaIn(t *testing.T, path string) *arrow.Schema {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	table, err := pqarrow.ReadTable(t.Context(), bytes.NewReader(b), nil, pqarrow.ArrowReadProperties{}, memory.DefaultAllocator)
	require.NoError(t, err)
	defer table.Release()
	return table.Schema()
}

// files lists the names in a folder.
func files(t *testing.T, dir string) (names []string) {
	t.Helper()
	list, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, f := range list {
		names = append(names, f.Name())
	}
	return names
}

// descriptors counts the open files of the process, on Linux only.
func descriptors() int {
	list, _ := os.ReadDir("/proc/self/fd")
	return len(list)
}

// threads counts the threads of the process, on Linux only.
func threads() int {
	list, _ := os.ReadDir("/proc/self/task")
	return len(list)
}

func Test_Parquet_File_RoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.parquet")
	cols := fileColumns([]Column{{Name: "Order No", Path: "order.n", Type: Float}, {Name: "status", Path: "status"}})
	require.NoError(t, writeFile(osDisk{}, path, cols, rowsOf()))
	require.Empty(t, readAll(t, path), "an empty store is a file with no rows")

	want, lists, large := map[string]entry{}, make([][]row, 3), noise(1<<20)
	add := func(list int, key string, e entry) {
		want[key] = e
		lists[list] = append(lists[list], row{key: key, entry: e})
	}
	for i := range 20_000 { // more than are read at a time, with nulls between the expirations and the raw keys
		add(0, strconv.Itoa(i)+"\xff"[:i%7/6], entry{value: []byte(`{"status":"paid"}`), created: int64(i), expires: int64(i % 3 * i)})
	}
	for i := range 80 { // more than one row group
		add(2, fmt.Sprint("large ", i), entry{value: large})
	}
	require.NoError(t, writeFile(osDisk{}, path, cols, slices.Values(lists)))
	got := readAll(t, path)
	for _, e := range got {
		_ = append(e.value, 'x') // changes the next value if the two share a buffer
	}
	require.True(t, maps.EqualFunc(want, got, func(a, b entry) bool {
		return bytes.Equal(a.value, b.value) && a.created == b.created && a.expires == b.expires
	}))

	// Another tool can read it, here with the default limits of arrow-go.
	require.Equal(t, describe(schemaOf(cols)), describe(schemaIn(t, path)))
	r, err := file.OpenParquetFile(path, false)
	require.NoError(t, err)
	defer r.Close()
	require.Equal(t, int64(len(want)), r.NumRows())
	require.Equal(t, 2, r.NumRowGroups(), "a new one after 64 MB")
	for c := range cols {
		chunk, err := r.MetaData().RowGroup(0).ColumnChunk(c)
		require.NoError(t, err)
		require.Equal(t, compress.Codecs.Zstd, chunk.Compression())
	}
}

var underRace bool // whether the race detector is on

func Test_Parquet_File_LargeValue(t *testing.T) {
	if underRace {
		t.Skip("there is one goroutine and so no race to find, but it would take 2 GB; CI runs it on 32-bit, without the detector")
	}
	path := filepath.Join(t.TempDir(), "x.parquet")
	value := noise(70 << 20) // more than arrow-go reads from one page by default
	require.NoError(t, writeFile(osDisk{}, path, fileColumns(nil), rowsOf(row{key: "a", entry: entry{value: value}})))
	require.True(t, bytes.Equal(value, readAll(t, path)["a"].value))
}

// otherFile returns a Parquet file that this driver did not write.
func otherFile(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := pqarrow.NewFileWriter(schemaOf(fileColumns(nil)), &buf, nil, pqarrow.DefaultWriterProps())
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return buf.Bytes()
}

// arrow-go sets aside whatever memory a footer asks for. So whatever changes in a file, and wherever it is cut short, it is
// refused before arrow-go sees it. The same goes for a file that another program wrote.
func Test_Parquet_File_Damage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.parquet")
	require.NoError(t, writeFile(osDisk{}, path, fileColumns(nil), rowsOf(row{key: "a", entry: entry{value: []byte("1")}})))
	good, err := os.ReadFile(path)
	require.NoError(t, err)
	bad := [][]byte{[]byte("a,b\n1,2\n"), otherFile(t)}
	for at := range good {
		changed := bytes.Clone(good)
		changed[at] ^= 1 << (at % 8)
		bad = append(bad, changed, good[:max(1, at)])
	}
	for i, content := range bad {
		require.NoError(t, os.WriteFile(path, content, 0o600))
		err := readFile(path, func(string, entry) { t.Error("an entry was read") })
		require.ErrorContains(t, err, "parquet: "+path+" is damaged, or was not written by this version of the driver: ", i)
		require.Regexp(t, "its checksum is wrong|its end is missing", err.Error(), i)
	}
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	require.Empty(t, readAll(t, path), "an empty file holds no entries")
	require.NoError(t, os.Remove(path))
	require.Empty(t, readAll(t, path), "nor does a missing one")
}

// arrow-go can panic. In the background, where a new file is read back, that would end the app.
func Test_Parquet_File_Panic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.parquet")
	require.NoError(t, writeFile(osDisk{}, path, fileColumns(nil), rowsOf(row{key: "a", entry: entry{value: []byte("1")}})))
	err := readFile(path, func(string, entry) { panic("in the middle of the file") })
	require.ErrorContains(t, err, "in the middle of the file")
}

// testMemory is Arrow's memory with a hook ahead of every buffer that is asked for.
type testMemory struct {
	memory.Allocator
	t      *testing.T
	before func(size int)
}

func (m testMemory) Allocate(size int) []byte {
	m.hook(size)
	return m.Allocator.Allocate(size)
}

func (m testMemory) Reallocate(size int, b []byte) []byte {
	m.hook(size)
	return m.Allocator.Reallocate(size, b)
}

// hook does nothing once the test is over. arrow-go keeps buffers for later together with the memory that they came from,
// so later tests get to this one as well, and a hook that then fails its test would end the whole run.
func (m testMemory) hook(size int) {
	if m.t.Context().Err() == nil {
		m.before(size)
	}
}

func Test_Parquet_File_ReadInBatches(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.parquet")
	data, largest := noise(20<<20), 0
	defer func(old memory.Allocator) { memory.DefaultAllocator = old }(memory.DefaultAllocator)
	memory.DefaultAllocator = testMemory{memory.DefaultAllocator, t, func(size int) { largest = max(largest, size) }}
	for n, limit := range map[int]int{20: 8 << 20, 2: 16 << 20} { // values of 1 MB, and of 10 MB, which are read one by one
		var rows []row
		for value := range slices.Chunk(data, len(data)/n) {
			rows = append(rows, row{key: "a", entry: entry{value: value}})
		}
		require.NoError(t, writeFile(osDisk{}, path, fileColumns(nil), rowsOf(rows...)))
		largest = 0
		require.NoError(t, readFile(path, func(string, entry) {}))
		require.LessOrEqual(t, largest, limit, "not all 20 MB at once")
		err := readFile(path, func(string, entry) { require.NoError(t, os.Truncate(path, 0)) })
		require.ErrorContains(t, err, "entries could be read", "arrow-go takes data that ends early for all there is")
	}
}

// No call may wait until all entries are copied, or until a batch is built and compressed, which takes up to 0.1 s.
func Test_Parquet_File_HoldsNoLock(t *testing.T) {
	s := filled(t, 2*maxBatchRows) // the first batch is full once half of the parts are copied
	defer func(old memory.Allocator) { memory.DefaultAllocator = old }(memory.DefaultAllocator)
	memory.DefaultAllocator = testMemory{memory.DefaultAllocator, t, func(int) {
		for i, part := range s.entries.parts {
			if !part.mu.TryLock() {
				t.Fatalf("part %d is locked while a batch is built", i)
			}
			part.m[fmt.Sprint("late ", i)] = entry{value: []byte("x")}
			part.mu.Unlock()
		}
	}}
	require.NoError(t, s.Flush())
	require.Greater(t, len(readAll(t, s.path)), 2*maxBatchRows, "no batch was built before the last part was copied")
}

// A step fails only the first time. A sync that works after one that failed does not mean that the disk has everything.
func Test_Parquet_File_FailedStep(t *testing.T) {
	full, value := errors.New("no space left on device"), noise(9<<20) // which is synced once on the way
	for _, fail := range []string{"create", "write", "sync", "close", "rename", "syncdir", "changed on the way"} {
		path := filepath.Join(t.TempDir(), "x.parquet")
		require.NoError(t, writeFile(osDisk{}, path, fileColumns(nil), rowsOf(row{key: "a", entry: entry{value: []byte("old")}})))
		open, want, times := descriptors(), "old", 0
		d := testDisk{before: func(op, _ string) error {
			if op == fail {
				if times++; times == 1 {
					return full
				}
			}
			return nil
		}}
		if fail == "changed on the way" { // only reading the new file back can notice this
			d.mangle = func(_ string, p []byte) []byte { return bytes.ReplaceAll(p, []byte("key_bytes"), []byte("Key_bytes")) }
		}
		err := writeFile(d, path, fileColumns(nil), rowsOf(row{key: "a", entry: entry{value: value}}))
		require.ErrorContains(t, err, "parquet: write "+path+": ")
		switch fail {
		case "changed on the way":
			require.ErrorContains(t, err, "read back: ")
		case "syncdir": // the last step: the new file is in place, but a power cut could take it back
			want = string(value)
			fallthrough
		default:
			require.ErrorIs(t, err, full)
		}
		require.True(t, want == string(readAll(t, path)["a"].value), fail)
		require.Equal(t, []string{"x.parquet"}, files(t, filepath.Dir(path)), "the temporary file is gone")
		require.Equal(t, open, descriptors(), "every file is closed")
	}
}

// Reading back compares the entries. That the new file can be read does not make it the right one.
func Test_Parquet_File_OtherContent(t *testing.T) {
	for i, col := range fileColumns(nil) {
		cols := fileColumns(nil)
		cols[i].fill = func(b array.Builder, r *row) {
			col.fill(b, &row{key: r.key + "x", entry: entry{value: []byte("odd"), created: 2, expires: 2}})
		}
		err := writeFile(osDisk{}, filepath.Join(t.TempDir(), "x.parquet"), cols, rowsOf(row{key: "a\xff", entry: entry{value: []byte("new"), created: 1, expires: 1}}))
		if col.field.Name == "size" || col.field.Name == "key" { // what New does not read, the second only for a key like this
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, "holds something else than was written", col.field.Name)
		}
	}
}

func Test_Parquet_File_Steps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.parquet")
	var steps []string
	var refused error
	mode := func(path string) os.FileMode {
		st, err := os.Stat(path)
		require.NoError(t, err)
		return st.Mode().Perm()
	}
	d := testDisk{before: func(op, name string) error {
		steps = append(steps, op+" "+name)
		if op == "chmod" {
			require.True(t, runtime.GOOS == "windows" || mode(path+".tmp") == 0o600, "others could read it while it is written")
			return refused
		}
		return nil
	}}
	write := func(size int) {
		t.Helper()
		steps = nil
		require.NoError(t, writeFile(d, path, fileColumns(nil), rowsOf(row{key: "a", entry: entry{value: noise(size)}})))
	}
	write(17 << 20)
	syncs := len(steps) - len(slices.DeleteFunc(slices.Clone(steps), func(step string) bool { return step == "sync x.parquet.tmp" }))
	require.Equal(t, 3, syncs, "every 8 MB, also within one large write, and at the end")
	end := []string{"write x.parquet.tmp", "sync x.parquet.tmp", "close x.parquet.tmp", "rename x.parquet.tmp", "syncdir " + filepath.Base(filepath.Dir(path))}
	require.Equal(t, "create x.parquet.tmp", steps[0])
	require.Equal(t, end, steps[len(steps)-len(end):])

	if runtime.GOOS == "windows" {
		return // it has no such permissions
	}
	require.Equal(t, os.FileMode(0o600), mode(path))
	require.NoError(t, os.Chmod(path, 0o640))
	write(1)
	require.Equal(t, os.FileMode(0o640), mode(path), "a chmod for another tool lasts")
	refused = errors.New("operation not permitted") // as on an SMB share
	write(1)
}

// The copy is made in pieces of 1 MB, so the buffer here ends inside one.
func Test_Parquet_File_PageMemory_Grows(t *testing.T) {
	m := &pageMemory{}
	b := m.Allocate(5 << 19)
	copy(b, noise(len(b)))
	grown := m.Reallocate(5<<20, b)
	require.Len(t, grown, 5<<20)
	require.Equal(t, noise(5<<19), grown[:5<<19])
	require.Equal(t, make([]byte, 5<<19), grown[5<<19:])
}

package parquet

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"hash/maphash"
	"io"
	"io/fs"
	"iter"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	pq "github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/compress"
	"github.com/apache/arrow-go/v18/parquet/file"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
)

const (
	// A row group stays in memory until it is complete, so the next one starts once
	// it holds this much in keys and values.
	maxGroupBytes = 64 << 20

	// The file is synced after this many bytes, because one large sync at the end
	// would hold up the small ones of the log.
	syncEvery = 8 << 20
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// writeFile replaces the file at path with the rows of lists. If it fails, the old file
// stays, unless only the last step did, the sync of the folder: then the new file is in
// place, but a power cut could bring the old one back.
//
// The file has a checksum of all its bytes. It comes behind what arrow-go writes, and then
// the end of that once more, because readers start from the end of a file.
func writeFile(d disk, path string, cols []column, lists iter.Seq[[]row]) (err error) {
	tmp := path + ".tmp"
	f, err := d.create(tmp)
	if err != nil {
		return fmt.Errorf("parquet: write %s: %w", path, err)
	}
	defer func() {
		if err != nil {
			_ = f.Close() // it may be closed already
			_ = d.remove(tmp)
			err = fmt.Errorf("parquet: write %s: %w", path, err)
		}
	}()

	var wrote, read maphash.Hash
	read.SetSeed(wrote.Seed()) // now, because WriteComparable does not make one
	w := &syncWriter{file: f}
	size, err := writeRows(w, cols, lists, &wrote)
	if err != nil {
		return err
	}
	length, err := endSize(f, size)
	if err != nil {
		return err
	}
	end := make([]byte, length)
	if _, err := f.ReadAt(end, size-length); err != nil {
		return err
	}
	sum := crc32.Update(w.sum, castagnoli, end)
	if _, err := w.Write(append(binary.LittleEndian.AppendUint32(nil, sum), end...)); err != nil {
		return err
	}
	// The permissions of the old file last. They come only now, so that nobody else can read
	// the new one while it is written. Some mounts, such as SMB shares, refuse to change any.
	if old, err := os.Stat(path); err == nil {
		_ = f.Chmod(old.Mode().Perm())
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	// The log goes once the file is there, so the file has to be readable and complete.
	if err := readFile(tmp, func(key string, e entry) { hashEntry(&read, key, e) }); err != nil {
		return fmt.Errorf("read back: %w", err)
	}
	if read.Sum64() != wrote.Sum64() {
		return fmt.Errorf("read back: %s holds something else than was written", tmp)
	}
	if err := d.rename(tmp, path); err != nil {
		return err
	}
	return d.syncDir(filepath.Dir(path))
}

// hashEntry adds an entry to h. Two lists of entries have the same hash if they are the
// same, order included.
func hashEntry(h *maphash.Hash, key string, e entry) {
	maphash.WriteComparable(h, key)
	maphash.WriteComparable(h, [3]int64{int64(len(e.value)), e.created, e.expires})
	h.Write(e.value)
}

// pageMemory is where a file write keeps the pages of a row group, in buffers that
// double as they grow. Go cannot interrupt a copy, and the garbage collector has to
// stop every goroutine for a moment, also the one that copies. One copy of 32 MB into
// new memory can take 100 ms, in which calls that allocate wait for the collector. So
// a buffer is grown in pieces, with a place to stop behind each.
type pageMemory struct{ memory.GoAllocator }

func (m *pageMemory) Reallocate(size int, b []byte) []byte {
	if cap(b) >= size {
		return b[:size]
	}
	grown := m.Allocate(size)
	for at := 0; at < len(b); at += 1 << 20 {
		copyPiece(grown[at:], b[at:min(at+1<<20, len(b))])
	}
	return grown
}

// copyPiece is not inlined, because Go can stop a goroutine where it calls a function.
//
//go:noinline
func copyPiece(dst, src []byte) {
	copy(dst, src)
}

// writeRows writes the rows of lists as a Parquet file, adds them to wrote, and returns the
// size of the file.
func writeRows(to io.Writer, cols []column, lists iter.Seq[[]row], wrote *maphash.Hash) (int64, error) {
	schema := schemaOf(cols)
	w, err := pqarrow.NewFileWriter(schema, to, pq.NewWriterProperties(
		pq.WithCompression(compress.Codecs.Zstd),
		pq.WithDictionaryDefault(false), // with zstd, they save nothing
		pq.WithStatsFor("value", false), // they would hold whole values
		pq.WithStatsFor("key_bytes", false),
		pq.WithAllocator(&pageMemory{}),
	), pqarrow.DefaultWriterProps())
	if err != nil {
		return 0, err
	}
	group := 0 // bytes of keys and values in the current row group
	for rows := range lists {
		for len(rows) > 0 {
			if group >= maxGroupBytes {
				if err := w.NewBufferedRowGroupChecked(); err != nil {
					return 0, err
				}
				group = 0
			}
			n, size := fits(rows)
			batch := buildBatch(schema, cols, rows[:n])
			err := w.WriteBuffered(batch)
			batch.Release()
			if err != nil {
				return 0, err
			}
			for _, r := range rows[:n] {
				hashEntry(wrote, r.key, r.entry)
			}
			rows = rows[n:]
			group += size
		}
	}
	err = w.Close()
	return w.TotalBytesWritten(), err
}

// syncWriter syncs a file after every syncEvery bytes. It has no Close method,
// because arrow-go would call it.
type syncWriter struct {
	file  diskFile
	since int    // bytes since the last sync
	sum   uint32 // CRC-32C of all that was written
}

func (w *syncWriter) Write(p []byte) (n int, err error) {
	for part := range slices.Chunk(p, syncEvery) {
		m, err := w.file.Write(part)
		w.sum = crc32.Update(w.sum, castagnoli, part)
		n, w.since = n+m, w.since+m
		if err == nil && w.since >= syncEvery {
			w.since, err = 0, w.file.Sync()
		}
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// endSize returns how long the end of a Parquet file of that size is: the footer, its
// length and four fixed bytes.
func endSize(f io.ReaderAt, size int64) (int64, error) {
	var last [8]byte
	if _, err := f.ReadAt(last[:], max(0, size-8)); err != nil && !errors.Is(err, io.EOF) {
		return 0, err
	}
	length := int64(binary.LittleEndian.Uint32(last[:])) + 8
	if string(last[4:]) != "PAR1" || length > size {
		return 0, errors.New("its end is missing")
	}
	return length, nil
}

// readFile calls visit for every entry of the file at path. A missing or empty file has
// none. If it fails, visit may have been called.
func readFile(path string, visit func(key string, e entry)) (err error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("parquet: %w", err)
	}
	defer func() {
		_ = f.Close()
		// arrow-go can panic. In the background, where a new file is read back, that would
		// end the app.
		if p := recover(); p != nil {
			err = fmt.Errorf("%v", p)
		}
		if err != nil {
			err = fmt.Errorf("parquet: %s is damaged, or was not written by this version of the driver: %w", path, err)
		}
	}()
	st, err := f.Stat()
	if err != nil || st.Size() == 0 {
		return err
	}
	if err := checkSum(f, st.Size()); err != nil {
		return err
	}
	return readEntries(f, visit)
}

// checkSum fails if a byte of f is not as writeFile left it. arrow-go must not see such a
// file. It sets aside whatever memory a footer or a page asks for, and running out of it
// ends the process.
func checkSum(f io.ReaderAt, size int64) error {
	end, err := endSize(f, size)
	if err != nil {
		return err
	}
	var sum [4]byte
	at := size - end - 4
	if _, err := f.ReadAt(sum[:], at); err != nil {
		return err
	}
	hash := crc32.New(castagnoli)
	if _, err := io.Copy(hash, io.MultiReader(io.NewSectionReader(f, 0, at), io.NewSectionReader(f, at+4, end))); err != nil {
		return err
	}
	if hash.Sum32() != binary.LittleEndian.Uint32(sum[:]) {
		return errors.New("its checksum is wrong")
	}
	return nil
}

// readEntries calls visit for every entry of f.
func readEntries(f *os.File, visit func(key string, e entry)) error {
	props := pq.NewReaderProperties(memory.DefaultAllocator)
	props.BufferedStreamEnabled = true // reads a page at a time, not a whole column of a row group
	// arrow-go writes pages that its default limits reject.
	props.MaxCompressedPageSize, props.MaxUncompressedPageSize = math.MaxInt32, math.MaxInt32
	r, err := file.NewParquetReader(f, file.WithReadProps(props))
	if err != nil {
		return err
	}
	fr, err := pqarrow.NewFileReader(r, pqarrow.ArrowReadProperties{}, memory.DefaultAllocator)
	if err != nil {
		return err
	}
	rows := int64(0)
	// One row group at a time, because an array cannot hold more than 2 GB and two
	// large values may be next to each other.
	for g := range r.NumRowGroups() {
		// About as many rows at a time as when they were written, going by their
		// average size, so that large values do not add up.
		meta := r.MetaData().RowGroup(g)
		fr.Props.BatchSize = min(maxBatchRows, max(1, meta.NumRows()*maxBatchBytes/meta.TotalByteSize()))
		// Without size, which visitRows does not need, and the columns of Config.
		group, err := fr.GetRecordReader(context.Background(), []int{0, 1, 3, 4, 5}, []int{g})
		if err != nil {
			return err
		}
		for group.Next() {
			visitRows(group.RecordBatch(), visit)
			rows += group.RecordBatch().NumRows()
		}
		err = group.Err()
		group.Release()
		if err != nil {
			return err
		}
	}
	// The file can have got shorter since its checksum was read, and arrow-go takes data
	// that ends early for all there is.
	if rows != r.NumRows() {
		return fmt.Errorf("only %d of its %d entries could be read", rows, r.NumRows())
	}
	return nil
}

func visitRows(batch arrow.RecordBatch, visit func(key string, e entry)) {
	keys, values := batch.Column(0).(*array.String), batch.Column(1).(*array.Binary)
	created, expires := batch.Column(2).(*array.Timestamp), batch.Column(3).(*array.Timestamp)
	keyBytes := batch.Column(4).(*array.Binary)
	for i := range keys.Len() {
		// Copies, because all entries of a batch share its buffers.
		e := entry{value: bytes.Clone(values.Value(i)), created: int64(created.Value(i))}
		if expires.IsValid(i) {
			e.expires = int64(expires.Value(i))
		}
		if keyBytes.IsValid(i) {
			visit(string(keyBytes.Value(i)), e)
		} else {
			visit(strings.Clone(keys.Value(i)), e)
		}
	}
}

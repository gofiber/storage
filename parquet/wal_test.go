package parquet

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// replayed returns what a log holds, one line for each record.
func replayed(t *testing.T, path string) (lines []string) {
	t.Helper()
	_, skipped, err := replayLog(path, false, func(op byte, key string, e entry) {
		lines = append(lines, fmt.Sprintf("%d %s %s %d %d", op, key, e.value, e.created, e.expires))
	})
	require.NoError(t, err)
	require.Zero(t, skipped)
	return lines
}

func Test_Parquet_WAL_Format(t *testing.T) {
	id := [8]byte{1, 2, 3, 4, 5, 6, 7, 8}
	log := logHeader(id)
	for _, f := range [][]byte{
		encodeMark(24),
		encodeRecord(opSet, "k", entry{value: []byte("v"), created: 1000, expires: 2000}),
		encodeRecord(opDelete, "k", entry{}),
		encodeRecord(opReset, "", entry{}),
	} {
		log = append(log, stamp(f, id)...)
	}
	require.Equal(t, strings.Join([]string{
		"666962657277616c", "01000000", "0102030405060708", "f2c3a136",
		"0102030405060708", "531d6bf9", "08000000", "00", "1800000000000000",
		"0102030405060708", "f9b82740", "13000000", "01", "016b", "e803000000000000", "d007000000000000", "76",
		"0102030405060708", "241f1067", "01000000", "02", "6b",
		"0102030405060708", "c1852256", "00000000", "03",
	}, ""), hex.EncodeToString(log), "version 1 of the format; a change needs a new version number")
}

// The order of the steps decides what a crash can take back.
func Test_Parquet_WAL_Steps(t *testing.T) {
	var w *wal
	var steps []string
	d := testDisk{before: func(op, name string) error { steps = append(steps, op+" "+name); return nil }}
	path := filepath.Join(t.TempDir(), "x.wal")
	does := func(call func() error, want string) {
		t.Helper()
		steps = nil
		require.NoError(t, call())
		require.Equal(t, want, strings.ReplaceAll(strings.Join(slices.Compact(steps), ", "), filepath.Base(filepath.Dir(path)), "folder"))
	}
	queue := func(op byte, key string, e entry) {
		_, err := w.add(encodeRecord(op, key, e))
		require.NoError(t, err)
	}
	const start = "create x.wal, write x.wal, sync x.wal, syncdir folder"
	// The renaming has to last before another file takes the name, or a power cut could leave only the new one.
	const replace = "write x.wal, sync x.wal, close x.wal, rename x.wal, syncdir folder, " + start
	does(func() (err error) { w, err = openWAL(d, path); return err }, start)

	large := strings.Repeat("x", 3*logBuffer)
	queue(opSet, "a", entry{value: []byte("1"), created: 5, expires: 6})
	queue(opSet, "b\xff", entry{value: []byte(large)})
	id := w.id
	does(w.rotate, replace)
	require.NotEqual(t, id, w.id, "a piece of the older log must not pass for one of this")
	queue(opDelete, "a", entry{})
	does(w.rotate, "write x.wal, sync x.wal") // no more than that as long as the older log is needed
	require.Equal(t, []string{"1 a 1 5 6", "1 b\xff " + large + " 0 0"}, replayed(t, path+".prev"))
	does(w.dropOlder, "remove x.wal.prev")
	queue(opReset, "", entry{})
	does(w.rotate, replace)
	require.Equal(t, []string{"2 a  0 0", "3   0 0"}, replayed(t, path+".prev"))
	queue(opDelete, "b", entry{})
	does(w.close, "write x.wal, sync x.wal, close x.wal")
	require.Equal(t, []string{"2 b  0 0"}, replayed(t, path))
}

// Whatever step fails, no confirmed record is lost, every call gets the reason, and restart puts the log back in order.
// Whoever adds a record holds a lock that readers need, so add never waits for the disk.
func Test_Parquet_WAL_EveryStepFails(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(-1)) // the collector closes files that were left open
	openFiles, full := descriptors(), errors.New("no space left on device")
	for bad := 1; ; bad++ { // the step of rotate that fails
		var w *wal
		left := 0           // steps until one fails
		var added []*commit // while the disk is busy
		add := func() *commit {
			c, err := w.add(encodeRecord(opDelete, "a", entry{}))
			require.NoError(t, err)
			return c
		}
		d := testDisk{before: func(string, string) error {
			if left == 0 {
				return nil
			}
			require.True(t, w.mu.TryLock(), "add waits for the disk")
			w.mu.Unlock()
			if w.failure() == nil {
				added = append(added, add())
			}
			if left--; left == 0 {
				return full
			}
			return nil
		}}
		path := filepath.Join(t.TempDir(), "x.wal")
		w, err := openWAL(d, path)
		require.NoError(t, err)
		require.NoError(t, w.wait(add()))
		queued := add()

		left = bad
		if err = w.rotate(); left > 0 { // it has fewer steps, so all went well
			left = 0
			require.NoError(t, err)
			for _, c := range append(added, queued) {
				require.NoError(t, w.wait(c))
			}
			require.Len(t, replayed(t, path+".prev"), 2)
			require.Len(t, replayed(t, path), len(added))
			left = 1
			require.ErrorIs(t, w.close(), full)
			require.Equal(t, openFiles, descriptors(), "no file is left open")
			return
		}
		require.ErrorIs(t, err, full)
		require.ErrorContains(t, err, "parquet: write "+path+": ")
		confirmed, found := 1, 0
		if w.wait(queued) == nil {
			confirmed = 2
		}
		for _, c := range added {
			require.ErrorIs(t, w.wait(c), full)
		}
		for _, log := range []string{path + ".prev", path} {
			_, _, err := replayLog(log, log != path, func(byte, string, entry) { found++ })
			require.NoError(t, err)
		}
		require.GreaterOrEqual(t, found, confirmed)

		for step := 1; ; step++ { // the Parquet file has everything by now, but the disk still makes trouble
			require.ErrorIs(t, w.failure(), full)
			left = step
			if err = w.restart(); left > 0 {
				left = 0
				break
			}
			require.ErrorIs(t, err, full)
		}
		require.NoError(t, err)
		require.NoFileExists(t, path+".prev")
		require.Empty(t, replayed(t, path))
		require.NoError(t, w.wait(add()))
		require.NoError(t, w.rotate(), "there is no older log any more")
		require.Len(t, replayed(t, path+".prev"), 1)
		require.NoError(t, w.close())
	}
}

// A power cut keeps any part of the last write. Damage can hit any part of the log.
func Test_Parquet_WAL_PowerCutOrDamage(t *testing.T) {
	id, other := [8]byte{1, 2, 3, 4, 5, 6, 7, 8}, [8]byte{8, 7, 6, 5, 4, 3, 2, 1}
	read := func(log []byte, complete bool) (n int, err error) {
		_, err = readLog(bytes.NewReader(log), int64(len(log)), complete, func(byte, string, entry) { n++ })
		return n, err
	}
	for range 3000 {
		log, n := logHeader(id), 0
		var starts, before []int // of every write: where it starts, and the records ahead of it
		for range 2 + rand.IntN(5) {
			starts, before = append(starts, len(log)), append(before, n)
			log = append(log, stamp(encodeMark(int64(len(log))), id)...)
			for range 1 + rand.IntN(4) {
				value := noise(rand.IntN(500))
				if rand.IntN(4) == 0 { // a value can hold a piece of this log, or of another one
					value = slices.Concat(value, log[rand.IntN(len(log)):], stamp(encodeMark(1<<40), other))
				}
				log, n = append(log, stamp(encodeRecord(opSet, "k", entry{value: value}), id)...), n+1
			}
		}
		last := len(starts) - 1
		synced := starts[last]

		cut := bytes.Clone(log[:synced+rand.IntN(len(log)-synced+1)])
		for at := synced; at < len(cut); at += 100 {
			if rand.IntN(3) == 0 {
				clear(cut[at:min(at+100, len(cut))])
			}
		}
		got, err := read(cut, false)
		require.NoError(t, err, "an interrupted write is not damage")
		require.GreaterOrEqual(t, got, before[last])

		bad, at := bytes.Clone(log), rand.IntN(len(log))
		bad[at] ^= 1 << rand.IntN(8)
		_, err = read(bad, true)
		require.ErrorIs(t, err, errDamagedLog, "a log that was synced to its end is damaged wherever it is hit")
		if _, err = read(bad, false); at < synced {
			require.ErrorIs(t, err, errDamagedLog, "the next write shows that this one was synced")
		} else {
			require.NoError(t, err)
		}
		i := rand.IntN(last)
		_, err = read(slices.Concat(log[:starts[i]], log[starts[i+1]:]), false)
		require.ErrorIs(t, err, errDamagedLog, "a whole write is missing")
	}
}

// The search for marks reads the log piece by piece, and a mark can lie across two of them.
func Test_Parquet_WAL_MarkAcrossReads(t *testing.T) {
	id := [8]byte{1, 2, 3, 4, 5, 6, 7, 8}
	for gap := logBuffer - markSize - 2; gap <= logBuffer+2; gap++ {
		log := append(logHeader(id), make([]byte, gap)...)
		log = append(log, stamp(encodeMark(int64(len(log))), id)...)
		_, err := readLog(bytes.NewReader(log), int64(len(log)), false, nil)
		require.ErrorIs(t, err, errDamagedLog, gap)
	}
}

// What cannot be a log, or not all of one. No record may come out of it.
func Test_Parquet_WAL_NotALog(t *testing.T) {
	id := [8]byte{1, 2, 3, 4, 5, 6, 7, 8}
	header, zero := logHeader(id), id
	for logHeader(zero)[headerSize-1] != 0 {
		zero[0]++
	}
	frame := func(op byte, payload string) []byte { // with the right checksum, which damage can have by chance
		return slices.Concat(header, stamp(seal(append(newFrame(op, 0), payload...)), id))
	}
	for name, log := range map[string][]byte{ // these can be what a crash has left of the last write
		"empty":             nil,
		"cut short":         header[:10],
		"cut at a zero":     logHeader(zero)[:headerSize-1],
		"zeros":             make([]byte, headerSize),
		"short mark":        frame(opMark, "1234567"),
		"no key length":     frame(opSet, ""),
		"endless length":    frame(opSet, strings.Repeat("\xff", 40)),
		"key of 2^64-1":     frame(opSet, strings.Repeat("\xff", 9)+"\x01"+strings.Repeat("t", 16)),
		"key is cut short":  frame(opSet, "\x05key"),
		"key up to the end": frame(opSet, "\x03key"),
		"times too short":   frame(opSet, "\x03key"+strings.Repeat("t", 15)),
		"unknown kind":      frame(opReset+1, ""),
	} {
		_, err := readLog(bytes.NewReader(log), int64(len(log)), false, nil)
		require.NoError(t, err, name)
		_, err = readLog(bytes.NewReader(log), int64(len(log)), true, nil)
		require.ErrorIs(t, err, errDamagedLog, name)
	}
	later := slices.Concat(header[:8], []byte{2}, header[9:20])
	later = binary.LittleEndian.AppendUint32(later, crc32.Checksum(later, castagnoli))
	for want, log := range map[string][]byte{
		errDamagedLog.Error():               bytes.Repeat([]byte("not a log "), 10),
		"by a newer version of this driver": later,
	} {
		_, err := readLog(bytes.NewReader(log), int64(len(log)), false, nil)
		require.ErrorContains(t, err, want)
	}
}

// A damaged length must not set that much memory aside, which is before the checksum can tell that it is wrong.
func Test_Parquet_DamagedLength(t *testing.T) {
	const size, claimed = 64 << 20, 32 << 20
	path, id := filepath.Join(t.TempDir(), "x"), [8]byte{1}
	replay := func() error { _, _, err := replayLog(path, true, nil); return err }
	for name, tc := range map[string]struct {
		start  []byte
		length int // where it is
		end    string
		read   func() error
	}{
		"footer": {length: size - 8, end: "PAR1", read: func() error { return readFile(path, nil) }},
		"mark":   {start: stamp(encodeMark(headerSize), id), length: headerSize + 12, read: replay},
		"reset":  {start: stamp(encodeRecord(opReset, "", entry{}), id), length: headerSize + 12, read: replay},
	} {
		content := make([]byte, size)
		copy(content, append(logHeader(id), tc.start...))
		binary.LittleEndian.PutUint32(content[tc.length:], claimed)
		copy(content[size-len(tc.end):], tc.end)
		require.NoError(t, os.WriteFile(path, content, 0o600))
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		require.ErrorContains(t, tc.read(), "damaged", name)
		runtime.ReadMemStats(&after)
		require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(claimed/4), name)
	}
}

// brokenDisk cannot be read from some position on.
type brokenDisk struct {
	log  []byte
	from int
}

func (d brokenDisk) ReadAt(p []byte, at int64) (n int, err error) {
	if n = copy(p, d.log[min(int(at), d.from):d.from]); n < len(p) {
		err = errors.New("input/output error")
	}
	return n, err
}

// What the disk cannot read may well be confirmed, so that is never taken for a write that was interrupted.
func Test_Parquet_WAL_UnreadableDisk(t *testing.T) {
	id := [8]byte{1, 2, 3, 4, 5, 6, 7, 8}
	log := logHeader(id)
	for range 3 {
		log = append(log, stamp(encodeMark(int64(len(log))), id)...)
		log = append(log, stamp(encodeRecord(opSet, "k", entry{value: []byte("value")}), id)...)
	}
	damaged := bytes.Replace(log, []byte("value"), []byte("Value"), 1)
	for from := range len(log) {
		for _, log := range [][]byte{log, damaged} {
			_, err := readLog(brokenDisk{log, from}, int64(len(log)), false, func(byte, string, entry) {})
			require.Error(t, err, from)
		}
	}
}

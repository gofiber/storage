package parquet

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
)

// crashCopy copies the folder of a store as it is now, which is what a killed process leaves behind, and returns the
// path of the file in the copy. It keeps file writes out meanwhile: a kill sees one instant, a copy does not.
func crashCopy(t *testing.T, s *Storage) string {
	t.Helper()
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	dir := t.TempDir()
	require.NoError(t, os.CopyFS(dir, os.DirFS(filepath.Dir(s.path))))
	return filepath.Join(dir, filepath.Base(s.path))
}

// contents returns the live entries of a store.
func contents(s *Storage) map[string]string {
	got := map[string]string{}
	for i := range partCount {
		for _, r := range s.entries.part(nil, i, time.Now().UnixMicro()) {
			got[r.key] = string(r.value)
		}
	}
	return got
}

// snapshot returns what every file in a folder holds.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, name := range files(t, dir) {
		b, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		got[name] = string(b)
	}
	return got
}

func Test_Parquet_WriteThrough_SurvivesCrash(t *testing.T) {
	s := openTest(t, Config{})
	require.NoError(t, s.Set("a", []byte("in the file"), 0))
	require.NoError(t, s.Set("b", []byte("old"), 0))
	require.NoError(t, s.Flush())
	path := crashCopy(t, s)
	before, err := os.Stat(path)
	require.NoError(t, err)
	openTest(t, Config{Path: path})
	after, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after), "the log is empty, so the file has everything already")

	require.NoError(t, s.Set("b", []byte("new"), time.Millisecond)) // hides the old one, also once it has expired
	require.NoError(t, s.Set("c", []byte("in the log"), time.Hour))
	require.NoError(t, s.Set("d", []byte("deleted"), 0))
	require.NoError(t, s.Delete("d"))
	time.Sleep(2 * time.Millisecond)
	for _, off := range []bool{false, true} { // the option can change between two starts
		again := openTest(t, Config{Path: crashCopy(t, s), DisableWriteThrough: off})
		require.Equal(t, map[string]string{"a": "in the file", "c": "in the log"}, contents(again))
		_, err := os.Stat(again.path + ".wal")
		require.Equal(t, off, errors.Is(err, os.ErrNotExist))
	}
}

func init() { children["counts"] = childCounts }

// childCounts has eight callers. Each counts up a key of its own, and prints the key and the number once a call has
// returned.
func childCounts() {
	s := New(Config{Path: os.Getenv("PARQUET_PATH"), FlushInterval: 3 * time.Millisecond})
	for g := range 8 {
		go func() {
			v, _ := s.Get(fmt.Sprint(g))
			n, _ := strconv.Atoi(string(v))
			for {
				n++
				if err := s.Set(fmt.Sprint(g), []byte(strconv.Itoa(n)), 0); err != nil {
					panic(err)
				}
				fmt.Println(g, n)
			}
		}()
	}
	select {}
}

// The real thing: a process is killed again and again, as it changes the store or as it recovers from the last kill.
func Test_Parquet_WriteThrough_RandomKills(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.parquet")
	confirmed := map[int]int{}
	for i := range 20 {
		cmd := child(t, "counts", "PARQUET_PATH="+path)
		out, err := cmd.StdoutPipe()
		require.NoError(t, err)
		require.NoError(t, cmd.Start())
		kill := sync.OnceFunc(func() { // the first call to come starts the clock, however long a slow machine takes for it
			time.AfterFunc(rand.N(100*time.Millisecond), func() { _ = cmd.Process.Kill() })
		})
		if i%4 == 3 {
			kill()
		}
		for lines := bufio.NewScanner(out); lines.Scan(); kill() {
			var key, n int
			_, err := fmt.Sscan(lines.Text(), &key, &n)
			require.NoError(t, err, lines.Text())
			confirmed[key] = n
		}
		_ = cmd.Wait()
		require.NotContains(t, []int{2, 66}, cmd.ProcessState.ExitCode(), "a panic or a data race in the child")

		dir := t.TempDir() // a copy, so that the next child has to recover from what the kill has left
		require.NoError(t, os.CopyFS(dir, os.DirFS(filepath.Dir(path))))
		s := openTest(t, Config{Path: filepath.Join(dir, "test.parquet")})
		for key, n := range confirmed {
			got, _ := strconv.Atoi(get(t, s, fmt.Sprint(key)))
			require.Contains(t, []int{n, n + 1}, got, "the last call may have been done, but not confirmed")
			confirmed[key] = got
		}
		require.NoError(t, s.Close())
	}
	require.NotEmpty(t, confirmed)
}

// recorder is a disk that adds every step to steps, such as "rename.wal", and fails at the one with the number bad. It leaves
// out chmod, which may fail.
func recorder(steps *[]string, bad int) disk {
	return testDisk{before: func(op, name string) error {
		if op == "chmod" {
			return nil
		}
		if op != "syncdir" {
			op += strings.TrimPrefix(name, "test.parquet")
		}
		if *steps = append(*steps, op); len(*steps) == bad {
			return fmt.Errorf("step %d fails", bad)
		}
		return nil
	}}
}

// summary leaves out what Test_Parquet_File_Steps has, that is how the temporary file is written.
func summary(steps []string) string {
	return strings.Join(slices.Compact(slices.DeleteFunc(steps, func(step string) bool {
		return strings.HasSuffix(step, ".tmp") && step != "rename.tmp" && step != "remove.tmp"
	})), " ")
}

// The order of the steps decides what a crash can take back. The log is replaced ahead of the copy, and the older one is
// deleted when the new file is there for good.
func Test_Parquet_WriteThrough_Steps(t *testing.T) {
	const write = "close.wal rename.wal syncdir create.wal write.wal sync.wal syncdir rename.tmp syncdir remove.wal.prev"
	var steps []string
	s := openTest(t, Config{}, func(o *options) { o.disk = recorder(&steps, 0) })
	require.NoError(t, s.Set("a", []byte("1"), 0))
	steps = nil
	require.NoError(t, s.Flush())
	require.Equal(t, write, summary(steps))
	require.NoError(t, s.Set("a", []byte("2"), 0))
	steps = nil
	require.NoError(t, s.Close())
	require.Equal(t, write+" close.wal remove.wal.prev syncdir remove.wal syncdir", summary(steps))
}

// Behind a crash, New syncs the log before a file has its records, and deletes the older one first. It syncs the folder at
// the end, because it must not show what a power cut can still change. Whatever step fails, no entry is lost, and no file
// stays open.
func Test_Parquet_WriteThrough_EveryStepOfNew(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(-1)) // the collector closes files that were left open
	failing := false
	s := openTest(t, Config{}, func(o *options) {
		o.disk = testDisk{before: func(op, name string) error {
			if failing && op == "rename" && name == "test.parquet.tmp" {
				return errors.New("not now")
			}
			return nil
		}}
	})
	for _, value := range []string{"1", "2", "3"} { // for the file, the older log and the newer one
		require.NoError(t, s.Set("all", []byte(value), 0))
		require.NoError(t, s.Set(value, []byte("x"), 0))
		if value != "3" {
			require.Equal(t, failing, s.Flush() != nil)
			failing = true
		}
	}
	const replay = "syncfile.wal rename.tmp syncdir remove.wal.prev syncdir remove.wal syncdir remove.tmp syncdir"
	const start = " create.wal write.wal sync.wal syncdir"
	for want, cfg := range map[string]Config{
		replay + start:                         {},
		replay:                                 {DisableWriteThrough: true},
		replay + " rename.tmp syncdir" + start: {Reset: true},
	} {
		for bad := 1; ; bad++ {
			cfg.Path = crashCopy(t, s)
			var steps []string
			o, openFiles := defaultOptions(), descriptors()
			o.disk = recorder(&steps, bad)
			opened, err := open(configDefault(cfg), o)
			if len(steps) < bad { // all of them went well
				require.NoError(t, err)
				require.Equal(t, want, summary(steps))
				require.Equal(t, cfg.Reset, len(contents(opened)) == 0)
				_ = opened.Close()
				break
			}
			require.ErrorContains(t, err, fmt.Sprintf("step %d fails", bad))
			require.Equal(t, openFiles, descriptors(), err)
			got := contents(openTest(t, Config{Path: cfg.Path}))
			if !cfg.Reset || len(got) > 0 { // all entries or none
				require.Equal(t, map[string]string{"all": "3", "1": "x", "2": "x", "3": "x"}, got, err)
			}
		}
	}
}

// A change gets its record while its part is locked, or another one could come in between, and the log would have the two in
// another order than memory. It returns once the log is synced, and no reader waits for the disk meanwhile.
func Test_Parquet_WriteThrough_EveryChange(t *testing.T) {
	var s *Storage
	var syncs atomic.Int64
	d := testDisk{before: func(op, name string) error {
		if s != nil && name == "test.parquet.wal" {
			for i := range s.entries.parts {
				if !s.entries.parts[i].mu.TryRLock() {
					t.Error("readers wait for the disk")
					return nil
				}
				s.entries.parts[i].mu.RUnlock()
			}
			if op == "sync" {
				time.Sleep(time.Millisecond)
				syncs.Add(1)
			}
		}
		return nil
	}}
	s = openTest(t, Config{}, func(o *options) { o.disk = d })
	for i, change := range []func() error{
		func() error { return s.Set("a", []byte("1"), 0) },
		func() error { return s.Delete("a") },
		func() error { return s.Delete("a") }, // it is not there, but the earlier Delete may not be synced yet
		s.Reset,
	} {
		before, done := syncs.Load(), make(chan error, 1)
		s.log.mu.Lock() // the change waits for this with its record
		go func() { done <- change() }()
		someoneWaitsIn(t, "Mutex.Lock")
		free := s.entries.of("a").mu.TryLock()
		if free {
			s.entries.of("a").mu.Unlock()
		}
		s.log.mu.Unlock()
		require.NoError(t, <-done, i)
		require.False(t, free, i)
		require.Equal(t, before+1, syncs.Load(), "change %d returned before the log was synced", i)
	}
}

// However many calls change the same keys at once, and whatever file writes come in between, the log ends as memory does.
func Test_Parquet_WriteThrough_SameKeys(t *testing.T) {
	for round := range 20 {
		s := openTest(t, Config{FlushInterval: 5 * time.Millisecond})
		var wg sync.WaitGroup
		for g := range 8 {
			wg.Go(func() {
				for i := range 40 {
					key := fmt.Sprint("k", i%3)
					err := s.Set(key, []byte(fmt.Sprint(round, g, i)), 0)
					if i%7 == g%7 {
						err = errors.Join(err, s.Delete(key))
					}
					if g == 0 && i%13 == 12 {
						err = errors.Join(err, s.Reset())
					}
					if err != nil {
						t.Error(err)
					}
				}
			})
		}
		wg.Wait()
		require.Equal(t, contents(s), contents(openTest(t, Config{Path: crashCopy(t, s)})))
		require.NoError(t, s.Close())
	}
}

func Test_Parquet_WriteThrough_DamagedLog(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	s := openTest(t, Config{})
	for i := range 3 {
		require.NoError(t, s.Set("k", []byte(fmt.Sprint("value", i)), 0))
	}
	path := crashCopy(t, s)
	whole, err := os.ReadFile(path + ".wal")
	require.NoError(t, err)
	short := whole[:len(whole)-3]
	require.NoError(t, os.WriteFile(path+".wal", short, 0o600))
	require.Equal(t, map[string]string{"k": "value1"}, contents(openTest(t, Config{Path: path})), "a write that was interrupted")
	require.Contains(t, logged.String(), "parquet: "+path+".wal: the last write was interrupted, skipped ")

	for name, log := range map[string][]byte{
		".wal":      bytes.Replace(whole, []byte("value1"), []byte("value?"), 1),
		".wal.prev": short, // it was synced to its end before a newer log was started
	} {
		for _, cfg := range []Config{{}, {Reset: true}, {DisableWriteThrough: true}} {
			cfg.Path = crashCopy(t, s)
			require.NoError(t, os.Remove(cfg.Path+".wal"))
			require.NoError(t, os.WriteFile(cfg.Path+name, log, 0o600))
			require.NoError(t, os.WriteFile(cfg.Path+".tmp", []byte("may be the only good copy"), 0o600))
			before := snapshot(t, filepath.Dir(cfg.Path))
			_, err := open(configDefault(cfg), defaultOptions())
			require.ErrorIs(t, err, errDamagedLog)
			require.ErrorContains(t, err, cfg.Path+name)
			require.Equal(t, before, snapshot(t, filepath.Dir(cfg.Path)), "every file stays as it was")
		}
	}
}

// The file needs the most space, so a full disk usually meets it first and the log later. Changes are refused then until a
// file write has put the log back in order.
func Test_Parquet_WriteThrough_FullDisk(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	full, fileFull, logFull := errors.New("no space left on device"), false, false
	d := testDisk{before: func(op, name string) error {
		if op == "write" && (fileFull && name == "test.parquet.tmp" || logFull && name == "test.parquet.wal") {
			return full
		}
		return nil
	}}
	s := openTest(t, Config{}, func(o *options) { o.disk = d })
	survives := func(want map[string]string) {
		t.Helper()
		require.Subset(t, contents(openTest(t, Config{Path: crashCopy(t, s)})), want)
	}
	require.NoError(t, s.Set("a", []byte("1"), 0))
	require.NoError(t, s.Flush())
	require.NoError(t, s.Set("b", []byte("2"), 0))
	fileFull = true
	require.ErrorIs(t, s.Flush(), full)
	require.NoError(t, s.Set("b", []byte("2"), 0), "the log still has room")
	logFull = true
	require.ErrorIs(t, s.Set("c", []byte("3"), 0), full)
	require.EqualError(t, s.Set("d", []byte("4"), 0), "parquet: write "+s.path+".wal: no space left on device; writes are refused until the log can be written")
	require.ErrorIs(t, s.Delete("a"), full)
	require.ErrorIs(t, s.Reset(), full)
	require.Empty(t, get(t, s, "d"), "refused before memory changed")
	require.Equal(t, "1", get(t, s, "a"), "reads go on")
	require.ErrorIs(t, s.Flush(), full)
	survives(map[string]string{"a": "1", "b": "2"})

	fileFull = false
	require.ErrorIs(t, s.Flush(), full, "the file is there, but no new log")
	require.Empty(t, logged.String())
	logFull = false
	s.dirty.Store(false) // the log is reason enough for a file write
	require.NoError(t, s.Flush())
	require.Contains(t, logged.String(), "parquet: write "+s.path+".wal: no space left on device; writes work again\n")
	require.NoError(t, s.Set("e", []byte("5"), 0))
	survives(map[string]string{"a": "1", "b": "2", "e": "5"})
}

// What is recorded while the file is copied may be in the copy, so the log must have it before the file takes its place.
// What is recorded behind that is not, so the log has to stay if it fails then.
func Test_Parquet_WriteThrough_ChangesDuringAFileWrite(t *testing.T) {
	log.SetOutput(new(bytes.Buffer)) // FullDisk has what the driver says once writes work again
	defer log.SetOutput(os.Stderr)
	var s *Storage
	var early *commit
	full, failing, first := errors.New("no space left on device"), false, true
	d := testDisk{before: func(op, name string) error {
		switch op + " " + name {
		case "create test.parquet.tmp":
			if first {
				early, _ = s.log.add(encodeRecord(opDelete, "early", entry{})) // its call has not got further yet
			}
		case "rename test.parquet.tmp":
			if first {
				first = false
				select {
				case <-early.done:
				default:
					t.Error("the file runs ahead of the log")
				}
				require.NoError(t, s.Set("late", []byte("2"), 0))
				failing = true
				require.ErrorIs(t, s.Set("too late", []byte("3"), 0), full)
				failing = false
			}
		case "write test.parquet.wal":
			if failing {
				return full
			}
		}
		return nil
	}}
	s = openTest(t, Config{}, func(o *options) { o.disk = d })
	require.NoError(t, s.Set("a", []byte("1"), 0))
	require.NoError(t, s.Flush())
	require.NotContains(t, readAll(t, s.path), "late")
	require.Subset(t, contents(openTest(t, Config{Path: crashCopy(t, s)})), map[string]string{"a": "1", "late": "2"})
	require.NoError(t, s.Flush())
	require.NoError(t, s.Set("b", []byte("4"), 0), "the log is in order again")
}

// An older log that cannot be deleted does no harm, so writes go on. The next file write tries again.
func Test_Parquet_WriteThrough_OlderLogStays(t *testing.T) {
	busy, failing := errors.New("used by another process"), true
	d := testDisk{before: func(op, name string) error {
		if failing && op == "remove" && name == "test.parquet.wal.prev" {
			return busy
		}
		return nil
	}}
	s := openTest(t, Config{}, func(o *options) { o.disk = d })
	for _, value := range []string{"1", "2"} {
		require.NoError(t, s.Set("a", []byte(value), 0))
		require.EqualError(t, s.Flush(), "parquet: remove "+s.path+".wal.prev: used by another process")
		require.Equal(t, map[string]string{"a": value}, contents(openTest(t, Config{Path: crashCopy(t, s)})))
	}
	failing = false
	require.NoError(t, s.Flush())
	require.NoFileExists(t, s.path+".wal.prev")
}

func Test_Parquet_WriteThrough_HugeKey(t *testing.T) {
	s := openTest(t, Config{})
	key, before := make([]byte, maxEntryBytes+1), s.log.size()
	require.NoError(t, s.Delete(unsafe.String(&key[0], len(key))))
	require.Equal(t, before, s.log.size(), "no entry can have this key, and a replay would take its record for damage")
}

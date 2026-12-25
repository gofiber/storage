package parquet

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// openTest opens a store in a folder of its own and closes it when the test ends. What the driver does by itself after ten
// seconds stays out of a test that does not ask for it, because on a slow machine it could come at any moment.
func openTest(t *testing.T, cfg Config, change ...func(*options)) *Storage {
	t.Helper()
	if cfg.Path == "" {
		cfg.Path = filepath.Join(t.TempDir(), "test.parquet")
	}
	cfg.FlushInterval, cfg.GCInterval = cmp.Or(cfg.FlushInterval, time.Hour), cmp.Or(cfg.GCInterval, time.Hour)
	o := defaultOptions()
	o.retry = time.Hour
	for _, f := range change {
		f(&o)
	}
	s, err := open(configDefault(cfg), o)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// patience is how long a test waits for what has to happen. A slow machine may need it, because CI reruns no test. Only a
// test that fails takes that long.
const patience = 30 * time.Second

func inBothModes(t *testing.T, test func(t *testing.T, cfg Config)) {
	t.Helper()
	for _, off := range []bool{false, true} {
		t.Run(fmt.Sprintf("DisableWriteThrough=%v", off), func(t *testing.T) { test(t, Config{DisableWriteThrough: off}) })
	}
}

// someoneWaitsIn returns once a goroutine waits in a method of the package sync, such as "RWMutex.Lock". Go gives that as
// the reason in a dump of all stacks.
func someoneWaitsIn(t *testing.T, method string) {
	t.Helper()
	dump := make([]byte, 1<<20)
	require.Eventually(t, func() bool {
		return bytes.Contains(dump[:runtime.Stack(dump, true)], []byte("[sync."+method))
	}, patience, time.Millisecond, "nobody waits in sync."+method)
}

func get(t *testing.T, s *Storage, key string) string {
	t.Helper()
	v, err := s.Get(key)
	require.NoError(t, err)
	return string(v)
}

// The methods of storage.Storage; the root module is not a dependency of the drivers.
var _ interface {
	GetWithContext(ctx context.Context, key string) ([]byte, error)
	Get(key string) ([]byte, error)
	SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error
	Set(key string, val []byte, exp time.Duration) error
	DeleteWithContext(ctx context.Context, key string) error
	Delete(key string) error
	ResetWithContext(ctx context.Context) error
	Reset() error
	Close() error
} = (*Storage)(nil)

func Test_Parquet_New(t *testing.T) {
	t.Chdir(t.TempDir())
	s := New()
	require.NoError(t, s.Set("a", []byte("1"), 0))
	require.NoError(t, s.Close())
	require.Contains(t, readAll(t, "fiber.parquet"), "a")
	require.NoError(t, New(Config{Path: "sub/other.parquet"}).Close())
	require.NoFileExists(t, "sub/other.parquet", "nothing changed, so nothing was written")
	require.Panics(t, func() { New(Config{Path: "new/test.parquet", Columns: []Column{{Name: "key"}}}) })
	require.NoDirExists(t, "new")
}

func Test_Parquet_Operations(t *testing.T) {
	inBothModes(t, func(t *testing.T, cfg Config) {
		s := openTest(t, cfg)
		key, val := []byte("a"), []byte("1") // Fiber hands out strings over buffers that it uses again
		require.NoError(t, s.Set(unsafe.String(&key[0], len(key)), val, 0))
		key[0], val[0] = 'x', 'x'
		v, err := s.Get("a")
		require.NoError(t, err)
		require.Equal(t, "1", string(v))
		v[0] = 'x'
		require.Equal(t, "1", get(t, s, "a"), "Get returns a copy")
		v, err = s.Get("missing")
		require.NoError(t, err)
		require.Nil(t, v)

		require.NoError(t, s.Set("a", []byte("2"), -time.Second), "no expiration")
		require.NoError(t, s.Set("a", nil, 0))
		require.NoError(t, s.Set("", []byte("x"), 0))
		require.NoError(t, s.Delete(""))
		require.NoError(t, s.Delete("missing"))
		require.Equal(t, map[string]string{"a": "2"}, contents(s), "an empty key or value is ignored")
		require.NoError(t, s.Set("b", []byte("3"), 0))
		require.NoError(t, s.Delete("a"))
		require.Equal(t, map[string]string{"b": "3"}, contents(s))

		require.NoError(t, s.Set("b", []byte("4"), time.Hour))
		require.Equal(t, "4", get(t, s, "b"))
		require.NoError(t, s.Set("b", []byte("5"), time.Millisecond))
		time.Sleep(2 * time.Millisecond)
		require.Empty(t, get(t, s, "b"), "gone at its deadline, not once it is collected")
	})
}

func Test_Parquet_ContextAndClose(t *testing.T) {
	inBothModes(t, func(t *testing.T, cfg Config) {
		s := openTest(t, cfg)
		calls := func(ctx context.Context) []error {
			_, err := s.GetWithContext(ctx, "a")
			return []error{err, s.SetWithContext(ctx, "b", []byte("2"), 0), s.DeleteWithContext(ctx, "a"), s.ResetWithContext(ctx)}
		}
		require.NoError(t, s.Set("a", []byte("1"), 0))
		cancelled, cancel := context.WithCancel(t.Context())
		cancel()
		for _, err := range calls(cancelled) {
			require.ErrorIs(t, err, context.Canceled)
		}
		require.Equal(t, map[string]string{"a": "1"}, contents(s))
		require.NoError(t, errors.Join(calls(t.Context())...))
		require.Empty(t, contents(s))
		require.NoError(t, s.Close())
		require.NoError(t, s.Close())
		for _, err := range append(calls(t.Context()), s.Set("", nil, 0), s.Flush()) {
			require.ErrorIs(t, err, ErrClosed)
		}
	})
}

// An app can lower the limit without losing an entry. It can still read and delete those that are larger.
func Test_Parquet_MaxEntrySize(t *testing.T) {
	s := openTest(t, Config{})
	stored := map[string]string{"small": "1", "large": "a value over the limit", "a key over the limit": "2"}
	for key, value := range stored {
		require.NoError(t, s.Set(key, []byte(value), 0))
	}
	s = openTest(t, Config{Path: crashCopy(t, s), MaxEntrySize: 10}) // which has them from the log
	require.NoError(t, s.Set("abc", []byte("1234567"), 0), "exactly the limit")
	before := s.log.size()
	for key, value := range map[string]string{"abc": "12345678", "abcdefghij": "1"} {
		require.EqualError(t, s.Set(key, []byte(value), 0), "parquet: "+s.path+": an entry of 11 bytes is larger than Config.MaxEntrySize, which is 10")
	}
	require.Equal(t, before, s.log.size(), "the log has no record of them")
	require.NoError(t, s.Close())
	s = openTest(t, Config{Path: s.path, MaxEntrySize: 10}) // and from the file
	require.Subset(t, contents(s), stored)
	for key := range stored {
		require.NoError(t, s.Delete(key))
	}
	require.Equal(t, map[string]string{"abc": "1234567"}, contents(openTest(t, Config{Path: crashCopy(t, s)})), "deleted for good")
}

func Test_Parquet_Restart(t *testing.T) {
	inBothModes(t, func(t *testing.T, cfg Config) {
		cfg.MaxEntrySize = 1 << 30
		s, large := openTest(t, cfg), noise(5<<20)
		cfg.Path = s.path
		want := map[string]string{"raw\xff\x00": "raw", "huge": string(large)}
		for i := range 50 {
			want[strconv.Itoa(i)] = string(large[i*100_000 : (i+1)*100_000])
		}
		for key, value := range want {
			require.NoError(t, s.Set(key, []byte(value), time.Hour))
		}
		require.NoError(t, s.Set("deleted", []byte("x"), 0))
		require.NoError(t, s.Flush())
		require.NoError(t, s.Delete("deleted"))
		before, _ := s.entries.get("raw\xff\x00")
		require.NoError(t, s.Close())
		require.Equal(t, []string{"test.parquet", "test.parquet.lock"}, files(t, filepath.Dir(s.path)))

		s = openTest(t, cfg)
		require.True(t, maps.Equal(want, contents(s)))
		after, _ := s.entries.get("raw\xff\x00")
		require.Equal(t, before, after, "value, creation time and deadline")
		require.NoError(t, s.Reset())
		require.Equal(t, cfg.DisableWriteThrough, len(readAll(t, s.path)) == 0, "without a log, Reset writes the empty file before it returns")
		require.NoError(t, s.Set("b", []byte("2"), 0))
		require.NoError(t, s.Close())
		require.Equal(t, map[string]string{"b": "2"}, contents(openTest(t, cfg)))
	})
}

// Opening a file is no reason to write it again, unless it has expired entries, or there are columns that it may not have.
func Test_Parquet_Reopened(t *testing.T) {
	live, expired := row{key: "live", entry: entry{value: []byte(`{"n":7}`)}}, row{key: "expired", entry: entry{value: []byte("2"), expires: 1}}
	for name, tc := range map[string]struct {
		cfg     Config
		rows    []row
		want    int // entries
		rewrite bool
	}{
		"the same":      {Config{}, []row{live}, 1, false},
		"expired entry": {Config{}, []row{live, expired}, 1, true},
		"columns":       {Config{Columns: []Column{{Name: "n", Type: Int}}}, []row{live}, 1, true},
		"reset":         {Config{Reset: true}, []row{live}, 0, true},
	} {
		tc.cfg.Path = filepath.Join(t.TempDir(), "test.parquet")
		require.NoError(t, writeFile(osDisk{}, tc.cfg.Path, fileColumns(nil), rowsOf(tc.rows...)))
		before, err := os.Stat(tc.cfg.Path)
		require.NoError(t, err)
		s := openTest(t, tc.cfg)
		_, ok := s.entries.get("expired")
		require.False(t, ok, "it takes no memory")
		require.NoError(t, s.Close())
		after, err := os.Stat(s.path)
		require.NoError(t, err)
		require.Equal(t, tc.rewrite, !os.SameFile(before, after), name)
		require.Len(t, readAll(t, s.path), tc.want, name)
		require.Equal(t, len(tc.cfg.Columns) > 0, schemaIn(t, s.path).HasField("n"), name)
	}
}

// A change that is made while the file is written goes into the next one.
func Test_Parquet_Flush(t *testing.T) {
	inBothModes(t, func(t *testing.T, cfg Config) {
		var s *Storage
		writes := 0
		s = openTest(t, cfg, func(o *options) {
			o.disk = testDisk{before: func(op, name string) error {
				if op != "close" || name != "test.parquet.tmp" { // every entry has been copied by then
					return nil
				}
				if writes++; writes == 1 {
					return s.Set("late", []byte("2"), 0)
				}
				return nil
			}}
		})
		require.NoError(t, s.Set("a", []byte("1"), 0))
		require.NoError(t, s.Flush())
		require.NotContains(t, readAll(t, s.path), "late")
		require.NoError(t, s.Flush())
		require.Contains(t, readAll(t, s.path), "late")
		require.NoError(t, s.Flush())
		require.Equal(t, 2, writes, "nothing has changed since")

		require.NoError(t, s.Set("short", []byte("3"), time.Millisecond))
		time.Sleep(2 * time.Millisecond)
		require.NoError(t, s.Flush())
		require.NotContains(t, readAll(t, s.path), "short", "an expired entry is not written, collected or not")
	})
}

// A file write clears dirty before it copies. So a change must not set it until it has the lock of its part, or the write
// could clear it and still copy the part as it was.
func Test_Parquet_DirtyUnderTheLock(t *testing.T) {
	inBothModes(t, func(t *testing.T, cfg Config) {
		s := openTest(t, cfg)
		part, done := s.entries.of("a"), make(chan error, 1)
		part.mu.Lock()
		go func() { done <- s.Set("a", []byte("1"), 0) }()
		someoneWaitsIn(t, "Mutex.Lock")
		early := s.dirty.Load()
		part.mu.Unlock()
		require.NoError(t, <-done)
		require.False(t, early)
		require.True(t, s.dirty.Load())
	})
}

func Test_Parquet_Due(t *testing.T) {
	begin := time.Now()
	s := openTest(t, Config{}, func(o *options) { o.retry, o.largeLog = time.Minute, 1000 })
	s.collect()
	require.False(t, s.dirty.Load(), "nothing has expired")
	s.flushMu.Lock() // keeps the loop out
	require.False(t, s.tried.Before(begin), "the first interval starts with the store")
	for name, tc := range map[string]struct {
		dirty, broken bool
		log, file     int64 // bytes
		want          time.Duration
	}{
		"nothing changed":                    {},
		"a change":                           {dirty: true, log: 1000, want: time.Hour},
		"the log is large":                   {dirty: true, log: 1001, want: time.Minute},
		"but not larger than the file":       {dirty: true, log: 5000, file: 5000, want: time.Hour},
		"writes are refused until the write": {broken: true, want: time.Minute},
	} {
		require.NoError(t, os.WriteFile(s.path, make([]byte, tc.file), 0o600))
		s.log.synced, s.log.broken = tc.log, nil
		if tc.broken {
			s.log.broken = errors.New("broken")
		}
		s.dirty.Store(tc.dirty)
		s.cfg.FlushInterval = time.Hour
		require.False(t, s.due(s.tried.Add(tc.want-1)), name)
		require.Equal(t, tc.want > 0, s.due(s.tried.Add(cmp.Or(tc.want, 24*time.Hour))), name)
		s.cfg.FlushInterval = time.Second
		require.Equal(t, tc.want > 0, s.due(s.tried.Add(time.Second)), "%s: a shorter interval counts", name)
	}
	s.cfg.FlushInterval = time.Hour
	s.log.broken, s.log.synced = nil, headerSize
	s.dirty.Store(true)
	s.flushMu.Unlock()
	s.flushIfDue()
	require.True(t, s.dirty.Load(), "it is not due")
	s.flushMu.Lock()
	s.tried = s.tried.Add(-time.Hour)
	s.flushMu.Unlock()
	require.Eventually(t, func() bool { return !s.dirty.Load() }, patience, 10*time.Millisecond, "the loop looks every second, however long the interval is")
}

// All five rounds have one limit. With one for each, loops that run every ten seconds would pass, whatever the interval is.
func Test_Parquet_InTheBackground(t *testing.T) {
	inBothModes(t, func(t *testing.T, cfg Config) {
		cfg.FlushInterval, cfg.GCInterval = 20*time.Millisecond, 10*time.Millisecond
		s, begin := openTest(t, cfg), time.Now()
		for i := range 5 {
			value := strconv.Itoa(i)
			require.NoError(t, s.Set("a", []byte(value), 0))
			require.NoError(t, s.Set("short", []byte(value), 30*time.Millisecond))
			require.Eventually(t, func() bool {
				_, there := s.entries.get("short")
				got := readAll(t, s.path)
				return !there && len(got) == 1 && string(got["a"].value) == value
			}, patience-time.Since(begin), 5*time.Millisecond, "neither the file nor memory is kept up to date")
		}
	})
}

func Test_Parquet_Locked(t *testing.T) {
	s := openTest(t, Config{})
	require.NoError(t, s.Set("a", []byte("1"), 0))
	require.NoError(t, os.WriteFile(s.path+".tmp", []byte("half a file"), 0o600))
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(filepath.Dir(s.path), link))
	before := descriptors()
	for _, path := range []string{s.path, filepath.Join(link, "test.parquet")} {
		_, err := open(configDefault(Config{Path: path}), defaultOptions())
		require.ErrorContains(t, err, "parquet: lock "+s.path+".lock: in use")
	}
	require.Equal(t, before, descriptors())
	require.FileExists(t, s.path+".tmp", "the storage that has the lock may be writing it")
	require.NoError(t, s.Close())
	require.Equal(t, "1", get(t, openTest(t, Config{Path: s.path}), "a"))
	require.NoFileExists(t, s.path+".tmp", "a killed process left it")
}

// The last write can take long. Until it has ended, no other storage gets the file and a second Close waits. All other calls
// are refused at once.
func Test_Parquet_DuringTheLastWrite(t *testing.T) {
	writing, goOn := make(chan struct{}), make(chan struct{})
	s := openTest(t, Config{}, func(o *options) {
		o.disk = testDisk{before: func(op, name string) error {
			if op == "rename" && name == "test.parquet.tmp" {
				close(writing)
				<-goOn
			}
			return nil
		}}
	})
	require.NoError(t, s.Set("a", []byte("1"), 0))
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- s.Close() }()
	<-writing
	_, err := s.Get("a")
	require.ErrorIs(t, err, ErrClosed)
	_, err = open(configDefault(Config{Path: s.path}), defaultOptions())
	require.ErrorContains(t, err, "in use")
	go func() { second <- s.Close() }()
	require.Never(t, func() bool { return len(second) > 0 }, 50*time.Millisecond, time.Millisecond)
	close(goOn)
	require.NoError(t, errors.Join(<-first, <-second))
}

// A process that the app is just starting has a copy of every open file, and a lock lasts as long as any copy.
func Test_Parquet_GivesTheLockBack(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a new process gets no copies there")
	}
	s := openTest(t, Config{})
	other := exec.Command("cat") // runs until its input ends
	other.ExtraFiles = []*os.File{s.lock}
	input, err := other.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, other.Start())
	defer func() { _ = errors.Join(input.Close(), other.Wait()) }()
	require.NoError(t, s.Close())
	openTest(t, Config{Path: s.path})
}

func Test_Parquet_OpenedAtTheSameTime(t *testing.T) {
	for range 30 {
		path := filepath.Join(t.TempDir(), "new", "test.parquet") // everyone finds the folder missing
		var opened atomic.Int64
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				s, err := open(configDefault(Config{Path: path}), defaultOptions())
				if err != nil {
					assert.ErrorContains(t, err, "in use")
					return
				}
				opened.Add(1)
				t.Cleanup(func() { _ = s.Close() })
			})
		}
		wg.Wait()
		require.Equal(t, int64(1), opened.Load())
	}
}

func Test_Parquet_LeavesForeignFilesAlone(t *testing.T) {
	cfg := Config{Path: filepath.Join(t.TempDir(), "test.parquet")}
	for _, cfg.Reset = range []bool{false, true} {
		for _, content := range [][]byte{otherFile(t), []byte("PAR1 damaged")} {
			before := map[string]string{"test.parquet": string(content), "test.parquet.tmp": "may be the only good copy", "test.parquet.lock": ""}
			for name, content := range before {
				require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(cfg.Path), name), []byte(content), 0o600))
			}
			require.Panics(t, func() { New(cfg) })
			require.Equal(t, before, snapshot(t, filepath.Dir(cfg.Path)))
		}
	}
	require.NoError(t, os.Remove(cfg.Path))
	openTest(t, cfg) // the lock was given back
}

func Test_Parquet_BadPath(t *testing.T) {
	dir := t.TempDir()
	in := func(path ...string) string { return filepath.Join(append([]string{dir}, path...)...) }
	require.NoError(t, os.WriteFile(in("file"), nil, 0o600))
	socket, err := net.Listen("unix", in("socket"))
	require.NoError(t, err)
	defer socket.Close()
	require.NoError(t, os.Symlink("missing/../loop", in("loop"))) // by name, it leads to itself
	tooLong := strings.Repeat("n", 2000)
	for _, path := range []string{dir, in("data") + "/", in("file", "x.parquet"), in("socket"), in("loop"), in("new", tooLong), in("new", tooLong, "x.parquet")} {
		_, err := open(configDefault(Config{Path: path}), defaultOptions())
		require.ErrorContains(t, err, path)
		require.NoFileExists(t, path+".lock")
	}
}

// Whatever leads to the file, the store writes the one that the system would, and replaces no link. For "..", the system
// goes up from where a link leads, also from where the working directory is. Shells put its name into $PWD, which can be
// that of a link.
func Test_Parquet_Path(t *testing.T) {
	home := t.TempDir()
	in := func(path string) string { return filepath.Join(home, filepath.FromSlash(path)) }
	for _, dir := range []string{"releases/42", "app", "deeper"} {
		require.NoError(t, os.MkdirAll(in(dir), 0o700))
	}
	links := map[string]string{"current": in("releases/42"), "deeper/app": in("app")}
	links["app/folder"], links["app/link.parquet"] = in("volume/data"), "../volume/data/x.parquet" // a volume that is still empty
	links["releases/42/shared"], links["app/up.parquet"] = in("app"), "folder/../up.parquet"
	for link, to := range links {
		require.NoError(t, os.Symlink(to, in(link)))
	}
	for path, want := range map[string]string{
		"x.parquet": "releases/42/x.parquet", "../x.parquet": "releases/x.parquet", "../new/x.parquet": "releases/new/x.parquet",
		in("app/link.parquet"): "volume/data/x.parquet", in("app/folder/x.parquet"): "volume/data/x.parquet",
		in("deeper/app/link.parquet"): "volume/data/x.parquet", in("app/up.parquet"): "volume/up.parquet",
		"shared/../y.parquet": "y.parquet", home + "/deeper/app/../z.parquet": "z.parquet",
	} {
		for range 2 { // the file is missing at first
			t.Chdir(in("current"))
			s := openTest(t, Config{Path: path})
			t.Chdir(home) // the folder that the store was opened in counts
			require.NoError(t, s.Set("a", []byte("1"), 0))
			require.NoError(t, s.Close())
			require.Contains(t, readAll(t, in(want)), "a", path)
		}
		require.NoError(t, os.RemoveAll(in("volume")))
	}
	for link, want := range links {
		to, err := os.Readlink(in(link))
		require.NoError(t, err)
		require.Equal(t, want, to)
	}
}

// A power cut can take back a new folder that is not synced, with all that is in it.
func Test_Parquet_NewFolders(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	require.NoError(t, os.MkdirAll(filepath.Join(home, "empty"), 0o700))
	try := func(path string, sync func(folder string) error) error {
		o := defaultOptions()
		o.disk = testDisk{before: func(op, name string) error {
			if op == "syncdir" {
				return sync(name)
			}
			return nil
		}}
		s, err := open(configDefault(Config{Path: filepath.Join(home, path)}), o)
		if err == nil {
			require.NoError(t, s.Close())
		}
		return err
	}
	var synced, second []string
	for _, failing := range []string{"home", "home", "a", "a", ""} {
		err := try("a/b/test.parquet", func(folder string) error {
			if folder == failing {
				return fs.ErrPermission
			}
			synced = append(synced, folder)
			return nil
		})
		require.Equal(t, failing == "", err == nil, failing)
	}
	require.Subset(t, synced, []string{"a", "home"})
	require.NoError(t, try("new/1.parquet", func(folder string) error {
		if folder != "home" {
			return nil
		}
		return try("new/2.parquet", func(folder string) error { second = append(second, folder); return nil })
	}))
	require.Contains(t, second, "home", "the first store has yet to sync it")
	require.NoError(t, try("empty/test.parquet", func(folder string) error {
		if folder == "home" {
			return fs.ErrPermission
		}
		return nil
	}), "the folder was there before, and the app may be unable to read the one above it")

	s := openTest(t, Config{Path: filepath.Join(home, "a", "b", "test.parquet")})
	if runtime.GOOS == "windows" {
		return // it has no such permissions
	}
	require.NoError(t, s.Set("a", []byte("1"), 0))
	require.NoError(t, s.Flush())
	for path, want := range map[string]os.FileMode{
		"a": 0o700, "a/b": 0o700, "a/b/test.parquet": 0o600, "a/b/test.parquet.lock": 0o600, "a/b/test.parquet.wal": 0o600,
	} {
		st, err := os.Stat(filepath.Join(home, path))
		require.NoError(t, err)
		require.Equal(t, want, st.Mode().Perm(), path)
	}
}

func Test_Parquet_FailedWrites(t *testing.T) {
	inBothModes(t, func(t *testing.T, cfg Config) {
		var logged bytes.Buffer
		log.SetOutput(&logged)
		defer log.SetOutput(os.Stderr)
		var failing atomic.Bool
		full, tried := errors.New("no space left on device"), make(chan time.Time, 1)
		cfg.FlushInterval = 20 * time.Millisecond
		s := openTest(t, cfg, func(o *options) {
			o.disk = testDisk{before: func(op, name string) error {
				if !failing.Load() || op != "create" || name != "test.parquet.tmp" {
					return nil
				}
				select {
				case tried <- time.Now():
				default:
				}
				return full
			}}
		})
		failing.Store(true)
		require.NoError(t, s.Set("a", []byte("1"), 0))
		require.ErrorIs(t, s.Flush(), full)
		require.Equal(t, "1", get(t, s, "a"))
		s.flushMu.Lock()
		require.False(t, s.tried.Before(<-tried), "the interval counts from the end of a write, also of one that failed")
		s.flushMu.Unlock()
		<-tried // by the loop
		failing.Store(false)
		require.Eventually(t, func() bool { return len(readAll(t, s.path)) == 1 }, patience, 5*time.Millisecond, "it tries again")

		failing.Store(true)
		require.NoError(t, s.Set("b", []byte("2"), 0))
		require.ErrorIs(t, s.Close(), full)
		require.NoError(t, s.Close(), "reported once")
		require.Contains(t, logged.String(), "parquet: write "+s.path+": no space left on device")
		cfg.Path = s.path
		again := contents(openTest(t, cfg))
		require.Equal(t, "1", again["a"])
		require.Equal(t, !cfg.DisableWriteThrough, again["b"] == "2", "with a log, Set had confirmed it")
	})
}

// The last write has every change that a call confirmed, and none that was refused.
func Test_Parquet_CloseDuringCalls(t *testing.T) {
	inBothModes(t, func(t *testing.T, cfg Config) {
		cfg.FlushInterval, cfg.GCInterval = time.Millisecond, time.Millisecond
		for range 10 {
			s := openTest(t, cfg)
			var mu sync.Mutex
			var wg sync.WaitGroup
			want, got := map[string]string{}, map[string]string{}
			for g := range 4 {
				wg.Go(func() {
					for i := 0; ; i++ {
						key, value := fmt.Sprint(g, "-", i%100), strconv.Itoa(i)
						err := s.Set(key, []byte(value), 0)
						if err == nil {
							mu.Lock()
							want[key] = value
							mu.Unlock()
							err = s.Delete(key)
						}
						if err != nil {
							assert.ErrorIs(t, err, ErrClosed)
							return
						}
						mu.Lock()
						delete(want, key)
						mu.Unlock()
					}
				})
			}
			time.Sleep(5 * time.Millisecond)
			require.NoError(t, s.Close())
			wg.Wait()
			for key, e := range readAll(t, s.path) {
				got[key] = string(e.value)
			}
			require.Equal(t, want, got)
		}
	})
}

// Once Close has returned, another storage may have the file, so nothing may go on in the background.
func Test_Parquet_CloseWaitsForTheLoops(t *testing.T) {
	s := openTest(t, Config{GCInterval: time.Millisecond})
	first, closed := s.entries.parts[0], make(chan error, 1)
	first.mu.RLock() // the collector stops here until this is unlocked
	someoneWaitsIn(t, "RWMutex.Lock")
	go func() { closed <- s.Close() }()
	assert.Never(t, func() bool { return len(closed) > 0 }, 50*time.Millisecond, time.Millisecond)
	first.mu.RUnlock()
	require.NoError(t, <-closed)
}

// Without a log, a Reset waits for a file write that is under way. Get, Set and Delete go on meanwhile. Close comes
// behind the Reset and lets no other call in from then on, so the Reset must not depend on getting in again.
func Test_Parquet_CloseWaitsForReset(t *testing.T) {
	s := openTest(t, Config{DisableWriteThrough: true})
	require.NoError(t, s.Set("a", []byte("1"), 0))
	require.NoError(t, s.Flush())
	s.flushMu.Lock() // as a file write does until it has ended
	done := make(chan error, 2)
	go func() { done <- s.Reset() }()
	require.Eventually(t, func() bool {
		free := s.life.TryLock()
		if free {
			s.life.Unlock()
		}
		return !free
	}, patience, time.Millisecond, "the Reset does not come in")
	time.Sleep(20 * time.Millisecond)
	require.Equal(t, "1", get(t, s, "a"), "memory changes only behind the file write")
	require.NoError(t, errors.Join(s.Set("b", []byte("2"), 0), s.Delete("a")))
	go func() { done <- s.Close() }()
	time.Sleep(20 * time.Millisecond) // for Close to come in
	s.flushMu.Unlock()
	require.NoError(t, errors.Join(<-done, <-done))
	require.Empty(t, readAll(t, s.path), "the Reset came last")
}

// leavesNothingBehind opens a store, uses it and closes it again and again. No goroutine, open file or thread may be left.
func leavesNothingBehind(t *testing.T, cfg Config, use func(s *Storage)) {
	t.Helper()
	defer debug.SetGCPercent(debug.SetGCPercent(-1)) // the collector closes files that were left open
	cfg.Path = filepath.Join(t.TempDir(), "test.parquet")
	cycle := func() {
		s := openTest(t, cfg)
		use(s)
		require.NoError(t, s.Close())
	}
	cycle()
	goroutines, open, running := runtime.NumGoroutine(), descriptors(), threads()
	for range 30 {
		cycle()
	}
	// Eventually runs its condition in a goroutine of its own. Go starts threads as it needs them, up to about one for each
	// processor. A DataFusion keeps as many until it is closed, so 30 of them would stand out.
	require.Eventually(t, func() bool {
		return runtime.NumGoroutine() <= goroutines+1 && descriptors() <= open && threads() < running+10*runtime.GOMAXPROCS(0)
	}, patience, 10*time.Millisecond)
}

func Test_Parquet_LeavesNothingBehind(t *testing.T) {
	inBothModes(t, func(t *testing.T, cfg Config) {
		leavesNothingBehind(t, cfg, func(s *Storage) { require.NoError(t, s.Set("a", []byte("1"), 0)) })
	})
}

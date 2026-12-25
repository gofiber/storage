package parquet

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// maxEntryBytes is the most that Config.MaxEntrySize can be. Parquet cannot hold a
// value of 2 GB, and one such entry would make every later write fail.
const maxEntryBytes = 1 << 30

// ErrClosed is returned by every method that is called after Close, except by Close itself,
// which returns nil, and by Conn, which returns the same database as before. That is closed
// as well and has an error of its own.
var ErrClosed = errors.New("parquet: storage is closed")

// options are what tests change.
type options struct {
	disk     disk
	retry    time.Duration // how soon a file write follows after the log has failed
	largeLog int64         // a log larger than this is a reason for a file write
}

func defaultOptions() options {
	return options{disk: osDisk{}, retry: 10 * time.Second, largeLog: 64 << 20}
}

// Storage keeps its entries in memory and saves them to one Parquet file. Unless
// Config.DisableWriteThrough is set, a change is also on disk, in a log, once Set,
// Delete or Reset has returned. If one of them fails because the disk does, its change
// may or may not last, and later ones are refused until the log can be written again.
type Storage struct {
	cfg     Config
	opts    options
	path    string // absolute, with links resolved
	lock    *os.File
	entries *entries
	log     *wal    // nil with DisableWriteThrough
	table   *table  // the entries as SQL sees them
	db      *sql.DB // what Conn returns

	// dirty says that something changed since the last file write. A write clears it
	// and then copies the parts, each under its lock. Every change has to be in that
	// file or leave dirty set. So calls set it while they hold the lock of the part:
	// set before that, a write could clear it and still copy the part as it was. The
	// collector sets it without the lock, but after its change: a write that missed
	// the change has cleared dirty before.
	dirty atomic.Bool

	flushMu sync.Mutex // one file write at a time; guards tried
	tried   time.Time  // when the last write ended, or the store was opened

	// Every call holds life for reading. Close takes it for writing to set closed,
	// which waits for the calls that have begun and refuses later ones. A call must
	// not take it twice: once Close waits, the second time would wait for it forever.
	life   sync.RWMutex
	closed bool

	closeOnce sync.Once
	stop      chan struct{} // closed to end the loops
	loops     sync.WaitGroup
}

// New opens the file, or starts with an empty storage if there is none. It panics
// if it cannot, for example because another storage uses the file, because the file or
// a log beside it is damaged, or because this driver did not write the file.
func New(config ...Config) *Storage {
	s, err := open(configDefault(config...), defaultOptions())
	if err != nil {
		panic(err)
	}
	return s
}

// open expects a config that has its defaults.
func open(cfg Config, o options) (s *Storage, err error) {
	if err := checkColumns(cfg.Columns); err != nil {
		return nil, err
	}
	if strings.HasSuffix(filepath.ToSlash(cfg.Path), "/") {
		return nil, fmt.Errorf("parquet: %s names a folder, not a file", cfg.Path)
	}
	path, err := resolve(cfg.Path)
	if err != nil {
		return nil, fmt.Errorf("parquet: open %s: %w", cfg.Path, err)
	}
	// Not only folders: a write would replace a device such as /dev/null with a file.
	const notAFile = fs.ModeDir | fs.ModeDevice | fs.ModeNamedPipe | fs.ModeSocket
	if st, err := os.Stat(path); err == nil && st.Mode()&notAFile != 0 {
		return nil, fmt.Errorf("parquet: %s is not a file", path)
	}

	if err := makeFolders(o.disk, filepath.Dir(path)); err != nil { // up to here nothing was created
		return nil, fmt.Errorf("parquet: open %s: %w", path, err)
	}
	lock, err := lockFile(path + ".lock")
	if err != nil {
		return nil, err
	}
	s = &Storage{cfg: cfg, opts: o, path: path, lock: lock, entries: newEntries(), stop: make(chan struct{})}
	if err = s.load(); err != nil {
		_ = unlockFile(lock)
		return nil, err
	}
	s.table = newTable(s.entries, cfg.Columns) // not earlier, because load can start over with new entries

	// Last, so that no step can fail while they run. The database has a goroutine too.
	s.db = sql.OpenDB(newConnector(s.table))
	s.loops.Go(func() { s.every(min(time.Second, cfg.FlushInterval), s.flushIfDue) })
	s.loops.Go(func() { s.every(cfg.GCInterval, s.collect) })
	return s, nil
}

// resolve returns the absolute path of a file, without any links in it. The file
// may be missing, and so may folders on the way to it.
func resolve(path string) (string, error) {
	// For "..", the system goes up from where a link leads. Only Windows takes the name
	// before it out of the path, as filepath.Abs does. That also starts from $PWD, which
	// can name a link to the working directory.
	if runtime.GOOS == "windows" {
		abs, err := filepath.Abs(path)
		if err != nil {
			return "", err
		}
		path = abs
	} else if !filepath.IsAbs(path) {
		wd, err := syscall.Getwd()
		if err != nil {
			return "", os.NewSyscallError("getwd", err)
		}
		path = wd + "/" + path
	}
	return follow(path, 255)
}

// follow is filepath.EvalSymlinks, but the end of path may be missing. A link there is
// followed all the same, up to a number of times: the file belongs where it leads, and in
// the place of the link it would replace that.
func follow(path string, links int) (string, error) {
	found, err := filepath.EvalSymlinks(path)
	// Not filepath.Dir, because it takes out ".." together with the name before it.
	dir, name := filepath.Split(strings.TrimRight(filepath.ToSlash(path), "/"))
	if !errors.Is(err, fs.ErrNotExist) || name == "" { // on Windows a whole drive can be missing
		return found, err
	}
	if dir, err = follow(dir, links); err != nil {
		return "", err
	}
	path = filepath.Join(dir, name) // dir has no links any more
	to, err := os.Readlink(path)
	switch {
	case err != nil: // nothing is there
		return path, nil
	case links == 0:
		return "", errors.New("too many links")
	case !filepath.IsAbs(to):
		to = dir + "/" + to
	}
	return follow(to, links-1)
}

// makeFolders creates dir and the folders above it that are missing. It syncs the
// folder that each new one is in, because a power cut could otherwise take the new
// one back with all that is in it. An empty one can be new as well: another storage that
// is being opened may just have made it, or a process that was killed. Nothing is put into
// a folder before that sync.
func makeFolders(d disk, dir string) error {
	above := filepath.Dir(dir)
	_, err := os.Stat(dir)
	missing := errors.Is(err, fs.ErrNotExist)
	if above == dir || !missing && (err != nil || !isEmpty(dir)) {
		return err
	}
	if missing {
		if err := makeFolders(d, above); err != nil {
			return err
		}
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	err = d.syncDir(above)
	if missing && err != nil {
		_ = os.Remove(dir) // so that the next call fails too, or syncs it
	} else if errors.Is(err, fs.ErrPermission) {
		return nil // the folder was there, and the app may not be allowed to read the one above
	}
	return err
}

// isEmpty reports whether dir is a folder that can be read and has nothing in it.
func isEmpty(dir string) bool {
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	_, err = f.Readdirnames(1)
	return errors.Is(err, io.EOF)
}

// load reads the file, and behind it the logs if a killed process left any, the older one
// first. What they hold goes into a fresh file, and a new log takes their place. With
// Config.Reset, it drops all entries before it starts that log.
func (s *Storage) load() error {
	now := time.Now().UnixMicro()
	var expired, found, records bool
	err := readFile(s.path, func(key string, e entry) {
		if e.expiredAt(now) {
			expired = true
			return // it hides nothing, because nothing is older than the file
		}
		_ = s.entries.change(opSet, key, e, nil) // only a before can fail
	})
	if err != nil {
		return err
	}
	for _, name := range []string{s.path + ".wal.prev", s.path + ".wal"} {
		older := name != s.path+".wal" // which was synced to its end before the newer one was started
		there, skipped, err := replayLog(name, older, func(op byte, key string, e entry) {
			records = true
			if op == opSet && e.expiredAt(now) {
				op = opDelete // it hides what the file or an earlier record has for its key
			}
			_ = s.entries.change(op, key, e, nil)
		})
		if err != nil {
			return err
		}
		if skipped > 0 {
			log.Printf("parquet: %s: the last write was interrupted, skipped %d bytes", name, skipped)
		}
		found = found || there
	}
	// The file may be from a time with other columns. To write it once more is easier than
	// to find that out.
	s.dirty.Store(expired || len(s.cfg.Columns) > 0)
	s.tried = time.Now()

	if records {
		// A killed process may have written its last records and not have synced them. They
		// have to last before the file has them, see writeEntries.
		if err := s.opts.disk.syncFile(s.path + ".wal"); err != nil {
			return fmt.Errorf("parquet: %w", err)
		}
		// This needs no flushMu, because nobody else has the storage yet.
		if err := s.write(); err != nil {
			return err
		}
	}
	if found {
		if err := removeLogs(s.opts.disk, s.path+".wal"); err != nil {
			return err
		}
	}
	// Not earlier, because a start that is refused keeps every file: beside a damaged
	// one, this can be the only good copy, and beside a foreign one that of its program.
	if err := s.opts.disk.remove(s.path + ".tmp"); err != nil {
		return fmt.Errorf("parquet: %w", err)
	}
	// A process that was killed may have replaced the file or deleted a log and not have
	// got to this. New must not show entries that a power cut can still change, and a log
	// that comes back must not find the empty file of a reset.
	if err := s.opts.disk.syncDir(filepath.Dir(s.path)); err != nil {
		return fmt.Errorf("parquet: open %s: %w", s.path, err)
	}
	if s.cfg.Reset {
		// No log is left now, so if this start fails, the next one finds all entries or none.
		// A record in the new log, as Reset makes one, could outlive a start that is refused.
		s.entries = newEntries()
		if err := s.write(); err != nil {
			return err
		}
	}
	if s.cfg.DisableWriteThrough {
		return nil
	}
	s.log, err = openWAL(s.opts.disk, s.path+".wal")
	return err
}

// Get returns a copy of the value of key. It returns nil if there is none or if it
// has expired.
func (s *Storage) Get(key string) ([]byte, error) {
	s.life.RLock()
	defer s.life.RUnlock()

	if s.closed {
		return nil, ErrClosed
	}
	e, ok := s.entries.get(key)
	// The clock is only read for an entry that expires.
	if !ok || e.expires != 0 && e.expiredAt(time.Now().UnixMicro()) {
		return nil, nil
	}
	return bytes.Clone(e.value), nil
}

// GetWithContext is Get, but returns the error of ctx if it is already done.
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.Get(key)
}

// Set stores a copy of val under key. It expires after exp, or never if exp is not
// positive. An empty key or value is ignored. If the two together are larger than
// Config.MaxEntrySize, Set returns an error and changes nothing.
func (s *Storage) Set(key string, val []byte, exp time.Duration) error {
	s.life.RLock()
	defer s.life.RUnlock()

	if s.closed {
		return ErrClosed
	}
	if len(key) == 0 || len(val) == 0 {
		return nil
	}
	if size := int64(len(key)) + int64(len(val)); size > int64(s.cfg.MaxEntrySize) {
		return fmt.Errorf("parquet: %s: an entry of %d bytes is larger than Config.MaxEntrySize, which is %d", s.path, size, s.cfg.MaxEntrySize)
	}
	now := time.Now()
	e := entry{value: bytes.Clone(val), created: now.UnixMicro(), expires: deadline(now, exp)}
	return s.change(opSet, strings.Clone(key), e)
}

// SetWithContext is Set, but returns the error of ctx if it is already done.
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Set(key, val, exp)
}

// Delete removes the entry of key. It is no error if there is none.
func (s *Storage) Delete(key string) error {
	s.life.RLock()
	defer s.life.RUnlock()

	if s.closed {
		return ErrClosed
	}
	// No entry can have a key that long, and New would take its record for damage. One
	// that is only over Config.MaxEntrySize can be from a time with a higher limit.
	if len(key) == 0 || len(key) > maxEntryBytes {
		return nil
	}
	// Also if there is no such entry: an earlier Delete of it may not be synced yet.
	return s.change(opDelete, key, entry{})
}

// DeleteWithContext is Delete, but returns the error of ctx if it is already done.
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Delete(key)
}

// Reset removes all entries. Once it has returned without an error, a crash cannot
// bring them back.
func (s *Storage) Reset() error {
	s.life.RLock()
	defer s.life.RUnlock()

	if s.closed {
		return ErrClosed
	}
	if s.log != nil {
		return s.change(opReset, "", entry{})
	}
	// Without a log, only the file can make it last. A file write that is under way has to
	// end before memory changes: it copies one part at a time, so its file would have some
	// of the entries, and a crash ahead of the empty file would leave those.
	s.flushMu.Lock()
	defer s.flushMu.Unlock()

	if err := s.change(opReset, "", entry{}); err != nil {
		return err
	}
	return s.write()
}

// ResetWithContext is Reset, but returns the error of ctx if it is already done.
func (s *Storage) ResetWithContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Reset()
}

// change makes a change to the entries. If there is a log, it returns once the record
// of the change is synced.
func (s *Storage) change(op byte, key string, e entry) error {
	if s.log == nil {
		return s.entries.change(op, key, e, func() error {
			s.dirty.Store(true)
			return nil
		})
	}
	rec := encodeRecord(op, key, e) // ahead of the lock, because it copies the value
	var c *commit
	err := s.entries.change(op, key, e, func() (err error) {
		s.dirty.Store(true)
		c, err = s.log.add(rec)
		return err
	})
	if err != nil {
		return fmt.Errorf("%w; writes are refused until the log can be written", err)
	}
	return s.log.wait(c)
}

// Flush writes the Parquet file now if anything changed since it was last written.
func (s *Storage) Flush() error {
	s.life.RLock()
	defer s.life.RUnlock()

	if s.closed {
		return ErrClosed
	}
	return s.flush()
}

// flush does the work of Flush, also for Close, which has closed the storage by then.
func (s *Storage) flush() error {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()

	// A log that failed counts as a change, because only a file write puts it in order.
	if !s.dirty.Load() && (s.log == nil || s.log.failure() == nil) {
		return nil
	}
	return s.write()
}

// flushIfDue is what the loop that writes the file does at every tick.
func (s *Storage) flushIfDue() {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()

	if !s.due(time.Now()) {
		return
	}
	if err := s.write(); err != nil {
		log.Println(err)
	}
}

// due reports whether it is time for a file write. The caller holds flushMu.
func (s *Storage) due(now time.Time) bool {
	wait := s.cfg.FlushInterval
	switch {
	case s.log != nil && (s.log.failure() != nil || s.log.size() > max(s.opts.largeLog, s.fileSize())):
		// Changes are refused while the log is broken. And it must not grow without end,
		// however long the interval is. But a few changes are no reason to write a large
		// file again, so its size counts too.
		wait = min(wait, s.opts.retry)
	case !s.dirty.Load():
		return false
	}
	return now.Sub(s.tried) >= wait
}

func (s *Storage) fileSize() int64 {
	st, err := os.Stat(s.path)
	if err != nil {
		return 0
	}
	return st.Size()
}

// write writes the file. The caller holds flushMu.
func (s *Storage) write() error {
	s.dirty.Store(false)
	err := s.save()
	if err != nil {
		s.dirty.Store(true)
	}
	s.tried = time.Now()
	return err
}

// save brings the file up to date, and with that the log can be deleted.
//
// The log is switched ahead of the copy. A change is recorded under the lock of its
// part, so all that is in the older log is in the copy too. What the copy may miss is
// in the new log, which stays. What it has beyond the older log is in there as well,
// because writeEntries syncs the new one.
func (s *Storage) save() error {
	if s.log == nil {
		return s.writeEntries()
	}
	// Not asked after the copy: a log that fails only then can hold confirmed changes
	// that the copy has missed, and restart would delete them.
	broken := s.log.failure()
	if broken == nil {
		broken = s.log.rotate()
	}
	if err := s.writeEntries(); err != nil {
		return err // both logs stay
	}
	if broken == nil {
		return s.log.dropOlder()
	}
	// Nothing was accepted since the log failed, so the file has everything.
	if err := s.log.restart(); err != nil {
		return err
	}
	log.Printf("%v; writes work again", broken)
	return nil
}

// writeEntries replaces the file with the live entries. It copies one part at a time,
// as the file grows, so that no call waits long for a part.
//
// The new file must not take its place while a crash can still take away the record of
// a change that it has. For a single entry that would do no harm, because its call has
// not returned yet. But with a Reset, the entries in the logs would be back over an
// empty file, and those that were only in the old one gone.
func (s *Storage) writeEntries() error {
	return writeFile(s.opts.disk, s.path, fileColumns(s.cfg.Columns), func(yield func(rows []row) bool) {
		var rows []row
		for i := range partCount {
			rows = s.entries.part(rows, i, time.Now().UnixMicro())
			if len(rows) < maxBatchRows && i < partCount-1 {
				continue // in a small store, a part alone has only a few rows for a batch
			}
			if !yield(rows) {
				return
			}
			rows = rows[:0]
		}
		// If this fails, the calls whose records it has return the error, and the next file
		// write repairs the log.
		if s.log != nil {
			s.log.sync()
		}
	})
}

// collect removes expired entries from memory. The file may still have them.
func (s *Storage) collect() {
	if s.entries.collect(time.Now().UnixMicro()) {
		s.dirty.Store(true)
	}
}

// every calls do once per interval until the storage is closed.
func (s *Storage) every(interval time.Duration, do func()) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			do()
		}
	}
}

// Close writes the Parquet file if anything changed, deletes the log, and lets another
// storage open the file. If the write fails, Close returns the error and leaves the log
// for the next New, and the storage is closed all the same. Closing it again waits for
// that and returns nil. It does not wait for SQL queries: those that are running finish.
func (s *Storage) Close() (err error) {
	s.closeOnce.Do(func() {
		close(s.stop)
		s.loops.Wait() // also for a file write that has begun

		// Given back ahead of the last write, which can take long: calls that come in
		// then are refused at once and change nothing.
		s.life.Lock()
		s.closed = true
		s.life.Unlock()
		dbErr := s.db.Close() // takes a second at most; running queries finish, later ones are refused too

		err = s.flush()
		if s.log != nil {
			// After a write that failed, the logs are still needed. What close returns then
			// is why the log had failed before, and that is no news.
			closeErr := s.log.close()
			if err == nil {
				err = errors.Join(closeErr, removeLogs(s.opts.disk, s.log.path))
			}
		}
		err = errors.Join(err, dbErr, unlockFile(s.lock))
	})
	return err
}

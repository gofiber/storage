package parquet

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
)

// The log starts with a header: "fiberwal", the version (4 bytes), the ID (8) and a
// checksum of these (4). Later versions keep this layout. Then come frames: the ID
// (8), a checksum of all that follows (4), the length of the payload (4), the kind
// (1) and the payload. Numbers are little-endian, checksums are CRC-32C.
//
// Each write to the log is one mark and then records. A crash can interrupt the last
// write, so a frame that cannot be read is not always damage. The marks tell the two
// apart: each says how many bytes of the log were synced when its write started, and
// all that is within those was confirmed.
//
// The ID is random and different for every log. Without it, bytes inside a value
// could pass for a mark, and so could a piece of an earlier log that is still on the
// disk where a write was interrupted.
const (
	logMagic   = "fiberwal"
	logVersion = 1
	headerSize = 24
	frameSize  = 17 // without the payload
	markSize   = frameSize + 8
)

// The kinds of frames and what their payloads are. All but the first are records.
const (
	opMark   byte = iota // how many bytes of the log are synced
	opSet                // length of the key as a uvarint, key, created, expires, value
	opDelete             // key
	opReset              // nothing
)

// logBuffer is how much is written or read at once, large records aside.
const logBuffer = 64 << 10

var errDamagedLog = errors.New("a confirmed record is damaged")

func logHeader(id [8]byte) []byte {
	b := append(make([]byte, 0, headerSize), logMagic...)
	b = binary.LittleEndian.AppendUint32(b, logVersion)
	b = append(b, id[:]...)
	return binary.LittleEndian.AppendUint32(b, crc32.Checksum(b, castagnoli))
}

// encodeMark returns a mark without its ID.
func encodeMark(synced int64) []byte {
	return seal(binary.LittleEndian.AppendUint64(newFrame(opMark, 8), uint64(synced)))
}

// encodeRecord returns a record without its ID. Calls encode their record before they
// take a lock, and which log it goes to is not known until it is written.
func encodeRecord(op byte, key string, e entry) []byte {
	b := newFrame(op, binary.MaxVarintLen64+len(key)+16+len(e.value))
	if op != opSet {
		return seal(append(b, key...))
	}
	b = binary.AppendUvarint(b, uint64(len(key)))
	b = append(b, key...)
	b = binary.LittleEndian.AppendUint64(b, uint64(e.created))
	b = binary.LittleEndian.AppendUint64(b, uint64(e.expires))
	return seal(append(b, e.value...))
}

// newFrame returns a frame with room for a payload of size bytes.
func newFrame(op byte, size int) []byte {
	b := make([]byte, frameSize, frameSize+size)
	b[16] = op
	return b
}

// seal fills in the length and the checksum of a frame that has its payload.
func seal(frame []byte) []byte {
	binary.LittleEndian.PutUint32(frame[12:], uint32(len(frame)-frameSize))
	binary.LittleEndian.PutUint32(frame[8:], crc32.Checksum(frame[12:], castagnoli))
	return frame
}

// stamp sets the ID of a frame, which the checksum does not cover.
func stamp(frame []byte, id [8]byte) []byte {
	copy(frame, id[:])
	return frame
}

// commit is what the calls whose records are synced together wait for.
type commit struct {
	done chan struct{} // closed once they are synced, or cannot be
	err  error         // set before that
}

func newCommit() *commit {
	return &commit{done: make(chan struct{})}
}

// wal is the log that every change is synced to before its call returns. While the
// Parquet file is written there is an older one beside it, at path + ".prev". One
// file write at a time may call rotate, dropOlder and restart.
type wal struct {
	disk disk
	path string

	// Whoever has put something into turn has the file until taking it out again.
	turn chan struct{}
	file diskFile
	out  *bufio.Writer // writes to file
	id   [8]byte

	older atomic.Bool // whether there is an older log

	// mu is never held while the disk is busy: whoever calls add holds the lock of the
	// entries that it changes, and everyone who reads those would have to wait too.
	mu     sync.Mutex
	queue  [][]byte
	next   *commit // of what is in queue
	synced int64   // how many bytes the file has, all of them synced
	broken error   // why the log is out of order, or nil
}

// openWAL starts an empty log at path. There must not be an older one.
func openWAL(d disk, path string) (*wal, error) {
	w := &wal{disk: d, path: path, turn: make(chan struct{}, 1), next: newCommit()}
	if err := w.start(); err != nil {
		return nil, w.wrap(err)
	}
	return w, nil
}

// start creates an empty log, and with that the log is in order. The caller has the
// turn.
func (w *wal) start() (err error) {
	f, err := w.disk.create(w.path)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
		}
	}()

	var id [8]byte
	_, _ = rand.Read(id[:]) // never fails
	if _, err := f.Write(logHeader(id)); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := w.disk.syncDir(filepath.Dir(w.path)); err != nil {
		return err
	}
	w.file, w.out, w.id = f, bufio.NewWriterSize(f, logBuffer), id

	w.mu.Lock()
	defer w.mu.Unlock()
	w.synced, w.broken = headerSize, nil
	return nil
}

// add queues a record, for wait to have it synced. It fails if the log is out of
// order.
func (w *wal) add(rec []byte) (*commit, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.broken != nil {
		return nil, w.broken
	}
	w.queue = append(w.queue, rec)
	return w.next, nil
}

// wait returns once the record that add returned c for is synced, or cannot be.
// Whoever gets the turn writes all that is queued, so that calls which arrive
// together share a sync.
func (w *wal) wait(c *commit) error {
	select {
	case <-c.done: // someone else wrote it
	case w.turn <- struct{}{}:
		w.writeQueued()
		<-w.turn
		<-c.done
	}
	return c.err
}

// sync returns once all that was added before is synced, or cannot be.
func (w *wal) sync() {
	w.turn <- struct{}{}
	defer func() { <-w.turn }()

	w.writeQueued()
}

// writeQueued writes and syncs what is queued. The caller has the turn.
func (w *wal) writeQueued() {
	w.mu.Lock()
	records, c := w.queue, w.next
	if len(records) == 0 { // as it always is while the log is out of order
		w.mu.Unlock()
		return
	}
	w.queue, w.next = nil, newCommit()
	w.mu.Unlock()

	if err := w.write(records); err != nil {
		c.err = w.fail(w.wrap(err))
	}
	close(c.done)
}

// write writes records behind a mark and syncs them. The caller has the turn.
func (w *wal) write(records [][]byte) error {
	// Made only now, when the last write is synced. An earlier mark would not say so,
	// and damage to the records of that write could go unnoticed.
	size := w.size()
	mark := encodeMark(size)
	if _, err := w.out.Write(stamp(mark, w.id)); err != nil {
		return err
	}
	size += int64(len(mark))
	for _, rec := range records {
		// The buffer passes a large record on to the file without copying it.
		if _, err := w.out.Write(stamp(rec, w.id)); err != nil {
			return err
		}
		size += int64(len(rec))
	}
	if err := w.out.Flush(); err != nil {
		return err
	}
	if err := w.file.Sync(); err != nil {
		return err
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	w.synced = size
	return nil
}

// fail puts the log out of order and returns err. What is queued fails with it, and
// so does every later add, because a replay would not reach a record that is behind
// one which may be cut short. The caller has the turn.
func (w *wal) fail(err error) error {
	_ = w.file.Close() // it may be closed already

	w.mu.Lock()
	c := w.next
	w.queue, w.next, w.broken = nil, newCommit(), err
	w.mu.Unlock()

	c.err = err
	close(c.done)
	return err
}

func (w *wal) wrap(err error) error {
	return fmt.Errorf("parquet: write %s: %w", w.path, err)
}

// rotate makes this log the older one, with all that is queued, and starts a new one.
// It leaves the logs as they are while there is an older one: the last file write
// failed, so that one may still be needed.
func (w *wal) rotate() error {
	w.turn <- struct{}{}
	defer func() { <-w.turn }()

	w.writeQueued()
	if err := w.failure(); err != nil || w.older.Load() {
		return err
	}
	if err := w.replace(); err != nil {
		return w.fail(w.wrap(err))
	}
	return nil
}

// replace renames the log and starts a new one in its place. The caller has the turn.
func (w *wal) replace() error {
	if err := w.file.Close(); err != nil {
		return err
	}
	if err := w.disk.rename(w.path, w.path+".prev"); err != nil {
		return err
	}
	w.older.Store(true)
	// The renaming has to last before another file takes the name. Some file systems,
	// such as f2fs, could otherwise come out of a power cut with the new file and
	// without the renamed one.
	if err := w.disk.syncDir(filepath.Dir(w.path)); err != nil {
		return err
	}
	return w.start()
}

// dropOlder deletes the older log, once the Parquet file has all that is in it. It
// does no harm if that fails, or if a power cut brings the older log back, because
// this one is replayed behind it. So the log stays in order, and the folder is not
// synced.
func (w *wal) dropOlder() error {
	if err := w.disk.remove(w.path + ".prev"); err != nil {
		return fmt.Errorf("parquet: remove %s.prev: %w", w.path, err)
	}
	w.older.Store(false)
	return nil
}

// restart puts a log that is out of order back in order, once the Parquet file has
// everything: it deletes both logs and starts a new one.
func (w *wal) restart() error {
	w.turn <- struct{}{}
	defer func() { <-w.turn }()

	if err := removeLogs(w.disk, w.path); err != nil {
		return w.fail(err)
	}
	w.older.Store(false)
	if err := w.start(); err != nil {
		return w.fail(w.wrap(err))
	}
	return nil
}

// failure returns why the log is out of order, or nil.
func (w *wal) failure() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.broken
}

// size returns how many bytes the log has. The older one does not count.
func (w *wal) size() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.synced
}

// close writes what is queued and closes the log. Its file stays.
func (w *wal) close() error {
	w.turn <- struct{}{}
	defer func() { <-w.turn }()

	w.writeQueued()
	if err := w.failure(); err != nil {
		return err
	}
	if err := w.file.Close(); err != nil {
		return w.wrap(err)
	}
	return nil
}

// removeLogs deletes both logs. The older one has to be gone for good before the other
// one goes, because alone it would put older values back over the Parquet file.
func removeLogs(d disk, path string) error {
	for _, name := range []string{path + ".prev", path} {
		err := d.remove(name)
		if err == nil {
			err = d.syncDir(filepath.Dir(path))
		}
		if err != nil {
			return fmt.Errorf("parquet: remove %s: %w", name, err)
		}
	}
	return nil
}

// replayLog calls apply for the records of the log at path, in their order. If the
// last write was interrupted, it stops where that cannot be read any more and returns
// how many bytes it skipped. complete says that the log was synced to its end, so that
// no write can have been. A damaged log is an error, unless the damage reaches the
// last write: then it looks like an interrupted one. If replayLog fails, apply may
// have been called.
func replayLog(path string, complete bool, apply func(op byte, key string, e entry)) (found bool, skipped int64, err error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("parquet: %w", err)
	}
	defer func() { _ = f.Close() }()

	st, err := f.Stat()
	if err == nil {
		skipped, err = readLog(f, st.Size(), complete, apply)
	}
	if err != nil {
		return true, 0, fmt.Errorf("parquet: %s: %w", path, err)
	}
	return true, skipped, nil
}

// readLog is replayLog for an open file of the given size. Its errors leave out the
// path.
func readLog(f io.ReaderAt, size int64, complete bool, apply func(op byte, key string, e entry)) (skipped int64, err error) {
	r := bufio.NewReaderSize(io.NewSectionReader(f, 0, size), logBuffer)
	var header [headerSize]byte
	if _, err := io.ReadFull(r, header[:min(size, headerSize)]); err != nil {
		return 0, err
	}
	// What is missing counts as zeros here, and the end of a checksum can be zero.
	if size < headerSize || string(header[:8]) != logMagic || crc32.Checksum(header[:20], castagnoli) != binary.LittleEndian.Uint32(header[20:]) {
		if complete || size > headerSize {
			return 0, fmt.Errorf("%w at byte 0", errDamagedLog)
		}
		return 0, nil // interrupted as the log was started, so there were no records
	}
	if binary.LittleEndian.Uint32(header[8:]) != logVersion {
		return 0, errors.New("written by a newer version of this driver")
	}
	id := [8]byte(header[12:])

	for at := int64(headerSize); at < size; {
		op, payload, ok, err := readFrame(r, id, size-at)
		if err != nil {
			return 0, err
		}
		var key string
		var e entry
		if ok {
			key, e, ok = decodePayload(op, payload, at)
		}
		if !ok { // here the last write was interrupted, or a confirmed record is damaged
			damaged := complete
			if !damaged {
				if damaged, err = syncedBeyond(f, id, at, size); err != nil {
					return 0, err
				}
			}
			if damaged {
				return 0, fmt.Errorf("%w at byte %d", errDamagedLog, at)
			}
			return size - at, nil
		}
		if op != opMark {
			apply(op, key, e)
		}
		at += frameSize + int64(len(payload))
	}
	return 0, nil
}

// readFrame reads one frame. ok is false if there is no intact one with this ID. left
// is how many bytes the log has from there on.
func readFrame(r io.Reader, id [8]byte, left int64) (op byte, payload []byte, ok bool, err error) {
	if left < frameSize {
		return 0, nil, false, nil
	}
	var head [frameSize]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, nil, false, err
	}
	// The length may be wrong, so it is checked before that much memory is set aside.
	most := int64(binary.MaxVarintLen64 + maxEntryBytes + 16)
	switch head[16] {
	case opMark:
		most = 8
	case opReset:
		most = 0
	}
	length := int64(binary.LittleEndian.Uint32(head[12:]))
	if [8]byte(head[:8]) != id || length > min(left-frameSize, most) {
		return 0, nil, false, nil
	}
	// New for every frame, because the value of an entry stays in there.
	payload = make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, false, err
	}
	sum := crc32.Update(crc32.Checksum(head[12:], castagnoli), castagnoli, payload)
	return head[16], payload, sum == binary.LittleEndian.Uint32(head[8:]), nil
}

// decodePayload returns what a record says. The value is the end of payload, not a
// copy. ok is false for a payload that cannot be in a log at this position.
func decodePayload(op byte, payload []byte, at int64) (key string, e entry, ok bool) {
	switch op {
	case opMark:
		// If more was synced than there is ahead of the mark, some of that is missing.
		return "", entry{}, len(payload) == 8 && binary.LittleEndian.Uint64(payload) <= uint64(at)
	case opSet:
		length, n := binary.Uvarint(payload)
		if n <= 0 || length > uint64(len(payload)-n) || uint64(len(payload)-n)-length < 16 {
			return "", entry{}, false
		}
		rest := payload[n+int(length):]
		e.created = int64(binary.LittleEndian.Uint64(rest))
		e.expires = int64(binary.LittleEndian.Uint64(rest[8:]))
		e.value = rest[16:]
		return string(payload[n : n+int(length)]), e, true
	case opDelete:
		return string(payload), entry{}, true
	case opReset:
		return "", entry{}, true
	}
	return "", entry{}, false
}

// syncedBeyond reports whether the log was synced further than at, going by the marks
// from there on. It finds them by their ID, because behind a frame that cannot be read
// nothing tells where the next one starts.
func syncedBeyond(f io.ReaderAt, id [8]byte, at, size int64) (bool, error) {
	r := bufio.NewReaderSize(io.NewSectionReader(f, at, size-at), logBuffer)
	for {
		b, err := r.Peek(r.Size()) // less than that together with an error
		for rest := b; ; rest = rest[1:] {
			i := bytes.Index(rest, id[:])
			if i < 0 || len(rest)-i < markSize {
				break
			}
			rest = rest[i:]
			synced := int64(binary.LittleEndian.Uint64(rest[frameSize:]))
			if synced > at && bytes.Equal(rest[:markSize], stamp(encodeMark(synced), id)) {
				return true, nil
			}
		}
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		// The next round starts with the last bytes, which can be the start of a mark.
		if _, err := r.Discard(len(b) - markSize + 1); err != nil {
			return false, err
		}
	}
}

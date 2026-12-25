package parquet

import (
	"hash/maphash"
	"maps"
	"slices"
	"sync"
	"time"
)

// partCount is how many separately locked parts the entries are split into. Go
// can pause whoever holds a lock, also while it copies or collects a part; the
// more parts there are, the fewer calls wait behind it.
const partCount = 1024

type entry struct {
	value   []byte // never changed once it is stored, so readers may share it
	created int64  // microseconds since 1970, UTC
	expires int64  // the same, 0 for never
}

// expiredAt reports whether the entry is gone at now; its deadline already is.
func (e entry) expiredAt(now int64) bool {
	return e.expires != 0 && now >= e.expires
}

// deadline returns when an entry set at now for exp expires, rounded up to a
// microsecond so that nothing expires early. It is 0, never, when exp is not
// positive.
func deadline(now time.Time, exp time.Duration) int64 {
	if exp <= 0 {
		return 0
	}
	return now.Add(exp).Add(time.Microsecond - time.Nanosecond).UnixMicro()
}

type row struct {
	key string
	entry
	object int8 // whether the value is a JSON object: 0 not checked, 1 yes, -1 no
}

type part struct {
	mu sync.RWMutex
	m  map[string]entry
}

type entries struct {
	seed  maphash.Seed
	parts [partCount]*part
}

func newEntries() *entries {
	s := &entries{seed: maphash.MakeSeed()}
	for i := range s.parts {
		s.parts[i] = &part{m: map[string]entry{}}
	}
	return s
}

// of returns the part that holds key.
func (s *entries) of(key string) *part {
	return s.parts[maphash.String(s.seed, key)%partCount]
}

// get also returns an entry that has expired but is not yet collected.
func (s *entries) get(key string) (entry, bool) {
	p := s.of(key)
	p.mu.RLock()
	defer p.mu.RUnlock()

	e, ok := p.m[key]
	return e, ok
}

// change does what a record with op stands for. before, if not nil, runs ahead of that
// while the part of key is locked, or every part for opReset, so that what it records has
// the order that readers see. If it fails, nothing changes.
func (s *entries) change(op byte, key string, e entry, before func() error) error {
	parts := []*part{s.of(key)}
	if op == opReset {
		parts = s.parts[:]
	}
	for _, p := range parts { // always in this order, so that two resets cannot deadlock
		p.mu.Lock()
	}
	defer func() { // a defer for each, in the loop above, would make Set slower
		for _, p := range parts {
			p.mu.Unlock()
		}
	}()
	if before != nil {
		if err := before(); err != nil {
			return err
		}
	}
	switch op {
	case opSet:
		parts[0].m[key] = e
	case opDelete:
		delete(parts[0].m, key)
	case opReset:
		for _, p := range parts {
			p.m = map[string]entry{} // a cleared one would keep the memory it has grown to
		}
	}
	return nil
}

// collect removes the entries that have expired at now, one part at a time, and reports
// whether there were any.
func (s *entries) collect(now int64) (found bool) {
	for _, p := range s.parts {
		p.mu.Lock()
		before := len(p.m)
		maps.DeleteFunc(p.m, func(_ string, e entry) bool { return e.expiredAt(now) })
		found = found || len(p.m) < before
		p.mu.Unlock()
	}
	return found
}

// size returns how many entries part i has, with those that have expired.
func (s *entries) size(i int) int {
	p := s.parts[i]
	p.mu.RLock()
	defer p.mu.RUnlock()

	return len(p.m)
}

// part adds the entries of part i that are live at now to rows. Their values are
// shared with the store.
//
// It makes room for them before it locks the part. Whoever allocates may have to
// wait for the garbage collector, and would let everyone wait who needs the lock.
func (s *entries) part(rows []row, i int, now int64) []row {
	rows = slices.Grow(rows, s.size(i))

	p := s.parts[i]
	p.mu.RLock()
	defer p.mu.RUnlock()

	for key, e := range p.m {
		if !e.expiredAt(now) {
			rows = append(rows, row{key: key, entry: e})
		}
	}
	return rows
}

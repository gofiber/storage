package memory

import (
	"container/heap"
	"math"
	"time"
)

// store puts e under key in sh, whose lock the caller holds. It returns ErrFull if the key is new and there is no room for it.
func (s *Storage) store(sh *shard, key string, e entry) error {
	if s.maxEntries == 0 {
		sh.db[key] = e
		return nil
	}

	old, ok := sh.db[key]
	if !ok && !s.reserve() {
		return ErrFull
	}
	sh.db[key] = e
	if e.expiry != 0 && e.expiry != old.expiry {
		heap.Push(&sh.deadlines, deadline{key, e.expiry})
		sh.setNext()
	}
	sh.dropStale()
	return nil
}

// reserve counts one more entry if there is room for it. The count never goes over the limit, not even briefly, or a
// call that fails could make another one fail too.
func (s *Storage) reserve() bool {
	for {
		n := s.entries.Load()
		if n >= s.maxEntries {
			return false
		}
		if s.entries.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

// reclaim deletes expired entries, one shard at a time, until there is room, and reports whether there is. It goes by
// the count, as another call may have deleted them first. The caller holds no lock.
func (s *Storage) reclaim() bool {
	now := time.Now().UnixNano()
	for i := range s.shards {
		s.expire(&s.shards[i], now)
		if s.entries.Load() < s.maxEntries {
			return true
		}
	}
	return false
}

// expire deletes the entries of sh expired as of now. The caller holds no lock.
func (s *Storage) expire(sh *shard, now int64) {
	if sh.next.Load() > now {
		return
	}
	sh.mux.Lock()
	defer sh.mux.Unlock()

	var n int64
	for len(sh.deadlines) > 0 && sh.deadlines[0].expiry <= now {
		d := heap.Pop(&sh.deadlines).(deadline)
		if e, ok := sh.db[d.key]; ok && e.expiry == d.expiry {
			delete(sh.db, d.key)
			n++
		}
	}
	// Counted before next is published: a call that skips the shard because of next must see the room made here.
	s.entries.Add(-n)
	sh.dropStale()
	sh.setNext()
}

// deadline is when the entry under key expires. It is stale once that entry is deleted or gets another expiration.
type deadline struct {
	key    string
	expiry int64
}

// deadlines is a heap with the soonest deadline first.
type deadlines []deadline

func (d deadlines) Len() int           { return len(d) }
func (d deadlines) Less(i, j int) bool { return d[i].expiry < d[j].expiry }
func (d deadlines) Swap(i, j int)      { d[i], d[j] = d[j], d[i] }
func (d *deadlines) Push(x any)        { *d = append(*d, x.(deadline)) }
func (d *deadlines) Pop() any {
	old := *d
	last := old[len(old)-1]
	// Cleared, or the key would stay in memory.
	old[len(old)-1] = deadline{}
	*d = old[:len(old)-1]
	return last
}

// reset empties the shard.
func (sh *shard) reset() {
	sh.db = make(map[string]entry)
	sh.deadlines = nil
	sh.next.Store(math.MaxInt64)
}

// dropStale rebuilds the deadlines from db once most of them are stale, so updating or deleting keys cannot grow them
// without limit. Rebuilds are far enough apart that the cost per change stays constant.
func (sh *shard) dropStale() {
	if len(sh.deadlines) <= 2*len(sh.db) {
		return
	}
	sh.deadlines = make(deadlines, 0, len(sh.db))
	for key, e := range sh.db {
		if e.expiry != 0 {
			sh.deadlines = append(sh.deadlines, deadline{key, e.expiry})
		}
	}
	heap.Init(&sh.deadlines)
	sh.setNext()
}

// setNext publishes the soonest deadline.
func (sh *shard) setNext() {
	next := int64(math.MaxInt64)
	if len(sh.deadlines) > 0 {
		next = sh.deadlines[0].expiry
	}
	sh.next.Store(next)
}

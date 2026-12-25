package parquet

import (
	"errors"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func Test_Parquet_Deadline(t *testing.T) {
	now := time.Unix(1_700_000_000, 1_500) // 1.5 µs past the second
	for exp, want := range map[time.Duration]int64{
		0: 0, -time.Second: 0, // never
		time.Second:           1_700_000_001_000_002, // rounded up
		500 * time.Nanosecond: 1_700_000_000_000_002, // a whole microsecond already
	} {
		require.Equal(t, want, deadline(now, exp), exp)
	}
	require.Greater(t, deadline(now, math.MaxInt64), now.AddDate(290, 0, 0).UnixMicro())
	require.False(t, entry{expires: 100}.expiredAt(99))
	require.True(t, entry{expires: 100}.expiredAt(100), "gone at its deadline, not after it")
	require.False(t, entry{}.expiredAt(math.MaxInt64))
}

// before runs ahead of a change, while nobody can read the part, or any part if all entries go. If it fails, nothing changes.
func Test_Parquet_Entries_Change(t *testing.T) {
	s, refused := newEntries(), errors.New("refused")
	for op, want := range map[byte]string{opSet: "new", opDelete: "", opReset: ""} {
		for _, result := range []error{refused, nil} {
			require.NoError(t, s.change(opSet, "a", entry{value: []byte("old")}, nil))
			err := s.change(op, "a", entry{value: []byte("new")}, func() error {
				locked := 0
				for _, p := range s.parts {
					if p.mu.TryRLock() {
						p.mu.RUnlock()
					} else {
						locked++
					}
				}
				require.Equal(t, map[bool]int{false: 1, true: partCount}[op == opReset], locked)
				require.Equal(t, "old", string(s.of("a").m["a"].value))
				return result
			})
			require.Equal(t, result, err)
			if e, _ := s.get("a"); result != nil {
				require.Equal(t, "old", string(e.value))
			} else {
				require.Equal(t, want, string(e.value))
			}
		}
	}
}

func Test_Parquet_Entries_Parts(t *testing.T) {
	s := newEntries()
	const n = 100 * partCount
	for i := range n {
		require.NoError(t, s.change(opSet, strconv.Itoa(i), entry{expires: int64(i%2) * 50}, nil))
	}
	count := func(now int64) (sum int) {
		for i := range partCount {
			rows := len(s.part(nil, i, now))
			require.Positive(t, rows, "part %d", i) // while it is copied or collected, the calls for all others go on
			sum += rows
		}
		return sum
	}
	require.Equal(t, n, count(49))
	require.Equal(t, n/2, count(50), "expired entries are left out before they are collected")
	require.LessOrEqual(t, testing.AllocsPerRun(10, func() { s.part(nil, 0, 0) }), 2.0, "or it would allocate while it holds the lock")
	require.False(t, s.collect(49))
	require.Equal(t, n, count(0))
	require.True(t, s.collect(50))
	require.Equal(t, n/2, count(0))
	require.False(t, s.collect(50))
}

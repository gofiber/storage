package compression

import (
	"encoding/binary"
	"runtime"
	"slices"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

func Test_ZstdEncoderConcurrency_BoundsTheHeavyLevels(t *testing.T) {
	t.Parallel()
	// The encoders of LevelBetter and LevelBestCompression hold about 20 MB and 50 MB each, so however many CPUs
	// there are, at most 4 of them are kept; the light levels keep one per CPU.
	for _, tc := range []struct {
		level Level
		procs int
		want  int
	}{
		{LevelBestSpeed, 32, 32},
		{LevelDefault, 32, 32},
		{LevelBetter, 32, 4},
		{LevelBestCompression, 32, 4},
		{LevelBetter, 2, 2},
		{LevelBestCompression, 1, 1},
	} {
		require.Equal(t, tc.want, zstdEncoderConcurrency(tc.level, tc.procs), "level %d, %d CPUs", tc.level, tc.procs)
	}
}

// Not parallel: it measures the bytes the process allocates while decode runs.
func Test_Decode_ZstdRefusesClaimsItsFrameContradicts(t *testing.T) {
	c := mustCodec(t, Config{Algorithm: Zstd, MinSize: 1})
	sized, unsized := c.encode(textValue(64<<10)), c.encode(textValue(200))
	var h zstd.Header
	require.NoError(t, h.Decode(payloadOf(sized)))
	require.True(t, h.HasFCS, "values of 256 bytes and more are written with their size")
	require.NoError(t, h.Decode(payloadOf(unsized)))
	require.False(t, h.HasFCS, "values under 256 bytes are written without their size")

	half, r := payloadOf(c.encode(textValue(2048))), reader(t, maxValueSize)
	for name, stored := range map[string][]byte{
		"junk payload with a large claim":      append(binary.AppendUvarint([]byte(magic+"\x01"), 64<<20), randomValue(16<<10)...),
		"sized frame with an inflated claim":   withLength(sized, 16<<20),
		"unsized frame with an inflated claim": withLength(unsized, 2<<20),
		"two frames claiming their total":      append(binary.AppendUvarint([]byte(magic+"\x01"), 4096), append(slices.Clone(half), half...)...),
	} {
		t.Run(name, func(t *testing.T) {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			got, err := r.decode(stored)
			runtime.ReadMemStats(&after)
			require.ErrorIs(t, err, ErrCorrupt)
			require.Nil(t, got)
			require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(1<<20))
		})
	}
}

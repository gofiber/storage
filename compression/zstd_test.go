package compression

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func Test_ZstdEncoderConcurrency_BoundsTheHeavyLevels(t *testing.T) {
	t.Parallel()
	// The encoders of LevelBetter and LevelBest hold about 20 MB and 50 MB each, so however many CPUs there are, at
	// most 4 of them are kept; the light levels keep one per CPU.
	for _, tc := range []struct {
		level Level
		procs int
		want  int
	}{
		{LevelFastest, 32, 32},
		{LevelDefault, 32, 32},
		{LevelBetter, 32, 4},
		{LevelBest, 32, 4},
		{LevelBetter, 2, 2},
		{LevelBest, 1, 1},
	} {
		require.Equal(t, tc.want, zstdEncoderConcurrency(tc.level, tc.procs), "level %d, %d CPUs", tc.level, tc.procs)
	}
}

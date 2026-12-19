package compression

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"io"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"weak"

	"github.com/stretchr/testify/require"
)

func Test_ConfigDefault(t *testing.T) {
	t.Parallel()
	require.Equal(t, ConfigDefault, configDefault())
	require.Equal(t, Config{Algorithm: Zstd, Level: LevelDefault, MinSize: 1024, MaxSize: 8 << 20}, configDefault(Config{}))
	require.Equal(t, 1024, configDefault(Config{MinSize: -5}).MinSize)
	require.Equal(t, 8<<20, configDefault(Config{MaxSize: -1}).MaxSize)
	require.Equal(t, 512<<20, configDefault(Config{MaxSize: 1 << 30}).MaxSize, "MaxSize stops at the format's limit")
	require.Equal(t, Config{Algorithm: Zstd, Level: LevelDisabled, MinSize: 1, MaxSize: 4096},
		configDefault(Config{Level: LevelDisabled, MinSize: 1, MaxSize: 4096}))
	// An unknown level falls back to the default, as in Fiber's compress middleware.
	for _, l := range []Level{-2, 4, 7} {
		require.Equal(t, LevelDefault, configDefault(Config{Level: l}).Level, "level %d", l)
	}
}

// Not parallel: it changes ConfigDefault.
func Test_ConfigDefault_CapsAChangedDefault(t *testing.T) {
	saved := ConfigDefault
	defer func() { ConfigDefault = saved }()
	// An application may raise ConfigDefault.MaxSize and call New without a Config; values over the format's limit
	// would then be compressed into headers that decode refuses.
	ConfigDefault.MaxSize = 1 << 30
	require.Equal(t, 512<<20, configDefault().MaxSize)
}

func Test_Levels_MatchFiberCompress(t *testing.T) {
	t.Parallel()
	// The names and values of Fiber's middleware/compress levels, so a level means the same in both; LevelBetter
	// comes after them.
	for want, l := range map[int]Level{-1: LevelDisabled, 0: LevelDefault, 1: LevelBestSpeed, 2: LevelBestCompression, 3: LevelBetter} {
		require.Equal(t, want, int(l))
	}
}

func Test_NewCodec_RejectsAnUnknownAlgorithm(t *testing.T) {
	t.Parallel()
	_, err := newCodec(Config{Algorithm: 9})
	require.EqualError(t, err, "compression: unknown algorithm 9")
}

func Test_NewCodec_FillsAndChecksTheConfigItself(t *testing.T) {
	t.Parallel()
	val := textValue(16 << 10)
	want := mustCodec(t, Config{Algorithm: Zstd, Level: LevelDefault, MinSize: 1024, MaxSize: 8 << 20}).encode(val)
	require.Equal(t, []byte("\xc1GFZ\x01"), want[:5])
	// No Config, an empty one and unknown levels all give the default codec, with no error.
	c, err := newCodec()
	require.NoError(t, err)
	require.Equal(t, want, c.encode(val))
	for _, cfg := range []Config{{}, {Level: 7}, {Level: -2}, {MinSize: -1, MaxSize: -1}} {
		c, err := newCodec(cfg)
		require.NoError(t, err, "%+v", cfg)
		require.Equal(t, want, c.encode(val), "%+v", cfg)
	}
}

func Test_Encode_StoresSmallValuesAsIs(t *testing.T) {
	t.Parallel()
	val := textValue(1023)
	require.Equal(t, val, mustCodec(t, Config{}).encode(val))
}

func Test_Encode_LevelDisabledStoresAsIs(t *testing.T) {
	t.Parallel()
	val := textValue(16 << 10)
	require.Equal(t, val, mustCodec(t, Config{MinSize: 1, Level: LevelDisabled}).encode(val))
}

func Test_Encode_StoresIncompressibleAsIs(t *testing.T) {
	t.Parallel()
	c := mustCodec(t, Config{MinSize: 1})
	for _, val := range [][]byte{randomValue(4096), gzipped(textValue(16 << 10))} {
		require.Equal(t, val, c.encode(val))
	}
}

func Test_Encode_StoresValuesOverMaxSizeAsIs(t *testing.T) {
	t.Parallel()
	c := mustCodec(t, Config{MinSize: 1, MaxSize: 2048})
	val := textValue(4096)
	require.Equal(t, val, c.encode(val))
	require.Equal(t, byte(Zstd), c.encode(textValue(2048))[len(magic)], "a value of exactly MaxSize is compressed")
	// The default MaxSize is 8 MiB.
	over := textValue(8<<20 + 1)
	require.Equal(t, over, mustCodec(t, Config{}).encode(over))
}

// Not parallel: it measures the bytes the process allocates while decode runs.
func Test_Decode_RefusesClaimsOverMaxSize(t *testing.T) {
	val := textValue(4 << 20)
	stored := mustCodec(t, Config{MinSize: 1}).encode(val)
	small := reader(t, 1<<20)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got, err := small.decode(stored)
	runtime.ReadMemStats(&after)
	require.ErrorIs(t, err, ErrTooLarge)
	require.NotErrorIs(t, err, ErrCorrupt, "a value over MaxSize is not damaged")
	require.Nil(t, got)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(64<<10), "refused before the value is allocated")
	got, err = reader(t, 4<<20).decode(stored)
	require.NoError(t, err, "a value of exactly MaxSize is read")
	require.Equal(t, val, got)
}

func Test_Encode_StoresAsIsWhenCompressionFails(t *testing.T) {
	t.Parallel()
	c := mustCodec(t, Config{MinSize: 1})
	c.compress = func(_, _ []byte) ([]byte, error) { return nil, errors.New("boom") }
	val := textValue(4096)
	require.Equal(t, val, c.encode(val))
}

func Test_Encode_ReturnsExactlySizedValues(t *testing.T) {
	t.Parallel()
	// A store that keeps the slice it is given must not hold a buffer the size of the original behind a smaller value.
	for _, a := range allAlgorithms {
		stored := mustCodec(t, Config{Algorithm: a}).encode(textValue(16 << 10))
		require.Equal(t, len(stored), cap(stored), a.String())
	}
}

func Test_Encode_StoresIntegersAsIs(t *testing.T) {
	t.Parallel()
	// An integer stays readable by a store's IncrementWithContext even where MinSize lets it be compressed; zlib's
	// higher levels would otherwise shrink these.
	for _, l := range allLevels {
		c := mustCodec(t, Config{Algorithm: Zlib, Level: l, MinSize: 1})
		for _, v := range []string{"1111111111111111111", "-1111111111111111111", "0000000000000000000"} {
			require.Equal(t, []byte(v), c.encode([]byte(v)), "level %d %q", l, v)
		}
	}
	// A longer run of digits is no int64, and compresses like any other value (zlib's faster levels store inputs this
	// short as they are, so the best level shows it).
	c := mustCodec(t, Config{Algorithm: Zlib, Level: LevelBestCompression, MinSize: 1})
	require.Equal(t, byte(Zlib), c.encode(bytes.Repeat([]byte("1"), 64))[4])
}

func Test_Encode_StoresZeroPaddedIntegersAsIs(t *testing.T) {
	t.Parallel()
	// strconv.ParseInt, which the Memory store's IncrementWithContext uses, reads any number of leading zeros, so these
	// are integers however long they are.
	c := mustCodec(t, Config{})
	zeros := func(n int) []byte { return bytes.Repeat([]byte("0"), n) }
	for _, v := range [][]byte{
		zeros(1024),
		append(append([]byte("-"), zeros(2000)...), "42"...),
		append(append([]byte("+"), zeros(4096)...), "9223372036854775807"...),
	} {
		require.Equal(t, v, c.encode(v), "%.12q... (%d bytes)", v, len(v))
	}
	// One more than the largest int64 is no integer, and compresses like any other value.
	require.Equal(t, byte(Zstd), c.encode(append(zeros(1024), "9223372036854775808"...))[4])
}

// isIntegerCases are inputs where a classifier and strconv.ParseInt could disagree.
var isIntegerCases = []string{
	"", "-", "+", "0", "-0", "+0", "000", "007", "-007", "+007", "00-1", "00+5", "0-0", "+-1", "--1", "-+1",
	"9223372036854775807", "9223372036854775808", "-9223372036854775808", "-9223372036854775809",
	"0009223372036854775807", "-0009223372036854775808", "1_000", " 1", "1 ", "0x10", "\u0661",
	strings.Repeat("0", 1024) + "-1", strings.Repeat("0", 1024) + "+1", strings.Repeat("0", 1024) + "42",
	"-" + strings.Repeat("0", 1024) + "9223372036854775808",
}

func Test_IsInteger_AgreesWithParseInt(t *testing.T) {
	t.Parallel()
	for _, v := range isIntegerCases {
		_, err := strconv.ParseInt(v, 10, 64)
		require.Equal(t, err == nil, isInteger([]byte(v)), "%.40q", v)
	}
}

func FuzzIsInteger(f *testing.F) {
	for _, v := range isIntegerCases {
		f.Add(v)
	}
	f.Fuzz(func(t *testing.T, v string) {
		_, err := strconv.ParseInt(v, 10, 64)
		require.Equal(t, err == nil, isInteger([]byte(v)), "%.40q", v)
	})
}

// Not parallel: it watches what the collector frees.
func Test_Zlib_PoolDoesNotKeepThePayload(t *testing.T) {
	stored := mustCodec(t, Config{Algorithm: Zlib, MinSize: 1}).encode(textValue(64 << 10))
	for name, input := range map[string][]byte{"valid": stored, "trailing data": append(slices.Clone(stored), "junk"...)} {
		payload := func() weak.Pointer[byte] {
			buf := make([]byte, len(input)) // only decode, and the reader it pools, can reach this array
			copy(buf, input)
			p := weak.Make(&buf[0])
			_, _ = reader(t, maxValueSize).decode(buf)
			return p
		}()
		// The reader goes back to a sync.Pool, which keeps it through one collection.
		runtime.GC()
		require.Nil(t, payload.Value(), "%s: the pooled zlib reader still holds the payload", name)
	}
}

func Test_Encode_CompressesWithHeader(t *testing.T) {
	t.Parallel()
	val := textValue(16 << 10)
	stored := mustCodec(t, Config{}).encode(val)
	require.Less(t, len(stored), len(val))
	require.Equal(t, []byte("\xc1GFZ\x01"), stored[:5])
	size, n := binary.Uvarint(stored[5:])
	require.Positive(t, n)
	require.Equal(t, uint64(len(val)), size)
}

func Test_Encode_EscapesValuesThatStartWithMagic(t *testing.T) {
	t.Parallel()
	c := mustCodec(t, Config{})
	for _, val := range [][]byte{
		[]byte("\xc1GFZ"), []byte("\xc1GFZ\x00"), []byte("\xc1GFZ\x01short"),
		append([]byte("\xc1GFZ"), randomValue(4096)...),
	} {
		stored := c.encode(val)
		require.Equal(t, append([]byte("\xc1GFZ\x00"), val...), stored)
		got, err := reader(t, maxValueSize).decode(stored)
		require.NoError(t, err)
		require.Equal(t, val, got)
	}
	val := append([]byte("\xc1GFZ"), textValue(16<<10)...) // compressible: compressed like any other value
	stored := c.encode(val)
	require.Equal(t, byte(Zstd), stored[4])
	got, err := reader(t, maxValueSize).decode(stored)
	require.NoError(t, err)
	require.Equal(t, val, got)
}

func Test_Decode_ReturnsRawValuesUnchanged(t *testing.T) {
	t.Parallel()
	for _, raw := range [][]byte{
		[]byte("12345"), []byte(`{"a":1}`), stampedValue(2048), gzipped(textValue(4096)),
		randomValue(64), {}, []byte("\xc1GF"),
	} {
		got, err := reader(t, maxValueSize).decode(raw)
		require.NoError(t, err)
		require.Equal(t, raw, got)
	}
}

func Test_Decode_RejectsCorruptValues(t *testing.T) {
	t.Parallel()
	cases := map[string][]byte{
		"magic only":        []byte("\xc1GFZ"),
		"unknown algorithm": []byte("\xc1GFZ\x09\x05abcde"),
		"no length":         []byte("\xc1GFZ\x01"),
		"bad length":        append([]byte("\xc1GFZ\x01"), bytes.Repeat([]byte{0xff}, 11)...),
		"over the cap":      append(binary.AppendUvarint([]byte("\xc1GFZ\x01"), maxValueSize+1), make([]byte, 1<<16)...),
	}
	for _, a := range allAlgorithms {
		valid := mustCodec(t, Config{Algorithm: a, MinSize: 1}).encode(textValue(4096))
		header := []byte(magic + string(byte(a)))
		cases[a.String()+" garbage payload"] = append(binary.AppendUvarint(header, 100), "this is not a valid payload"...)
		cases[a.String()+" length too large"] = withLength(valid, 4097)
		cases[a.String()+" length too small"] = withLength(valid, 4095)
		cases[a.String()+" truncated"] = valid[:len(valid)-3]
		cases[a.String()+" trailing data"] = append(slices.Clone(valid), "junk"...)
	}
	for name, stored := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := reader(t, maxValueSize).decode(stored)
			require.ErrorIs(t, err, ErrCorrupt)
			require.Nil(t, got)
		})
	}
}

// Not parallel: it measures the bytes the process allocates while decode runs.
func Test_Decode_RefusesLengthsThePayloadCannotReach(t *testing.T) {
	r := reader(t, maxValueSize)
	for _, a := range allAlgorithms {
		stored := append(binary.AppendUvarint([]byte(magic+string(byte(a))), maxValueSize), "tiny"...)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		got, err := r.decode(stored)
		runtime.ReadMemStats(&after)
		require.ErrorIs(t, err, ErrCorrupt)
		require.Nil(t, got)
		require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(1<<20), a.String())
	}
}

func Test_MaxRatio_HoldsForTheEncoders(t *testing.T) {
	t.Parallel()
	zeros := make([]byte, 4<<20) // the most compressible input there is
	for _, a := range allAlgorithms {
		im, ok := implFor(a)
		require.True(t, ok)
		for _, l := range allLevels {
			stored := mustCodec(t, Config{Algorithm: a, Level: l, MinSize: 1}).encode(zeros)
			require.LessOrEqual(t, uint64(len(zeros)), im.maxRatio*uint64(len(payloadOf(stored))), "%s %d", a, l)
			got, err := reader(t, maxValueSize).decode(stored)
			require.NoError(t, err)
			require.Equal(t, zeros, got)
		}
	}
}

func Test_RoundTrip(t *testing.T) {
	t.Parallel()
	for _, a := range allAlgorithms {
		for _, l := range allLevels {
			c := mustCodec(t, Config{Algorithm: a, Level: l})
			for _, size := range []int{1, 1023, 1024, 64 << 10, 1 << 20} {
				for kind, val := range map[string][]byte{"text": textValue(size), "random": randomValue(size), "stamped": stampedValue(size)} {
					stored := c.encode(val)
					got, err := reader(t, maxValueSize).decode(stored)
					require.NoError(t, err, "%s %d %s %d", a, l, kind, size)
					require.Equal(t, val, got)
					if kind == "text" && size >= 1024 {
						require.Equal(t, byte(a), stored[4])
						require.Less(t, len(stored), len(val))
					}
				}
			}
		}
	}
}

func FuzzDecode(f *testing.F) {
	for _, a := range allAlgorithms {
		f.Add(mustCodec(f, Config{Algorithm: a, MinSize: 1}).encode(textValue(2048)))
	}
	f.Add([]byte("\xc1GFZ\x00x"))
	f.Add([]byte("plain"))
	f.Fuzz(func(t *testing.T, stored []byte) {
		// The small cap keeps any input from allocating more than 1 MiB for the value.
		got, err := reader(t, 1<<20).decode(stored)
		if err != nil {
			require.True(t, errors.Is(err, ErrCorrupt) || errors.Is(err, ErrTooLarge), "%v", err)
			require.Nil(t, got)
			return
		}
		if !bytes.HasPrefix(stored, []byte(magic)) {
			require.Equal(t, stored, got)
		}
	})
}

func FuzzRoundTrip(f *testing.F) {
	f.Add([]byte("hello, hello, hello, hello"), uint8(0), uint8(0))
	f.Add(textValue(4096), uint8(1), uint8(3))
	f.Add([]byte("\xc1GFZ\x01"), uint8(2), uint8(1))
	f.Fuzz(func(t *testing.T, val []byte, algorithm, level uint8) {
		if len(val) == 0 {
			return
		}
		c := mustCodec(t, Config{
			Algorithm: allAlgorithms[int(algorithm)%len(allAlgorithms)],
			Level:     allLevels[int(level)%len(allLevels)],
			MinSize:   1,
		})
		got, err := reader(t, maxValueSize).decode(c.encode(val))
		require.NoError(t, err)
		require.Equal(t, val, got)
	})
}

func Test_Levels_TradeSpeedForSize(t *testing.T) {
	t.Parallel()
	val := textValue(64 << 10)
	for _, a := range allAlgorithms {
		fastest := mustCodec(t, Config{Algorithm: a, Level: LevelBestSpeed}).encode(val)
		best := mustCodec(t, Config{Algorithm: a, Level: LevelBestCompression}).encode(val)
		require.Less(t, len(best), len(fastest), a.String())
	}
}

func Test_Zlib_PayloadIsAStandardStream(t *testing.T) {
	t.Parallel()
	val := textValue(16 << 10)
	// compress/zlib from the standard library, not the package the codec uses.
	r, err := zlib.NewReader(bytes.NewReader(payloadOf(mustCodec(t, Config{Algorithm: Zlib}).encode(val))))
	require.NoError(t, err)
	got, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, val, got)
}

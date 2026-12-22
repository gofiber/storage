package nats

import (
	"bytes"
	"encoding/gob"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// gobEncode encodes v with encoding/gob, as earlier versions of the driver did.
func gobEncode(t testing.TB, v any) []byte {
	t.Helper()

	var buf bytes.Buffer
	require.NoError(t, gob.NewEncoder(&buf).Encode(v))
	return buf.Bytes()
}

// Test_Entry_Gob holds the hand-written encoding to encoding/gob in both directions.
func Test_Entry_Gob(t *testing.T) {
	// gob numbers types in the order a program first uses them, and this test has no say in what ran before it.
	sameNumber := bytes.HasPrefix(gobEncode(t, entry{}), []byte(gobPrefix))

	for _, size := range []int{1, 2, 126, 127, 128, 129, 255, 256, 1 << 10, 1<<16 - 1, 1 << 16, 1 << 20} {
		for _, expiry := range []int64{0, 1, 63, 64, 127, 128, math.MaxUint32, 1 << 32, time.Now().Unix(), math.MaxInt64} {
			want := entry{Data: bytes.Repeat([]byte{0xAB}, size), Expiry: expiry}
			name := fmt.Sprintf("size %d, expiry %d", size, expiry)

			stored := encodeEntry(want.Data, want.Expiry)
			if sameNumber {
				require.True(t, bytes.Equal(gobEncode(t, want), stored), name)
			}

			// What this version writes, earlier versions read.
			var got entry
			require.NoError(t, gob.NewDecoder(bytes.NewReader(stored)).Decode(&got), name)
			require.Equal(t, want.Expiry, got.Expiry, name)
			require.True(t, bytes.Equal(want.Data, got.Data), name)

			got, ok := parseEntry(stored)
			require.True(t, ok, name)
			require.Equal(t, want.Expiry, got.Expiry, name)
			require.True(t, bytes.Equal(want.Data, got.Data), name)

			// What earlier versions wrote, this version reads.
			data, expired, err := decodeEntry(gobEncode(t, want))
			require.NoError(t, err, name)
			require.Equal(t, expiry != 0 && expiry <= time.Now().Unix(), expired, name)
			require.True(t, bytes.Equal(want.Data, data), name)
		}
	}
}

func Test_Entry_Decode_Falls_Back_To_Gob(t *testing.T) {
	// The same stream with the type numbered 65, as in a program that used gob for another type first.
	renumbered := bytes.ReplaceAll(encodeEntry([]byte("doe"), math.MaxInt64), []byte(gobTypeID), []byte("\xff\x82"))
	renumbered = append([]byte("\x27\xff\x81"), renumbered[2:]...)

	// A field added by a later version is ignored.
	type entryV2 struct {
		Data   []byte
		Expiry int64
		Extra  string
	}
	for name, stored := range map[string][]byte{
		"other number": renumbered,
		"other fields": gobEncode(t, entryV2{Data: []byte("doe"), Expiry: math.MaxInt64, Extra: "x"}),
		"data left out": gobEncode(t, struct {
			Expiry int64
		}{Expiry: math.MaxInt64}),
		"trailing bytes": append(encodeEntry([]byte("doe"), math.MaxInt64), "more"...),
	} {
		_, ok := parseEntry(stored)
		require.False(t, ok, name)
		data, expired, err := decodeEntry(stored)
		require.NoError(t, err, name)
		require.False(t, expired, name)
		if name != "data left out" {
			require.Equal(t, []byte("doe"), data, name)
		}
	}

	// A negative expiry is long past; encodeEntry never writes one.
	data, expired, err := decodeEntry(gobEncode(t, entry{Data: []byte("doe"), Expiry: -1}))
	require.NoError(t, err)
	require.True(t, expired)
	require.Equal(t, []byte("doe"), data)
}

func Test_Entry_Truncated(t *testing.T) {
	for _, stored := range [][]byte{
		encodeEntry([]byte("doe"), 0),
		encodeEntry([]byte("doe"), time.Now().Unix()),
		encodeEntry(bytes.Repeat([]byte("doe"), 100), math.MaxInt64),
	} {
		for n := range len(stored) {
			_, ok := parseEntry(stored[:n])
			require.False(t, ok, "%d of %d bytes", n, len(stored))
			_, _, err := decodeEntry(stored[:n])
			require.Error(t, err, "%d of %d bytes", n, len(stored))
		}
	}
}

func Test_Entry_Data_Cannot_Grow_Into_The_Stream(t *testing.T) {
	stored := encodeEntry([]byte("doe"), math.MaxInt64)
	want := bytes.Clone(stored)
	data, _, err := decodeEntry(stored)
	require.NoError(t, err)
	_ = append(data, "overwritten"...)
	require.Equal(t, want, stored)
}

func FuzzParseEntry(f *testing.F) {
	f.Add(encodeEntry([]byte("doe"), 0))
	f.Add(encodeEntry(bytes.Repeat([]byte("doe"), 100), math.MaxInt64))
	f.Fuzz(func(t *testing.T, stored []byte) {
		got, ok := parseEntry(stored)
		if !ok {
			return
		}
		// Whatever parseEntry takes, gob must read the same way.
		var want entry
		require.NoError(t, gob.NewDecoder(bytes.NewReader(stored)).Decode(&want))
		require.Equal(t, want.Expiry, got.Expiry)
		require.True(t, bytes.Equal(want.Data, got.Data))
	})
}

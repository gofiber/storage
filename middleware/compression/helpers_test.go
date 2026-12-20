package compression

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// allAlgorithms lists every algorithm that has an implementation, so the tests cover a new one without it being
// added here. Test_Algorithms_KeepTheirIdsAndNames checks the list itself.
var allAlgorithms = func() []Algorithm {
	var all []Algorithm
	for id := range impls {
		if _, ok := implFor(Algorithm(id)); ok {
			all = append(all, Algorithm(id))
		}
	}
	return all
}()

// allLevels lists every level, the default included.
var allLevels = []Level{LevelBestSpeed, LevelDefault, LevelBetter, LevelBestCompression}

// textValue returns exactly n bytes of HTML-like text, which compresses like a real page.
func textValue(n int) []byte {
	b := make([]byte, 0, n+128)
	for i := 0; len(b) < n; i++ {
		b = fmt.Appendf(b, "<li id=\"item-%d\"><a href=\"/products/%d\">Product %d</a> costs $%d.%02d</li>\n", i, i*7, i, i%100, i%97)
	}
	return b[:n]
}

// randomValue returns n bytes that do not compress, the same on every run.
func randomValue(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte{}).Read(b)
	return b
}

// stampedValue returns the first n bytes of a body as Fiber's cache middleware stores it in an external storage:
// an 8-byte big-endian generation, then the body.
func stampedValue(n int) []byte {
	return append(binary.BigEndian.AppendUint64(nil, 42), textValue(n)...)[:n]
}

// gzipped returns b compressed with gzip, like a body that Fiber's compress middleware produced.
func gzipped(b []byte) []byte {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(b); err != nil {
		panic(err)
	}
	if err := w.Close(); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// withLength returns a compressed value with the length in its header replaced by size.
func withLength(stored []byte, size uint64) []byte {
	_, n := binary.Uvarint(stored[len(magic)+1:])
	out := binary.AppendUvarint(slices.Clone(stored[:len(magic)+1]), size)
	return append(out, stored[len(magic)+1+n:]...)
}

// payloadOf returns the bytes after a compressed value's header.
func payloadOf(stored []byte) []byte {
	_, n := binary.Uvarint(stored[len(magic)+1:])
	return stored[len(magic)+1+n:]
}

// mustCodec returns the codec for cfg.
func mustCodec(tb testing.TB, cfg Config) codec {
	tb.Helper()
	c, err := newCodec(cfg)
	require.NoError(tb, err)
	return c
}

// reader returns a codec that reads values of up to maxSize bytes. It is disabled, so it builds no compressor.
func reader(tb testing.TB, maxSize int) codec {
	tb.Helper()
	return mustCodec(tb, Config{Level: LevelDisabled, MaxSize: maxSize})
}

package compression

import (
	"errors"
	"fmt"
	"slices"

	"github.com/klauspost/compress/s2"
)

// snappyImpl is the Snappy implementation.
var snappyImpl = impl{
	name:          "snappy",
	newCompressor: snappyCompressor,
	decompress:    snappyDecompress,
	// A 3-byte copy writes at most 64 bytes.
	maxRatio: 22,
}

// snappyEncoders maps each Level to an s2 encoder that writes the snappy block format.
var snappyEncoders = [...]func(dst, src []byte) []byte{
	LevelDefault:         s2.EncodeSnappy,
	LevelBestSpeed:       s2.EncodeSnappy,
	LevelBestCompression: s2.EncodeSnappyBest,
	LevelBetter:          s2.EncodeSnappyBetter,
}

func snappyCompressor(l Level) (compressFunc, error) {
	encode := snappyEncoders[l]
	return func(dst, src []byte) ([]byte, error) {
		bound := s2.MaxEncodedLen(len(src))
		if bound < 0 {
			return nil, errors.New("value too large for snappy")
		}
		// The encoders write at the start of the slice they are given when it has room for the bound.
		dst = slices.Grow(dst, bound)
		out := encode(dst[len(dst):len(dst)+bound], src)
		return dst[:len(dst)+len(out)], nil
	}, nil
}

func snappyDecompress(src []byte, size int) ([]byte, error) {
	n, err := s2.DecodedLen(src)
	if err != nil {
		return nil, err
	}
	if n != size {
		return nil, fmt.Errorf("the payload holds %d bytes, the header says %d", n, size)
	}
	return s2.Decode(make([]byte, size), src)
}

package compression

import (
	"errors"
	"fmt"
	"runtime"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// zstdImpl is the Zstd implementation.
var zstdImpl = impl{
	name:          "zstd",
	newCompressor: zstdCompressor,
	decompress:    zstdDecompress,
	// A 4-byte RLE block decodes to 128 KiB.
	maxRatio: 32768,
}

// zstdEncoders builds one encoder per level on first use. EncodeAll is safe for concurrent use and starts no
// goroutines, so each encoder is shared by every wrapper and never closed.
var zstdEncoders = [...]func() (*zstd.Encoder, error){
	LevelDefault:         newZstdEncoder(LevelDefault, zstd.SpeedDefault),
	LevelBestSpeed:       newZstdEncoder(LevelBestSpeed, zstd.SpeedFastest),
	LevelBestCompression: newZstdEncoder(LevelBestCompression, zstd.SpeedBestCompression),
	LevelBetter:          newZstdEncoder(LevelBetter, zstd.SpeedBetterCompression),
}

func newZstdEncoder(l Level, level zstd.EncoderLevel) func() (*zstd.Encoder, error) {
	return sync.OnceValues(func() (*zstd.Encoder, error) {
		return zstd.NewWriter(nil,
			zstd.WithEncoderLevel(level),
			zstd.WithEncoderConcurrency(zstdEncoderConcurrency(l, runtime.GOMAXPROCS(0))),
		)
	})
}

// zstdHeavyEncoders is the most encoders LevelBetter and LevelBestCompression keep. Each holds about 20 MB and 50 MB
// of match tables, and the library keeps one per CPU by default: 0.6 and 1.6 GB on a 32-core server.
const zstdHeavyEncoders = 4

// zstdEncoderConcurrency returns how many encoders level l keeps, and so how many values it compresses at once,
// given procs CPUs.
func zstdEncoderConcurrency(l Level, procs int) int {
	if l == LevelBetter || l == LevelBestCompression {
		return min(procs, zstdHeavyEncoders)
	}
	return procs
}

// zstdDecoder is shared like the encoders. It runs up to GOMAXPROCS decodes at once, where the library's default is
// at most 4, and DecodeAll stops at the capacity it is given, which zstdDecompress sets to the header's length.
var zstdDecoder = sync.OnceValues(func() (*zstd.Decoder, error) {
	return zstd.NewReader(nil,
		zstd.WithDecoderConcurrency(0),
		zstd.WithDecoderMaxMemory(maxValueSize),
		zstd.WithDecodeAllCapLimit(true),
	)
})

func zstdCompressor(l Level) (compressFunc, error) {
	enc, err := zstdEncoders[l]()
	if err != nil {
		return nil, err
	}
	return func(dst, src []byte) ([]byte, error) {
		return enc.EncodeAll(src, dst), nil
	}, nil
}

// zstdMaxUnsized is the largest length a header may claim for a frame that does not state its own size. The encoder
// states it for every value of 256 bytes and more, and decoding allocates the claimed length up front.
const zstdMaxUnsized = 64 << 10

func zstdDecompress(src []byte, size int) ([]byte, error) {
	// The frame header is checked before anything is allocated, so a claim the frame contradicts costs nothing. A
	// frame that states its size must agree with the header, which also rules out a second frame after it.
	var h zstd.Header
	if err := h.Decode(src); err != nil {
		return nil, err
	}
	switch {
	case h.Skippable:
		return nil, errors.New("a skippable frame")
	case h.HasFCS && h.FrameContentSize != uint64(size):
		return nil, fmt.Errorf("the frame holds %d bytes, the header says %d", h.FrameContentSize, size)
	case !h.HasFCS && size > zstdMaxUnsized:
		return nil, fmt.Errorf("the header claims %d bytes for a frame that does not state its size", size)
	}
	dec, err := zstdDecoder()
	if err != nil {
		return nil, err
	}
	out, err := dec.DecodeAll(src, make([]byte, 0, size))
	if err != nil {
		return nil, err
	}
	if len(out) != size {
		return nil, fmt.Errorf("decoded %d bytes, the header says %d", len(out), size)
	}
	return out, nil
}

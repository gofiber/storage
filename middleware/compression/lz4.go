package compression

import (
	"fmt"
	"slices"
	"sync"

	"github.com/pierrec/lz4/v4"
)

// lz4Impl is the LZ4 implementation.
var lz4Impl = impl{
	name:          "lz4",
	newCompressor: lz4Compressor,
	decompress:    lz4Decompress,
	// Each extra byte of a match's length adds at most 255 to it.
	maxRatio: 255,
}

// lz4Block is an lz4 block compressor. Each keeps a hash table between calls and is not safe for concurrent use.
type lz4Block interface {
	CompressBlock(src, dst []byte) (int, error)
}

// lz4Pools keeps the compressors of each level: the fast one for LevelBestSpeed and LevelDefault, the
// high-compression one at depth 4 for LevelBetter and 9 for LevelBestCompression.
var lz4Pools = [...]sync.Pool{
	LevelDefault:         {New: func() any { return new(lz4.Compressor) }},
	LevelBestSpeed:       {New: func() any { return new(lz4.Compressor) }},
	LevelBestCompression: {New: func() any { return &lz4.CompressorHC{Level: lz4.Level9} }},
	LevelBetter:          {New: func() any { return &lz4.CompressorHC{Level: lz4.Level4} }},
}

func lz4Compressor(l Level) (compressFunc, error) {
	pool := &lz4Pools[l]
	return func(dst, src []byte) ([]byte, error) {
		c, _ := pool.Get().(lz4Block)
		defer pool.Put(c)
		// The compressor writes at the start of the slice it is given; with room for the bound it always succeeds.
		bound := lz4.CompressBlockBound(len(src))
		dst = slices.Grow(dst, bound)
		n, err := c.CompressBlock(src, dst[len(dst):len(dst)+bound])
		if err != nil {
			return nil, err
		}
		return dst[:len(dst)+n], nil
	}, nil
}

func lz4Decompress(src []byte, size int) ([]byte, error) {
	out := make([]byte, size)
	n, err := lz4.UncompressBlock(src, out)
	if err != nil {
		return nil, err
	}
	if n != size {
		return nil, fmt.Errorf("decoded %d bytes, the header says %d", n, size)
	}
	return out, nil
}

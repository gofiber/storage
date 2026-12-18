package compression

// compressFunc appends the compressed form of src to dst.
type compressFunc func(dst, src []byte) ([]byte, error)

// decompressFunc returns the size bytes that src decodes to, and an error if it decodes to anything else.
type decompressFunc func(src []byte, size int) ([]byte, error)

// impl is one algorithm's implementation.
type impl struct {
	// newCompressor returns the compressor for a level.
	newCompressor func(Level) (compressFunc, error)

	// decompress decodes a payload.
	decompress decompressFunc

	// maxRatio is the most bytes one payload byte can decode to, from the format's own limits. A header that claims
	// more than this times its payload's length is corrupt.
	maxRatio uint64
}

// impls holds the implementations, indexed by Algorithm.
var impls = [...]impl{
	// A 4-byte RLE block decodes to 128 KiB.
	Zstd: {newCompressor: zstdCompressor, decompress: zstdDecompress, maxRatio: 32768},
	// Deflate's limit.
	Zlib: {newCompressor: zlibCompressor, decompress: zlibDecompress, maxRatio: 1032},
	// Each extra byte of a match's length adds at most 255 to it.
	LZ4: {newCompressor: lz4Compressor, decompress: lz4Decompress, maxRatio: 255},
	// A 3-byte copy writes at most 64 bytes.
	Snappy: {newCompressor: snappyCompressor, decompress: snappyDecompress, maxRatio: 22},
}

// implFor returns the implementation of a, and false when there is none.
func implFor(a Algorithm) (impl, bool) {
	if int(a) >= len(impls) || impls[a].decompress == nil {
		return impl{}, false
	}
	return impls[a], true
}

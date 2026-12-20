package compression

// compressFunc appends the compressed form of src to dst.
type compressFunc func(dst, src []byte) ([]byte, error)

// decompressFunc returns the size bytes that src decodes to, and an error if it decodes to anything else.
type decompressFunc func(src []byte, size int) ([]byte, error)

// impl is one algorithm's implementation. Each algorithm's file declares its own.
type impl struct {
	// name is what Algorithm.String returns.
	name string

	// newCompressor returns the compressor for a level, which is one configDefault lets through and is not
	// LevelDisabled.
	newCompressor func(Level) (compressFunc, error)

	// decompress decodes a payload.
	decompress decompressFunc

	// maxRatio is the most bytes one payload byte can decode to, from the format's own limits. A header that claims
	// more than this times its payload's length is corrupt.
	maxRatio uint64
}

// impls holds the implementations, indexed by Algorithm. A new algorithm adds its id to config.go, its
// implementation in a file of its own, and one line here; the tests then run against it.
var impls = [...]impl{
	Zstd:   zstdImpl,
	Zlib:   zlibImpl,
	LZ4:    lz4Impl,
	Snappy: snappyImpl,
}

// implFor returns the implementation of a, and false when there is none.
func implFor(a Algorithm) (impl, bool) {
	if int(a) >= len(impls) || impls[a].decompress == nil {
		return impl{}, false
	}
	return impls[a], true
}

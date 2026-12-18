package compression

import "fmt"

// Algorithm selects how new values are compressed. Its value is the id stored in front of every value it
// compressed, so a value is read back whatever configuration reads it; the values never change.
type Algorithm uint8

const (
	// Zstd is Zstandard, the best saving for its speed.
	Zstd Algorithm = 1
	// Zlib is zlib, a deflate stream: about the saving of Zstd, but slower to compress.
	Zlib Algorithm = 2
	// LZ4 is the lz4 block format: the fastest to decompress, and the smallest saving.
	LZ4 Algorithm = 3
	// Snappy is the snappy block format: fast both ways, saving between LZ4 and Zstd.
	Snappy Algorithm = 4
)

// String returns the algorithm's name.
func (a Algorithm) String() string {
	switch a {
	case Zstd:
		return "zstd"
	case Zlib:
		return "zlib"
	case LZ4:
		return "lz4"
	case Snappy:
		return "snappy"
	default:
		return fmt.Sprintf("algorithm(%d)", uint8(a))
	}
}

// Level trades compression speed for size. Reading a value never depends on the level that wrote it.
type Level int

const (
	// LevelDefault is each algorithm's usual balance of speed and size.
	LevelDefault Level = iota
	// LevelFastest compresses fastest and saves the least.
	LevelFastest
	// LevelBetter saves more than LevelDefault and takes longer.
	LevelBetter
	// LevelBest saves the most and is the slowest to compress.
	LevelBest
)

// Config defines the config for storage.
type Config struct {
	// Algorithm compresses new values. Values already stored with another algorithm are still read.
	//
	// Optional. Default is Zstd
	Algorithm Algorithm

	// Level trades compression speed for size.
	//
	// Optional. Default is LevelDefault
	Level Level

	// MinSize is the size in bytes from which a value is compressed. Smaller values are stored as they are.
	//
	// Optional. Default is 1024
	MinSize int

	// DecodeOnly stores new values uncompressed and still reads compressed ones. Turn it on everywhere before
	// compression is turned on across instances that share a store, and to turn compression off without losing data.
	//
	// Optional. Default is false
	DecodeOnly bool
}

// ConfigDefault is the default config
var ConfigDefault = Config{
	Algorithm:  Zstd,
	Level:      LevelDefault,
	MinSize:    1024,
	DecodeOnly: false,
}

// configDefault is a helper function to set default values
func configDefault(config ...Config) Config {
	// Return default config if nothing provided
	if len(config) < 1 {
		return ConfigDefault
	}

	// Override default config
	cfg := config[0]

	// Set default values
	if cfg.Algorithm == 0 {
		cfg.Algorithm = ConfigDefault.Algorithm
	}
	if cfg.MinSize <= 0 {
		cfg.MinSize = ConfigDefault.MinSize
	}
	return cfg
}

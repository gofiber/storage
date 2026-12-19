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

// Level trades compression speed for size. Its names and values are those of Fiber's compress middleware, with
// LevelBetter after them. Reading a value never depends on the level that wrote it.
type Level int

const (
	// LevelDisabled stores new values uncompressed and still reads compressed ones. Use it on every instance before
	// compression is turned on across instances that share a store, and to turn compression off without losing data.
	LevelDisabled Level = -1
	// LevelDefault is each algorithm's usual balance of speed and size.
	LevelDefault Level = 0
	// LevelBestSpeed compresses fastest and saves the least.
	LevelBestSpeed Level = 1
	// LevelBestCompression saves the most and is the slowest to compress.
	LevelBestCompression Level = 2
	// LevelBetter saves more than LevelDefault and takes less time than LevelBestCompression.
	LevelBetter Level = 3
)

// Config defines the config for storage.
type Config struct {
	// Algorithm compresses new values. Values already stored with another algorithm are still read.
	//
	// Optional. Default is Zstd
	Algorithm Algorithm

	// Level sets how new values are compressed. LevelDisabled stores them uncompressed and still reads compressed
	// ones. An unknown level is replaced by the default.
	//
	// Optional. Default is LevelDefault
	// LevelDisabled:        -1
	// LevelDefault:          0
	// LevelBestSpeed:        1
	// LevelBestCompression:  2
	// LevelBetter:           3
	Level Level

	// MinSize is the size in bytes from which a value is compressed. Smaller values are stored as they are.
	//
	// Optional. Default is 1024
	MinSize int

	// MaxSize is the size in bytes above which a value is stored uncompressed. On Get, a compressed value that claims
	// more is refused with ErrTooLarge before it is decompressed, so one Get never decompresses more than this.
	// An instance that reads a store needs a MaxSize at least as large as that of every instance that writes it.
	//
	// Optional. Default is 8 MiB (8 << 20); at most 512 MiB
	MaxSize int
}

// defaultMaxSize is the default MaxSize, and the one used when ConfigDefault.MaxSize has been changed to zero or less.
const defaultMaxSize = 8 << 20

// ConfigDefault is the default config
var ConfigDefault = Config{
	Algorithm: Zstd,
	Level:     LevelDefault,
	MinSize:   1024,
	MaxSize:   defaultMaxSize,
}

// configDefault is a helper function to set default values
func configDefault(config ...Config) Config {
	// Return default config if nothing provided, normalized too: an application may have changed ConfigDefault.
	if len(config) < 1 {
		return configDefault(ConfigDefault)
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
	if cfg.MaxSize <= 0 {
		cfg.MaxSize = ConfigDefault.MaxSize
	}
	// ConfigDefault may itself have been changed to a value that would turn the bound off.
	if cfg.MaxSize <= 0 {
		cfg.MaxSize = defaultMaxSize
	}
	if cfg.MaxSize > maxValueSize {
		cfg.MaxSize = maxValueSize
	}
	// As Fiber's compress middleware does, an unknown level falls back to the default, and to LevelDefault when
	// ConfigDefault.Level has been changed to an unknown level too.
	if cfg.Level < LevelDisabled || cfg.Level > LevelBetter {
		cfg.Level = ConfigDefault.Level
	}
	if cfg.Level < LevelDisabled || cfg.Level > LevelBetter {
		cfg.Level = LevelDefault
	}
	return cfg
}

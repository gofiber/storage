package ristretto

// Config defines the config for storage.
type Config struct {
	// NumCounters number of keys to track frequency of (10M).
	NumCounters int64

	// MaxCost maximum cost of cache (1GB). An entry costs the length of its value plus DefaultCost.
	MaxCost int64

	// BufferItems number of keys per Get buffer.
	BufferItems int64

	// DefaultCost is charged per entry on top of the length of its value.
	DefaultCost int64

	// SkipWaitForWrite makes Set of a key the cache already holds return without
	// waiting for the write buffer, which is faster. Set of a new key still waits:
	// Ristretto discards a second Set of a key whose first one is still buffered.
	//
	// Optional. Default is false
	SkipWaitForWrite bool
}

var ConfigDefault = Config{
	NumCounters:      1e7,
	MaxCost:          1 << 30,
	BufferItems:      64,
	DefaultCost:      1,
	SkipWaitForWrite: false,
}

func configDefault(config ...Config) Config {
	if len(config) < 1 {
		return ConfigDefault
	}
	cfg := config[0]

	if cfg.NumCounters < 1 {
		cfg.NumCounters = ConfigDefault.NumCounters
	}

	if cfg.MaxCost < 1 {
		cfg.MaxCost = ConfigDefault.MaxCost
	}

	if cfg.BufferItems < 1 {
		cfg.BufferItems = ConfigDefault.BufferItems
	}

	if cfg.DefaultCost < 1 {
		cfg.DefaultCost = ConfigDefault.DefaultCost
	}

	return cfg
}

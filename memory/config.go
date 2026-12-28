package memory

import "time"

// Config defines the config for storage.
type Config struct {
	// Time before deleting expired keys
	//
	// Default is 10 * time.Second
	GCInterval time.Duration

	// MaxEntries is the most entries the storage holds. Once it is full of entries
	// that have not expired, storing a new key returns ErrFull; the keys it holds
	// can still be read, updated and deleted.
	//
	// Optional. Default is 0, which means no limit
	MaxEntries int
}

// ConfigDefault is the default config
var ConfigDefault = Config{
	GCInterval: 10 * time.Second,
	MaxEntries: 0,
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
	if cfg.GCInterval <= 0 {
		cfg.GCInterval = ConfigDefault.GCInterval
	}
	if cfg.MaxEntries < 0 {
		cfg.MaxEntries = ConfigDefault.MaxEntries
	}
	return cfg
}

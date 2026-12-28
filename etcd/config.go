package etcd

import (
	"cmp"
	"crypto/tls"
	"time"
)

// defaultPrefix also covers a replaced ConfigDefault: without a prefix, Reset would delete every key in the cluster.
const defaultPrefix = "fiber_storage/"

// Config defines the config for storage.
type Config struct {
	// Endpoints is a list of URLs.
	Endpoints []string
	// DialTimeout is the timeout for failing to establish a connection.
	DialTimeout time.Duration
	// Username is a username for authentication.
	Username string
	// Password is a password for authentication.
	Password string
	// TLS holds the client secure credentials, if any.
	TLS *tls.Config
	// Prefix is put in front of every key, and Reset deletes the keys that start with it.
	// End it with a separator, or Reset also deletes the keys of a longer prefix.
	//
	// Optional. Default is "fiber_storage/"
	Prefix string
}

// ConfigDefault is the default config
var ConfigDefault = Config{
	Endpoints:   []string{"localhost:2379"},
	DialTimeout: 2 * time.Second,
	Username:    "",
	Password:    "",
	TLS:         nil,
	Prefix:      defaultPrefix,
}

// Helper function to set default values
func configDefault(config ...Config) Config {
	// Return default config if nothing provided
	if len(config) < 1 {
		cfg := ConfigDefault
		cfg.Prefix = cmp.Or(cfg.Prefix, defaultPrefix)
		return cfg
	}

	// Override default config
	cfg := config[0]
	// Set default values
	if cfg.Username == "" {
		cfg.Username = ConfigDefault.Username
	}
	if cfg.Password == "" {
		cfg.Password = ConfigDefault.Password
	}
	if cfg.DialTimeout == 0 {
		cfg.DialTimeout = ConfigDefault.DialTimeout
	}
	cfg.Prefix = cmp.Or(cfg.Prefix, ConfigDefault.Prefix, defaultPrefix)

	return cfg
}

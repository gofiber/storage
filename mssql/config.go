package mssql

import (
	"time"
)

// Config defines the config for storage.
type Config struct {
	// Connection string to use for DB. Will override all other authentication values if used
	//
	// Optional. Default is ""
	ConnectionURI string

	// Host name where the DB is hosted
	//
	// Optional. Default is "127.0.0.1"
	Host string

	// Port where the DB is listening on
	//
	// Optional. Default is 1433, or the port SQL Server Browser reports when Instance is set
	Port int

	// Server username
	//
	// Optional. Default is ""
	Username string

	// Server password
	//
	// Optional. Default is ""
	Password string

	// Instance name
	//
	// Optional. Default is ""
	Instance string

	// Database name
	//
	// Optional. Default is "fiber"
	Database string

	// Table name
	//
	// Optional. Default is "fiber_storage"
	Table string

	// The SSL mode for the connection
	//
	// Optional. Default is "disable"
	SslMode string

	// Reset clears any existing keys in existing Table
	//
	// Optional. Default is false
	Reset bool

	// Time before deleting expired keys
	//
	// Optional. Default is 10 * time.Second
	GCInterval time.Duration

	////////////////////////////////////
	// Adaptor related config options //
	////////////////////////////////////

	// Maximum wait for connection, in seconds. Zero or
	// n < 0 means wait indefinitely.
	timeout time.Duration
}

// The pool New opens is set up with these: at most maxOpenConns connections, of which maxIdleConns are kept idle,
// each reused for at most connMaxLifetime, short of the five minutes after which some middleboxes drop idle
// connections, rather than redialled every second under load. One passed to NewFromConnection is left as it is.
const (
	maxOpenConns    = 100
	maxIdleConns    = 100
	connMaxLifetime = 3 * time.Minute
)

// ConfigDefault is the default config
var ConfigDefault = Config{
	ConnectionURI: "",
	Host:          "127.0.0.1",
	Port:          1433,
	Database:      "fiber",
	Table:         "fiber_storage",
	SslMode:       "disable",
	Reset:         false,
	GCInterval:    10 * time.Second,
}

// Helper function to set default values
func configDefault(config ...Config) Config {
	// Return default config if nothing provided
	if len(config) < 1 {
		return ConfigDefault
	}

	// Override default config
	cfg := config[0]

	// Set default values
	if cfg.Host == "" {
		cfg.Host = ConfigDefault.Host
	}
	// With a port in the DSN go-mssqldb never looks the instance up, so a named instance gets no default.
	if cfg.Port <= 0 && cfg.Instance == "" {
		cfg.Port = ConfigDefault.Port
	}
	if cfg.Database == "" {
		cfg.Database = ConfigDefault.Database
	}
	if cfg.Table == "" {
		cfg.Table = ConfigDefault.Table
	}
	if cfg.SslMode == "" {
		cfg.SslMode = ConfigDefault.SslMode
	}
	if cfg.GCInterval <= 0 {
		cfg.GCInterval = ConfigDefault.GCInterval
	}
	return cfg
}

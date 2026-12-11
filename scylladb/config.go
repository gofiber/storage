package scylladb

import (
	"strings"

	"github.com/gocql/gocql"
)

type Config struct {
	// Session is provided by the user to use an existing ScyllaDb session
	//
	// Optional. Default is nil
	Session *gocql.Session

	// Keyspace name
	//
	// Optional. Default is the keyspace of Session if it has one, otherwise "fiber"
	Keyspace string

	// Hosts are an array of network addresses for establishing initial connections.
	// You have the flexibility to specify one or multiple addresses as needed.
	//
	// Optional. Default is "127.0.0.1"
	Hosts []string

	// Port where the ScyllaDb cluster is listening on
	//
	// Optional. Default is 9042
	Port int

	// Username for ScyllaDb cluster
	//
	// Optional. Default is ""
	Username string

	// Password for ScyllaDb cluster
	//
	// Optional. Default is ""
	Password string

	// Table name
	//
	// Optional. Default is "fiber_storage"
	Table string

	// Level of the consistency, also for the statements sent on Session
	//
	// Optional. Default is the level Session was opened with if it is set, "LOCAL_ONE" otherwise
	Consistency string

	// SslOpts configures TLS use.
	//
	// Optional. Default is nil
	SslOpts *gocql.SslOptions

	// Reset clears any existing keys in existing Table
	//
	// Optional. Default is false
	Reset bool

	// DisableInitialHostLookup disables the initial host lookup
	//
	// Optional. Default is false
	DisableInitialHostLookup bool
}

// ConfigDefault is the default config
var ConfigDefault = Config{
	Session:                  nil,
	Keyspace:                 "fiber",
	Hosts:                    []string{"127.0.0.1"},
	Username:                 "",
	Password:                 "",
	Port:                     9042,
	Table:                    "fiber_storage",
	Consistency:              "LOCAL_ONE",
	SslOpts:                  nil,
	Reset:                    false,
	DisableInitialHostLookup: false,
}

// sessionKeyspace returns the keyspace session is bound to; gocql only exposes it through a query.
func sessionKeyspace(session *gocql.Session) string {
	query := session.Query("")
	defer query.Release()
	return query.Keyspace()
}

// configDefault helps to set a default config
func configDefault(config ...Config) Config {
	// Return default config if nothing provided
	if len(config) < 1 {
		return ConfigDefault
	}

	// Override default config
	cfg := config[0]

	// Set default values
	if cfg.Hosts == nil {
		cfg.Hosts = ConfigDefault.Hosts
	}
	if cfg.Port <= 0 {
		cfg.Port = ConfigDefault.Port
	}
	if len(strings.TrimSpace(cfg.Table)) == 0 {
		cfg.Table = ConfigDefault.Table
	}
	if len(strings.TrimSpace(cfg.Keyspace)) == 0 {
		cfg.Keyspace = ConfigDefault.Keyspace
		// A borrowed session's keyspace is the namespace its owner chose; the statements are
		// qualified, so defaulting past it would put the data in a keyspace shared with others.
		if cfg.Session != nil {
			if keyspace := sessionKeyspace(cfg.Session); keyspace != "" {
				cfg.Keyspace = keyspace
			}
		}
	}
	if len(strings.TrimSpace(cfg.Consistency)) == 0 {
		// A borrowed session keeps the level it was opened with unless one is asked for.
		cfg.Consistency = ""
		if cfg.Session == nil {
			cfg.Consistency = ConfigDefault.Consistency
		}
	}
	return cfg
}

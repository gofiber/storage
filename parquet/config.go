package parquet

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Config defines the configuration options for Parquet storage.
type Config struct {
	// Path is the Parquet file the entries are saved to. Missing parent folders
	// are created. The lock file and the logs live beside it.
	//
	// Optional. Default is "./fiber.parquet"
	Path string

	// DisableWriteThrough keeps writes in memory until the Parquet file is next
	// written. When false, Set, Delete and Reset return once the change is
	// synced to a log, and a crash loses nothing that was confirmed. When true,
	// a crash loses the Sets and Deletes since the last file write, so a deleted
	// entry, such as a session, can come back. Reset writes the file before it
	// returns, so it is not undone.
	//
	// Optional. Default is false
	DisableWriteThrough bool

	// FlushInterval is how often the Parquet file is written, if something
	// changed. A negative value means the default.
	//
	// Optional. Default is 10 * time.Second
	FlushInterval time.Duration

	// GCInterval is how often expired entries are removed from memory. A negative
	// value means the default.
	//
	// Optional. Default is 10 * time.Second
	GCInterval time.Duration

	// MaxEntrySize is how many bytes an entry can have, key and value together. Set
	// returns an error for a larger one. Entries that are stored already stay when the
	// limit is lowered. Large values are expensive: while the file is written, one
	// needs about ten times its size in memory, and other calls wait while it is
	// copied. A negative value means the default, and more than 1 GB counts as 1 GB.
	//
	// Optional. Default is 1 << 20, which is 1 MB
	MaxEntrySize int

	// Columns are fields of JSON values that become columns of their own, in SQL
	// and in the file.
	//
	// Optional. Default is nil
	Columns []Column

	// Reset removes every stored entry when the storage is opened, as calling
	// Reset right after New would.
	//
	// Optional. Default is false
	Reset bool
}

// Column is a field of a JSON value that becomes a column. The column is null
// unless the value is a valid JSON object with that field and type.
type Column struct {
	// Name is the column's name in SQL and in the file. It must differ from the
	// other names and from those of the built-in columns: key, value, size,
	// created_at, expires_at and key_bytes. Names are compared without case. It
	// must be valid UTF-8 without a NUL byte.
	//
	// Required.
	Name string

	// Path is where the field is, with dots between the names of nested objects.
	// It does not index arrays.
	//
	// Optional. Default is Name
	Path string

	// Type is the type the field must have.
	//
	// Optional. Default is String
	Type ColumnType
}

// ColumnType is the type of a Column.
type ColumnType uint8

const (
	// String takes JSON strings.
	String ColumnType = iota
	// Int takes JSON numbers with a whole value that fits an int64.
	Int
	// Float takes JSON numbers in the range of a float64.
	Float
	// Bool takes true and false.
	Bool
)

// ConfigDefault is the default config.
var ConfigDefault = Config{
	Path:          "./fiber.parquet",
	FlushInterval: 10 * time.Second,
	GCInterval:    10 * time.Second,
	MaxEntrySize:  1 << 20,
}

// builtinDefault steps in for what is missing in ConfigDefault, which an app can replace.
var builtinDefault = ConfigDefault

func configDefault(config ...Config) Config {
	// Use the default config if nothing provided. It goes through the same steps,
	// because an app can have changed it.
	cfg := ConfigDefault
	if len(config) > 0 {
		cfg = config[0]
	}
	for _, d := range []Config{ConfigDefault, builtinDefault} {
		if cfg.Path == "" {
			cfg.Path = d.Path
		}
		if cfg.FlushInterval <= 0 {
			cfg.FlushInterval = d.FlushInterval
		}
		if cfg.GCInterval <= 0 {
			cfg.GCInterval = d.GCInterval
		}
		if cfg.MaxEntrySize <= 0 {
			cfg.MaxEntrySize = d.MaxEntrySize
		}
	}
	cfg.MaxEntrySize = min(cfg.MaxEntrySize, maxEntryBytes)
	// The storage keeps the columns, so the slice must not be shared.
	cfg.Columns = slices.Clone(cfg.Columns)
	for i := range cfg.Columns {
		if cfg.Columns[i].Path == "" {
			cfg.Columns[i].Path = cfg.Columns[i].Name
		}
	}
	return cfg
}

// checkColumns expects the paths to be filled in, as configDefault does.
func checkColumns(cols []Column) error {
	taken := map[string]bool{}
	for _, col := range fileColumns(nil) {
		taken[col.field.Name] = true
	}
	for i, col := range cols {
		name := strings.ToLower(col.Name) // DuckDB and Spark cannot tell names apart that differ only in case
		switch {
		case name == "":
			return fmt.Errorf("parquet: column %d has no name", i+1)
		case !utf8.ValidString(col.Name) || strings.Contains(col.Name, "\x00"):
			// DataFusion would fail on every query with the first kind, also on those
			// that leave the column out, and on SELECT * with the second.
			return fmt.Errorf("parquet: column %q has a name that SQL cannot use", col.Name)
		case taken[name]:
			return fmt.Errorf("parquet: column %q has the name of another column or of a built-in one", col.Name)
		case col.Type > Bool:
			return fmt.Errorf("parquet: column %q has an unknown type", col.Name)
		case slices.Contains(strings.Split(col.Path, "."), ""):
			return fmt.Errorf("parquet: column %q has an empty part in its path %q", col.Name, col.Path)
		}
		taken[name] = true
	}
	return nil
}

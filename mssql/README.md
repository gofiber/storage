---
id: mssql
title: MSSQL
---

![Release](https://img.shields.io/github/v/tag/gofiber/storage?filter=mssql*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://img.shields.io/github/actions/workflow/status/gofiber/storage/test-mssql.yml?label=Tests)

A MSSQL storage driver using [microsoft/go-mssqldb](https://github.com/microsoft/go-mssqldb).

### Table of Contents
- [Signatures](#signatures)
- [Installation](#installation)
- [Examples](#examples)
- [Config](#config)
- [Default Config](#default-config)

### Signatures
```go
func New(config ...Config) Storage
func NewFromConnection(db *sql.DB, config ...Config) *Storage
func (s *Storage) Get(key string) ([]byte, error)
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error)
func (s *Storage) Set(key string, val []byte, exp time.Duration) error
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error
func (s *Storage) Delete(key string) error
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error
func (s *Storage) Reset() error
func (s *Storage) ResetWithContext(ctx context.Context) error
func (s *Storage) Close() error
func (s *Storage) Conn() *sql.DB
```
**Note:** Expirations are stored with a one-second granularity and rounded up, so an entry is never dropped before its expiration but may outlive it by up to a second.

**Note:** A storage that creates its own pool opens at most 100 connections to the server and reuses each for up to three minutes; a call that finds all of them busy waits for one, or for its context to end. For other limits, pass your own `*sql.DB` to `NewFromConnection`.

**Migration:** Earlier versions looked for the index on the expiration column by its name, `e`, in the whole database, so only the first table created in a database got it and the garbage collection of every other table scanned the whole table on each run. `New` and `NewFromConnection` now run `CREATE INDEX e ON <table> (e)` on a table that lacks the index, which keeps the stored entries but blocks writes to the table while the index is built. On a large table, run the statement yourself before upgrading.

**Note:** Keys are compared byte for byte, so letter case, trailing spaces and bytes that are not valid UTF-8 are significant. A key may be up to 256 bytes long, and may not end with a NUL byte: SQL Server ignores trailing zero bytes when it compares binary values, so such a key would address the entry of the same key without them. `Set` with a value returns `ErrInvalidKey` for a key that breaks either rule (with an empty value, `Set` ignores any key), and `Get` and `Delete` treat a key ending in NUL as missing. An entry that an earlier version stored under a key ending in a NUL character keeps that byte through the migration below, so it is no longer reached by its key, and the same key without the NUL reaches it instead; look for such keys before upgrading.

**Migration:** Earlier versions created the key column as `VARCHAR(64)` and sent keys as `NVARCHAR`, so the server converted them to the column's code page: a byte that is not valid UTF-8, or a character the code page lacks, became one replacement character, and keys that differed only in letter case or trailing spaces shared one entry. `New` and `NewFromConnection` convert such a column to `VARBINARY(256)` and keep the stored entries: in one transaction that holds an exclusive lock on the table, they drop the primary key and the default of the column, copy it with `CONVERT(VARBINARY(256), k)` and restore both. The transaction gives up after waiting 5 seconds for the lock, needs the `ALTER` permission on the table, and if it fails `New` panics; on a large table, run the conversion yourself before upgrading. Entries stored under keys with non-ASCII characters keep the bytes of the code page and are not found by this version: they expire as before, and those without an expiration stay until `Reset`. A key column wider than 256 bytes is not converted, and `New` panics. Earlier versions cannot use a converted table: their `Set` fails, and their `Get` and `Delete` find nothing. Upgrade every instance that shares the table at once, and convert the column back before rolling back.

### Installation
MSSQL is tested on the 2 last [Go versions](https://golang.org/dl/) with support for modules. So make sure to initialize one first if you didn't do that yet:
```bash
go mod init github.com/<user>/<repo>
```
And then install the mssql implementation:
```bash
go get github.com/gofiber/storage/mssql/v2
```

### Examples
Import the storage package.
```go
import "github.com/gofiber/storage/mssql/v2"
```

You can use the following possibilities to create a storage:
```go
// Initialize default config
store := mssql.New()

// Initialize custom config
store := mssql.New(mssql.Config{
	Host:            "127.0.0.1",
	Port:            1433,
	Database:        "fiber",
	Table:           "fiber_storage",
	Reset:           false,
	GCInterval:      10 * time.Second,
	SslMode:         "disable",
})

// Initialize custom config using connection string
store := mssql.New(mssql.Config{
	ConnectionURI:   "sqlserver://user:password@localhost:1433?database=fiber"
	Reset:           false,
	GCInterval:      10 * time.Second,
})
```

### Config
```go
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

	// Reset clears any existing keys in existing Table
	//
	// Optional. Default is false
	Reset bool

	// Time before deleting expired keys
	//
	// Optional. Default is 10 * time.Second
	GCInterval time.Duration

	// The SSL mode for the connection
	//
	// Optional. Default is "disable"
	SslMode string
}
```

### Default Config
```go
var ConfigDefault = Config{
	ConnectionURI:   "",
	Host:            "127.0.0.1",
	Port:            1433,
	Database:        "fiber",
	Table:           "fiber_storage",
	Reset:           false,
	GCInterval:      10 * time.Second,
	SslMode:         "disable",
}
```

**Note:** With `Instance` set and `Port` left at zero, the instance's port is looked up through SQL Server Browser (UDP 1434 on `Host`). An explicit `Port` takes precedence over the instance name. Versions up to v2.2.5 always put a port (1433 by default) into the connection string, which made the driver ignore `Instance` and connect to the default instance; after an upgrade such a configuration connects to the named instance and does not find the entries stored on the default one. A named instance that itself listens on 1433 was reached that way before; it now depends on SQL Server Browser too, so where UDP 1434 is closed set `Port: 1433`, or `New` panics.

### Using an Existing MSSQL Connection
If your application already holds a `*sql.DB`, you can build the storage on it instead of opening a second pool. The remaining config options (table name, GC interval, reset) still apply.

The handle stays yours to close: `Close` on a storage built this way stops the garbage collector but leaves the pool open, so the rest of your application keeps working. The storage itself is closed: any operation on it afterwards returns `ErrClosed`.

```go
import (
	"database/sql"

	"github.com/gofiber/storage/mssql/v2"
	_ "github.com/microsoft/go-mssqldb"
)

func main() {
	db, err := sql.Open("sqlserver", "sqlserver://user:password@localhost:1433?database=fiber")
	if err != nil {
		panic(err)
	}
	defer db.Close()

	store := mssql.NewFromConnection(db, mssql.Config{
		Table: "fiber_storage",
	})
	defer store.Close()
}
```

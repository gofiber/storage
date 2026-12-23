---
id: mysql
title: MySQL
---

![Release](https://img.shields.io/github/v/tag/gofiber/storage?filter=mysql*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://img.shields.io/github/actions/workflow/status/gofiber/storage/test-mysql.yml?label=Tests)

A MySQL storage driver using `database/sql` and [go-sql-driver/mysql](https://github.com/go-sql-driver/mysql).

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

**Note:** Keys are compared byte for byte, so letter case, accents and trailing spaces are significant. A key may be up to 256 bytes long; `Set` returns an error for a longer one.

**Note:** A storage that creates its own pool opens at most 100 connections to the server and reuses each for up to three minutes; a call that finds all of them busy waits for one, or for its context to end. For other limits, pass your own `*sql.DB` through `Config.Db` or `NewFromConnection`.

**Migration:** Earlier versions created the key column as a case-insensitive `VARCHAR(64)` and no index on the expiration column, so every garbage collection scanned and locked the whole table. `New` upgrades such a table with `ALTER TABLE <table> MODIFY k VARBINARY(256) NOT NULL DEFAULT ''` and `CREATE INDEX e ON <table> (e)`, which keeps the stored entries. The `ALTER` needs the `ALTER` privilege and rebuilds the table while blocking writes to it; while it waits for open transactions on the table, reads and writes queue behind it, so it gives up after 5 seconds (`lock_wait_timeout`). If it fails, `New` panics. If the index cannot be created, `New` only prints a warning. On a large table, run both statements yourself before upgrading. A binary key column narrower than 256 bytes is widened the same way. A text key column widened by hand to more than 256 bytes is not converted and `New` panics: delete the longer keys and run the `ALTER` yourself.

### Installation
MySQL is tested on the 2 last [Go versions](https://golang.org/dl/) with support for modules. So make sure to initialize one first if you didn't do that yet:
```bash
go mod init github.com/<user>/<repo>
```
And then install the mysql implementation:
```bash
go get github.com/gofiber/storage/mysql/v2
```

### Examples
Import the storage package.
```go
import "github.com/gofiber/storage/mysql/v2"
```

You can use the following possibilities to create a storage:
```go
// Initialize default config
store := mysql.New()

// Initialize custom config
store := mysql.New(mysql.Config{
	Host:            "127.0.0.1",
	Port:            3306,
	Database:        "fiber",
	Table:           "fiber_storage",
	Reset:           false,
	GCInterval:      10 * time.Second,
})

// Initialize custom config using connection string
store := mysql.New(mysql.Config{
	ConnectionURI:   "<username>:<pw>@tcp(<HOST>:<port>)/<dbname>"
	Reset:           false,
	GCInterval:      10 * time.Second,
})

// Initialize custom config using sql db connection
db, _ := sql.Open("mysql", "<username>:<pw>@tcp(<HOST>:<port>)/<dbname>")
store := mysql.New(mysql.Config{
	Db:              db,
	Reset:           false,
	GCInterval:      10 * time.Second,
})
```

### Config
```go
type Config struct {
	// DB Will override ConnectionURI and all other authentication values if used
	//
	// Optional. Default is nil
	Db *sql.DB
	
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
	// Optional. Default is 3306
	Port int

	// Server username
	//
	// Optional. Default is ""
	Username string

	// Server password
	//
	// Optional. Default is ""
	Password string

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
}
```

### Default Config
```go
var ConfigDefault = Config{
	ConnectionURI:   "",
	Host:            "127.0.0.1",
	Port:            3306,
	Database:        "fiber",
	Table:           "fiber_storage",
	Reset:           false,
	GCInterval:      10 * time.Second,
}
```

### Prepared Statements
`Get`, `Set` and `Delete` run statements prepared once per connection, so each call is a single round trip. A connection holds three of them, which count towards the server's `max_prepared_stmt_count`. A `Set` of a value over 65,535 bytes, more than the `BLOB` column holds, prepares a statement of its own.

With `interpolateParams=true` in the DSN nothing is prepared: the parameters go into the query text, which is a single round trip too. Use it when a proxy between the application and the server does not support prepared statements.

### Using an Existing MySQL Connection
If your application already holds a `*sql.DB`, you can build the storage on it instead of opening a second pool. This is the same as setting `Config.Db`.

The handle stays yours to close: `Close` on a storage built this way stops the garbage collector but leaves the pool open, so the rest of your application keeps working. The storage itself is closed: any operation on it afterwards returns `ErrClosed`.

```go
import (
    "database/sql"

    _ "github.com/go-sql-driver/mysql"
    "github.com/gofiber/storage/mysql/v2"
)

func main() {
    db, err := sql.Open("mysql", "user:password@tcp(localhost:3306)/fiber")
    if err != nil {
        panic(err)
    }
    defer db.Close()

    store := mysql.NewFromConnection(db, mysql.Config{
        Table: "fiber_storage",
    })
    defer store.Close()
}
```

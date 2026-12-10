---
id: postgres
title: Postgres
---

![Release](https://img.shields.io/github/v/tag/gofiber/storage?filter=postgres*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://img.shields.io/github/actions/workflow/status/gofiber/storage/test-postgres.yml?label=Tests)

A Postgres storage driver using [jackc/pgx](https://github.com/jackc/pgx).

> **CockroachDB** is also supported. Since CockroachDB is wire-compatible with PostgreSQL, this driver works with CockroachDB without any changes. Simply point the connection string to your CockroachDB instance.

### Table of Contents

- [Signatures](#signatures)
- [Installation](#installation)
- [Examples](#examples)
- [Config](#config)
- [Default Config](#default-config)

### Signatures

```go
func New(config ...Config) Storage
func NewWithContext(ctx context.Context, config ...Config) *Storage
func NewFromConnection(db *pgxpool.Pool, config ...Config) *Storage
func NewFromConnectionWithContext(ctx context.Context, db *pgxpool.Pool, config ...Config) *Storage
func (s *Storage) Get(key string) ([]byte, error)
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error)
func (s *Storage) Set(key string, val []byte, exp time.Duration) error
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error
func (s *Storage) Delete(key string) error
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error
func (s *Storage) Reset() error
func (s *Storage) ResetWithContext(ctx context.Context) error
func (s *Storage) Close() error
func (s *Storage) Conn() *pgxpool.Pool
```

**Note:** Expirations are stored with a one-second granularity and rounded up, so an entry is never dropped before its expiration but may outlive it by up to a second.

**Note:** A `Table` without a schema is created and used in the current schema of the connection, the first existing schema of its `search_path` (`public` in a default installation), resolved once when the storage is created. Releases v3.4.0 to v3.7.5 always used `public`: if your connection's current schema differs, set `Table: "public.fiber_storage"` to keep using that table, or move it with `ALTER TABLE public.fiber_storage SET SCHEMA <schema>`. A role that may not create tables in its current schema now fails at start-up (SQLSTATE 42501) where it used the table in `public`; set `Table: "public.fiber_storage"` for it.

**Note:** Keys are stored in a `text` column, which holds no NUL byte and, in a database whose encoding is `UTF8`, only valid UTF-8. `Get` and `Delete` treat a key the database refuses as text as missing, and `Set` returns `ErrInvalidKey` for it. Hash keys that may carry arbitrary bytes, such as ones built from untrusted input, before passing them in.

### Installation
Postgres is tested on the 2 last [Go versions](https://golang.org/dl/) with support for modules. So make sure to initialize one first if you didn't do that yet:
```bash
go mod init github.com/<user>/<repo>
```
And then install the postgres implementation:
```bash
go get github.com/gofiber/storage/postgres/v3
```

### Examples
Import the storage package.
```go
import "github.com/gofiber/storage/postgres/v3"
```

You can use the following possibilities to create a storage:
```go
// Initialize default config
store := postgres.New()

// Initialize custom config
store := postgres.New(postgres.Config{
	DB:              dbPool,
	Table:           "fiber_storage",
	Reset:           false,
	Unlogged:        false,
	GCInterval:      10 * time.Second,
})
```

### Config
```go
// Config defines the config for storage.
type Config struct {
	// DB pgxpool.Pool object will override connection uri and other connection fields
	//
	// Optional. Default is nil
	DB *pgxpool.Pool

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
	// Optional. Default is 5432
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

	// Table name, optionally qualified as schema.table; a name with more dots is
	// refused. Without a schema the table lives in the current schema of the
	// connection (the first existing schema of its search_path), not necessarily
	// in public.
	//
	// Optional. Default is "fiber_storage"
	Table string

	// The SSL mode for the connection
	//
	// Optional. Default is "disable"
	SSLMode string

	// Reset clears any existing keys in existing Table
	//
	// Optional. Default is false
	Reset bool

	// Unlogged creates the table as UNLOGGED.
	// Applies only when the table is created.
	//
	// Optional. Default is false
	// Warning: UNLOGGED tables are not crash-safe and are not replicated.
	Unlogged bool

	// Time before deleting expired keys
	//
	// Optional. Default is 10 * time.Second
	GCInterval time.Duration
}
```

### Default Config
```go
// ConfigDefault is the default config
var ConfigDefault = Config{
	ConnectionURI: "",
	Host:          "127.0.0.1",
	Port:          5432,
	Database:      "fiber",
	Table:         "fiber_storage",
	SSLMode:       "disable",
	Reset:         false,
	Unlogged:      false,
	GCInterval:    10 * time.Second,
}
```

### Using an Existing Postgres Connection
If your application already holds a `*pgxpool.Pool`, you can build the storage on it instead of opening a second pool. This is the same as setting `Config.DB`.

The pool stays yours to close: `Close` on a storage built this way stops the garbage collector but leaves the pool open, so the rest of your application keeps working. The storage itself is closed: any operation on it afterwards returns `ErrClosed`.

```go
import (
    "context"

    "github.com/gofiber/storage/postgres/v3"
    "github.com/jackc/pgx/v5/pgxpool"
)

func main() {
    pool, err := pgxpool.New(context.Background(), "postgres://user:password@localhost:5432/fiber")
    if err != nil {
        panic(err)
    }
    defer pool.Close()

    store := postgres.NewFromConnection(pool, postgres.Config{
        Table: "fiber_storage",
    })
    defer store.Close()
}
```

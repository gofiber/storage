---
id: surrealdb
title: SurrealDB
---

![Release](https://img.shields.io/github/v/tag/gofiber/storage?filter=surrealdb*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://img.shields.io/github/actions/workflow/status/gofiber/storage/test-surrealdb.yml?label=Tests)

### Table of Contents

- [Signatures](#signatures)
- [Installation](#installation)
- [Examples](#examples)
- [Config](#config)
- [Default Config](#default-config)

### Signatures

```go
func New(config ...Config) *Storage
func NewWithContext(ctx context.Context, config ...Config) *Storage
func NewFromConnection(db *surrealdb.DB, config ...Config) *Storage
func (s *Storage) Get(key string) ([]byte, error)
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error)
func (s *Storage) Set(key string, val []byte, exp time.Duration) error
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error
func (s *Storage) Delete(key string) error
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error
func (s *Storage) Reset() error
func (s *Storage) ResetWithContext(ctx context.Context) error
func (s *Storage) Close() error
func (s *Storage) Conn() *surrealdb.DB
func (s *Storage) List() ([]byte, error) {
```

**Note:** The context methods pass the context through to the SurrealDB client, so a cancelled context or an expired deadline aborts the query.

**Note:** A storage created with `New` or `NewWithContext` over `ws://` or `wss://` reconnects when the connection is lost. It keeps trying for as long as SurrealDB is unreachable, waiting at most 10 seconds between attempts, and signs in again when the client cannot restore the session on the new connection, as once the token of its first sign-in has expired, trying again with waits of up to 10 seconds while that fails; calls made before a sign-in succeeds are refused. An operation made while the connection is down waits for it until its context ends, and a context without a deadline, which is what `Get`, `Set`, `Delete`, `Reset` and `List` use, is given one of 30 seconds, the client's own limit for an answer (in `Reset`, for the whole reset, so writes that keep refilling the table cannot keep it going), so the operation fails instead of waiting out the outage. A table too large to clear in 30 seconds needs `ResetWithContext` with a deadline of your own. The same 30 seconds bound the initialization in `New`, and in `NewWithContext` when its context has no deadline.

**Note:** Keys are stored as record IDs, which hold valid UTF-8 only. SurrealDB cannot store any other key, so `Get` and `Delete` treat such a key as missing and `Set` with a value returns `ErrInvalidKey`, without a query (with an empty value, `Set` ignores any key, as it always has); the client would send it as is and wait for an answer the server never matches to the request. Hash keys that may carry arbitrary bytes, such as ones built from untrusted input, before passing them in.

**Note:** SurrealDB refuses a write whose transaction lost to a concurrent one on the same record, with an error that asks for a retry. `Set` and `Delete` try such a write up to 10 times in all, with a short random wait between attempts (under two seconds in total), and return the error only if it is still refused, the context ends or the storage is closed meanwhile. `Reset` deletes the table a page of up to 1000 entries at a time instead, each page in a statement of its own, and splits a refused page in half until only the entries being written are left: those may stay, and a reader can see the table part way through the reset. A full page of which every entry is being written ends the reset with an error, as the pages after it would stay.

**Note:** Every `GCInterval` the storage deletes the entries that have expired, a page of up to 1000 in one statement, each checked for expiry again so that one refreshed meanwhile stays. SurrealDB refuses a statement as a whole when an entry it deletes is written meanwhile, so such a page is split in half and each half sent again, down to the entry being written. A sweep deletes at most 100,000 entries; the rest wait for the next one.

**Note:** Expirations are stored with a one-second granularity and rounded up, so an entry is never dropped before its expiration but may outlive it by up to a second.

**Note:** `New` and `NewWithContext` sign in before they select the namespace and database. On SurrealDB v3, selecting them creates them only for a user who may define them; a user with the `VIEWER` role needs them to exist already.

### Installation

SurrealDB is tested on latest two version of Golang, against SurrealDB v2 and v3.
Make sure to initialize a Go module first if you haven’t already:

```bash
go get github.com/gofiber/storage/surrealdb
```

### Examples

Import the storage package.

```go
import "github.com/gofiber/storage/surrealdb"
```

You can use the following possibilities to create a storage:

```go
// Initialize default config
store := surrealdb.New()

// Initialize SurrealDB storage with custom config
store := surrealdb.New(Config{
ConnectionString: "ws://localhost:8000",
Namespace:        "fiber_storage",
Database:         "fiber_storage",
Username:         "root",
Password:         "root",
Access:           "full",
Scope:            "all",
DefaultTable:     "fiber_storage",
GCInterval:       time.Second * 10,
})
```

### Config

```go
type Config struct {
// The connection URL to connect to SurrealDB
ConnectionString string

// The namespace to be used in SurrealDB
Namespace string

// The database to be used within the specified namespace
Database string

// The application username to connect to SurrealDB
Username string

// The application password to connect to SurrealDB
Password string

// Optional access token or access type
Access string

// Optional scope for scoped logins (e.g., user-defined scopes)
Scope string

// The default table used to store key-value records
DefaultTable string

// Optional. Default is 10 * time.Second
GCInterval time.Duration
}
```

### Default Config

```go
// ConfigDefault is the default config
var ConfigDefault = Config{
ConnectionString: "ws://localhost:8000",
Namespace:        "fiber_storage",
Database:         "fiber_storage",
Username:         "root",
Password:         "root",
Access:           "full",
Scope:            "all",
DefaultTable:     "fiber_storage",
GCInterval:       time.Second * 10,
}
```

### Using an Existing SurrealDB Connection
If your application already holds a `*surrealdb.DB`, you can build the storage on it instead of connecting a second time. Selecting the namespace and database and signing in stay yours to do; only the `DefaultTable` and `GCInterval` options are read. On SurrealDB v3, sign in before you select the namespace and database, or make sure they exist.

The connection stays yours to close: `Close` on a storage built this way stops the garbage collector but leaves the connection open, so the rest of your application keeps working. The storage itself is closed: any operation on it afterwards returns `ErrClosed`.

Reconnecting stays yours to configure as well. By default the client closes itself after five failed attempts to reconnect, about a minute, and every operation on the storage then fails until the application builds a new client and storage; pass `surrealdb.WithReconnectAttempts(0)` to `surrealdb.FromEndpointURLStringWithOptions` to have it keep trying, as `New` does. The client restores the session on a new connection with the token it was given, so once that token may have expired, sign in again from a listener registered with `OnStatus`, as `New` does.

```go
import (
    "context"

    storage "github.com/gofiber/storage/surrealdb"
    "github.com/surrealdb/surrealdb.go"
)

func main() {
    ctx := context.Background()

    db, err := surrealdb.FromEndpointURLString(ctx, "ws://localhost:8000")
    if err != nil {
        panic(err)
    }
    defer db.Close(ctx)

    token, err := db.SignIn(ctx, &surrealdb.Auth{Username: "root", Password: "root"})
    if err != nil {
        panic(err)
    }
    if err := db.Authenticate(ctx, token); err != nil {
        panic(err)
    }

    if err := db.Use(ctx, "fiber", "fiber"); err != nil {
        panic(err)
    }

    store := storage.NewFromConnection(db, storage.Config{
        DefaultTable: "fiber_storage",
    })
    defer store.Close()
}
```

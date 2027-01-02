---
id: arangodb
title: ArangoDB
---

![Release](https://img.shields.io/github/v/tag/gofiber/storage?filter=arangodb*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://img.shields.io/github/actions/workflow/status/gofiber/storage/test-arangodb.yml?label=Tests)

A ArangoDB storage driver using `arangodb/go-driver` and [arangodb/go-driver](https://github.com/arangodb/go-driver).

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
func NewFromConnection(client driver.Client, config ...Config) *Storage
func NewFromConnectionWithContext(ctx context.Context, client driver.Client, config ...Config) *Storage
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error)
func (s *Storage) Get(key string) ([]byte, error)
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error
func (s *Storage) Set(key string, val []byte, exp time.Duration) error
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error
func (s *Storage) Delete(key string) error
func (s *Storage) ResetWithContext(ctx context.Context) error
func (s *Storage) Reset() error
func (s *Storage) Close() error
func (s *Storage) Conn() driver.Client
```
**Note:** Expirations are stored with a one-second granularity and rounded up, so an entry is never dropped before its expiration but may outlive it by up to a second.

**Note:** The keys `.` and `..` cannot be addressed through the driver's document API, so `Get` and `Delete` treat them as missing and `Set` returns `ErrInvalidKey`. An entry stored under one of them by an earlier version is removed only by its expiration or by `Reset`.

**Note:** `Set` replaces the whole document, so attributes that something else added to it are lost.

**Note:** If another transaction holds the key, `Set` waits for the lock. If it doesn't get the lock, it returns ArangoDB's conflict error (HTTP 409, error 1200). On a single ArangoDB 3.12.15 server, that took 1.00 to 1.21 seconds with up to 8 calls waiting. With more calls it takes longer: up to 2.6 seconds with 128 callers writing entries that the expiry sweep was removing. That is not an upper limit.

**Note:** Each `Set` or `Delete` that waits for a lock occupies one of the server's threads. If many calls wait for a key that stays locked, writes to other keys stall as well. In a test on the same server, a transaction held one key for 2 seconds. With 16 callers setting that key, writes to other keys almost stopped until it was released. With 256 callers, they almost stopped for the whole 7-second test, and the transaction took 14 seconds to commit. 256 callers of `Delete` had the same effect.

**Note:** If the context ends while `Set` waits for a locked key, `Set` returns an error, but the server keeps waiting and still applies the write if it gets the lock. With a short deadline and many writers on one key, most of the calls that fail this way are still written.

### Installation
ArangoDB is tested on the 2 last (1.14/1.15) [Go versions](https://golang.org/dl/) with support for modules. So make sure to initialize one first if you didn't do that yet:
```bash
go mod init github.com/<user>/<repo>
```
And then install the arangodb implementation:
```bash
go get github.com/gofiber/storage/arangodb/v2
```

### Examples
Import the storage package.
```go
import "github.com/gofiber/storage/arangodb/v2"
```

You can use the following possibilities to create a storage:
```go
// Initialize default config
store := arangodb.New()

// Initialize custom config
store := arangodb.New(arangodb.Config{
	Host:       "http://127.0.0.1",
	Port:       8529,
	Database:   "fiber",
	Collection: "fiber_storage",
	Reset:      false,
	GCInterval: 10 * time.Second,
})
```

### Config
```go
type Config struct {
	// Host name where the DB is hosted
	//
	// Optional. Default is "http://127.0.0.1"
	Host string

	// Port where the DB is listening on
	//
	// Optional. Default is 8529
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

	// Collection name
	//
	// Optional. Default is "fiber_storage"
	Collection string

	// Reset clears any existing keys in existing collection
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
Used only for optional fields
```go
var ConfigDefault = Config{
	Host:       "http://127.0.0.1",
	Port:       8529,
	Database:   "fiber",
	Collection: "fiber_storage",
	Reset:      false,
	GCInterval: 10 * time.Second,
}
```

### Using an Existing ArangoDB Connection
If your application already holds a `driver.Client`, you can build the storage on it instead of creating a second one. Only the `Database`, `Collection`, `Reset` and `GCInterval` options are read; the endpoint and credentials come from the client, and connection fields left over in the config (`Host`, `Port`, `Username`, `Password`) are ignored.

`Close` on a storage built this way stops the garbage collector; ArangoDB's driver has no connection to close, so the client keeps working.

```go
import (
    "github.com/arangodb/go-driver"
    "github.com/arangodb/go-driver/http"
    "github.com/gofiber/storage/arangodb/v2"
)

func main() {
    conn, err := http.NewConnection(http.ConnectionConfig{
        Endpoints: []string{"http://127.0.0.1:8529"},
    })
    if err != nil {
        panic(err)
    }

    client, err := driver.NewClient(driver.ClientConfig{
        Connection:     conn,
        Authentication: driver.BasicAuthentication("root", "password"),
    })
    if err != nil {
        panic(err)
    }

    store := arangodb.NewFromConnection(client, arangodb.Config{
        Database:   "fiber",
        Collection: "fiber_storage",
    })
    defer store.Close()
}
```

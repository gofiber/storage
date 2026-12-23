---
id: bbolt
title: Bbolt
---

![Release](https://img.shields.io/github/v/tag/gofiber/storage?filter=bbolt*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://img.shields.io/github/actions/workflow/status/gofiber/storage/test-bbolt.yml?label=Tests)

A Bbolt storage driver using [etcd-io/bbolt](https://github.com/etcd-io/bbolt). Bolt is a pure Go key/value store inspired by [Howard Chu's](https://twitter.com/hyc_symas) [LMDB project](https://www.symas.com/symas-embedded-database-lmdb). The goal of the project is to provide a simple, fast, and reliable database for projects that don't require a full database server such as Postgres or MySQL.

### Table of Contents
- [Signatures](#signatures)
- [Installation](#installation)
- [Examples](#examples)
- [Config](#config)
- [Default Config](#default-config)

### Signatures
```go
func New(config ...Config) Storage
func NewFromConnection(conn *bbolt.DB, config ...Config) *Storage
func (s *Storage) Get(key string) ([]byte, error)
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error)
func (s *Storage) Set(key string, val []byte, exp time.Duration) error
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error
func (s *Storage) Delete(key string) error
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error
func (s *Storage) Reset() error
func (s *Storage) ResetWithContext(ctx context.Context) error
func (s *Storage) Close() error
func (s *Storage) Conn() *bbolt.DB
```

**Note:** With `ReadOnly` set, `Set`, `Delete` and `Reset` return `ErrReadOnly`, which callers can match with `errors.Is`.

**Note:** `ReadOnly` opens the database without creating the bucket, so the bucket must already exist; `New` panics if it does not. `Reset` writes, so combining it with `ReadOnly` is rejected rather than silently ignored.

**Note:** If the configured bucket is dropped outside this driver, every method returns `ErrBucketNotFound`, which callers can match with `errors.Is`.

**Note:** Bbolt has no notion of key expiration, so the storage keeps it with the entry: an expired entry is reported as a miss at once, and deleted in the background every `GCInterval`. A sweep reads the whole bucket in short transactions, so raise `GCInterval` for buckets with millions of entries. A read-only storage reports expired entries as missing too, but deletes none.

**Note:** Versions up to v2.2.10 ignored the `exp` argument of `Set` and stored the bare value. Those entries are still read, and **never expire**: if the bucket holds sessions, tokens or other short-lived entries, clear it once when upgrading, with `Reset: true` or a call to `Reset`. Entries written by this version start with 12 bytes that hold a marker (`\x00FS\x01`) and the expiration, which code that reads them through `Conn()` has to skip. Earlier versions return these bytes as part of the value, so clear the bucket before a downgrade as well.

**Note:** `New` opens the database with bbolt's `NoFreelistSync` option and the hashmap free list, so that the cost of a write does not grow with the space deleted entries left behind in the file. bbolt rebuilds the free list by scanning the file when `New` opens it for writing, which takes longer the more entries it holds, and scans it again under the write lock whenever a commit fails (a full disk, for instance). No migration is needed: a file written by an earlier version opens as it is, and a file written by this one opens with bbolt's default options too.

**Note:** Bbolt has no native context support, so the context methods run the operation to completion. They do honour a context that is already cancelled or past its deadline, returning the context error without touching the storage.

### Installation
Bbolt is tested on the 2 last [Go versions](https://golang.org/dl/) with support for modules. So make sure to initialize one first if you didn't do that yet:
```bash
go mod init github.com/<user>/<repo>
```
And then install the s3 implementation:
```bash
go get github.com/gofiber/storage/bbolt/v2
```

### Examples
Import the storage package.
```go
import "github.com/gofiber/storage/bbolt/v2"
```

You can use the following possibilities to create a storage:
```go
// Initialize default config
store := bbolt.New()

// Initialize custom config
store := bbolt.New(bbolt.Config{
	Database: "my_database.db",
	Bucket:   "my-bucket",
	Reset:    false,
})
```

### Config
```go
// Config defines the config for storage.
type Config struct {
	// Database path
	//
	// Optional. Default is "fiber.db"
	Database string

	// Bbolt bucket name
	//
	// Optional. Default is "fiber_storage"
	Bucket string

	// Timeout is the amount of time to wait to obtain a file lock.
	// Only available on Darwin and Linux.
	//
	// Optional. Default is 60 * time.Second.
	Timeout time.Duration

	// Open database in read-only mode.
	//
	// Optional. Default is false
	ReadOnly bool

	// Reset clears any existing keys in existing Bucket
	//
	// Optional. Default is false
	Reset bool

	// GCInterval is how often expired entries are deleted in the background.
	//
	// Optional. Default is 10 * time.Second
	GCInterval time.Duration
}
```

### Default Config
```go
// ConfigDefault is the default config
var ConfigDefault = Config{
	Database:   "fiber.db",
	Bucket:     "fiber_storage",
	Timeout:    60 * time.Second,
	ReadOnly:   false,
	Reset:      false,
	GCInterval: 10 * time.Second,
}
```

### Using an Existing Bbolt Database
bbolt takes an exclusive lock on its file, so an application that already keeps a `*bbolt.DB` open cannot have the storage open the same file again. Pass the open database instead. Only the `Bucket`, `Reset`, `ReadOnly` and `GCInterval` options are read: a database opened with `bbolt.Options{ReadOnly: true}` makes the storage read-only on its own, so it needs no extra config, and setting `ReadOnly` yourself makes the storage read-only over a writable handle too.

Open the database with `NoFreelistSync: true` and `FreelistType: bbolt.FreelistMapType`, as `New` does. With the default `bbolt.Options` every `Set` and `Delete` writes the list of all free pages to the file, and that list grows by 8 bytes for each page deleted entries leave behind: 2 MB per write once 1 GB of entries has been deleted.

The database stays yours to close, after the storage: `Close` on a storage built this way stops the background deletion and leaves the database open, so the rest of your application keeps working. The storage itself is closed: any operation on it afterwards returns `ErrClosed`.

Do not call the storage, `Close` included, inside a transaction of your own, and keep read transactions short. The background deletion waits for an open write transaction, and for open read transactions when the file has to grow. A call made inside one can then block forever.

```go
import (
    bboltstorage "github.com/gofiber/storage/bbolt/v2"
    "go.etcd.io/bbolt"
)

func main() {
    conn, err := bbolt.Open("fiber.db", 0o666, &bbolt.Options{
        NoFreelistSync: true,
        FreelistType:   bbolt.FreelistMapType,
    })
    if err != nil {
        panic(err)
    }
    defer conn.Close()

    store := bboltstorage.NewFromConnection(conn, bboltstorage.Config{
        Bucket: "fiber_storage",
    })
    defer store.Close()
}
```

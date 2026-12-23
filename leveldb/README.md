---
id: leveldb
title: LevelDB
---

![Release](https://img.shields.io/github/v/tag/gofiber/storage?filter=leveldb*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://img.shields.io/github/actions/workflow/status/gofiber/storage/test-leveldb.yml?label=Tests)

A fast key-value DB using [syndtr/goleveldb](https://github.com/syndtr/goleveldb)

### Table of Contents

- [Signatures](#signatures)
- [Installation](#installation)
- [Examples](#examples)
- [Config](#config)
- [Default Config](#default-config)

### Signatures

```go
func New(config ...Config) Storage
func NewFromConnection(db *leveldb.DB, config ...Config) *Storage
func (s *Storage) Get(key string) ([]byte, error)
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error)
func (s *Storage) Set(key string, val []byte, exp time.Duration) error
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error
func (s *Storage) Delete(key string) error
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error
func (s *Storage) Reset() error
func (s *Storage) ResetWithContext(ctx context.Context) error
func (s *Storage) Close() error
func (s *Storage) Conn() *leveldb.DB
```

**Note:** Every `GCInterval` the collector reads the whole keyspace to find expired entries, in short passes that hold the storage's lock only while deleting, so on stores with millions of keys raise `GCInterval` to keep it from running all the time.

**Note:** The tuning fields of `Config` are applied when the database is opened. They used to be ignored: only `Path` and `GCInterval` had any effect.

**Note:** With `ReadOnly` set, `Set`, `Delete` and `Reset` return `ErrReadOnly`, which callers can match with `errors.Is`.

**Note:** Read directly through `Conn()`, an entry written by v0.2.3 or later starts with 12 bytes that hold a marker (`\x00FS`) and the expiration, followed by the value. Older entries keep their form until the key is set again: a JSON object for a key with an expiration, the bare value for a key without one. `Get` reads all of them, but v0.2.2 and earlier cannot read newer entries: they return the 12 bytes in front of the value and ignore the expiration.

**Note:** A bare value stored by v0.2.2 or earlier can be taken for an entry if it starts with that marker, or if it is a JSON object with a `_fiber_storage_v` field or with exactly the fields `value` and `expire_at`. `Get` then decodes it or returns an error. Values stored by v0.2.3 or later always come back unchanged.

**Note:** A key longer than 64 bytes is stored under a marker (`\x00FS-sha256:`) followed by its SHA-256 digest, because LevelDB copies whole keys into its table indexes and long keys slow every lookup near them. A key that starts with the marker is stored that way too, whatever its length, so that no key can name the entry of another. `Get`, `Set` and `Delete` take the key as before; only a direct read through `Conn()` sees the digest. Entries that earlier versions stored under such keys are no longer found: those with an expiration are still reclaimed by the collector once it passes, the others stay until `Reset` or until they are deleted through `Conn()`. An entry that an earlier version stored under a key starting with the marker can sit where the digest of another key now points, and is then read, overwritten and deleted through that key. Where clients can choose keys, delete the entries whose keys start with `\x00FS-sha256:` through `Conn()`, or call `Reset`, before the first `New` of this version.

**Note:** An entry this driver cannot read is reported rather than silently dropped: `ErrUnknownEnvelope` for one written by a newer version of the driver, `ErrCorruptEnvelope` for one whose value is missing. Both are matchable with `errors.Is`.

**Note:** LevelDB has no native context support, so the context methods run the operation to completion. They do honour a context that is already cancelled or past its deadline, returning the context error without touching the storage.

### Installation

LevelDB is tested on the 2 last [Go versions](https://golang.org/dl/) with support for modules. So make sure to initialize one first if you didn't do that yet:

```bash
go mod init github.com/<user>/<repo>
```

And then install the leveldb implementation:

```bash
go get github.com/gofiber/storage/leveldb
```

### Examples

Import the storage package.

```go
import "github.com/gofiber/storage/leveldb"
```

You can use the following possibilities to create a storage:

```go
// Initialize default config
store := leveldb.New()

// Initialize custom config
store := leveldb.New(leveldb.Config{
	Path: "./testdb",
	GCInterval: 10 * time.Second,
})
```

### Config

```go
type Config struct {
	// Path is the filesystem path for the database
	//
	// Optional. Default is "./fiber.leveldb"
	Path string

	// CacheSize is the size of LevelDB's cache (in MB)
	//
	// Optional. Default is 8MB
	CacheSize int

	// BlockSize is the size of data blocks (in KB)
	//
	// Optional. Default is 4KB
	BlockSize int

	// WriteBuffer is the size of write buffer (in MB)
	//
	// Optional. Default is 4MB
	WriteBuffer int

	// CompactionL0Trigger is the number of level-0 tables that triggers compaction
	//
	// Optional. Default is 4
	CompactionL0Trigger int

	// WriteL0PauseTrigger is the number of level-0 tables that triggers write pause
	//
	// Optional. Default is 12
	WriteL0PauseTrigger int

	// WriteL0SlowdownTrigger is the number of level-0 tables that triggers write slowdown
	//
	// Optional. Default is 8
	WriteL0SlowdownTrigger int

	// MaxOpenFiles is the maximum number of open files that can be held
	//
	// Optional. Default is 200 on MacOS, 500 on others
	MaxOpenFiles int

	// CompactionTableSize is the size of compaction table (in MB)
	//
	// Optional. Default is 2MB
	CompactionTableSize int

	// BloomFilterBits is the number of bits used in bloom filter
	//
	// Optional. Default is 10 bits/key
	BloomFilterBits int

	// NoSync completely disables fsync
	//
	// Optional. Default is false
	NoSync bool

	// ReadOnly opens the database in read-only mode
	//
	// Optional. Default is false
	ReadOnly bool

	// ErrorIfMissing returns error if database doesn't exist
	//
	// Optional. Default is false
	ErrorIfMissing bool

	// ErrorIfExist returns error if database exists
	//
	// Optional. Default is false
	ErrorIfExist bool

	// GCInterval is the garbage collection interval
	//
	// Optional. Default is 10 minutes
	GCInterval time.Duration
}
```

### Default Config

```go
var ConfigDefault = Config{
	Path:                 "./fiber.leveldb",
	CacheSize:              8, // 8 MB
	BlockSize:              4, // 4 KB
	WriteBuffer:            4, // 4 MB
	CompactionL0Trigger:    4,
	WriteL0PauseTrigger:    12,
	WriteL0SlowdownTrigger: 8,
	MaxOpenFiles: func() int {
		if runtime.GOOS == "darwin" {
			return 200 // MacOS
		}
		return 500 // Unix/Linux
	}(),
	CompactionTableSize: 2,  // 2 MB
	BloomFilterBits:     10, // 10 bits per key
	NoSync:              false,
	ReadOnly:            false,
	ErrorIfMissing:      false,
	ErrorIfExist:        false,
	GCInterval:          10 * time.Minute,
}
```

### Using an Existing LevelDB Database
LevelDB lets a single process hold a directory, so an application that already keeps a `*leveldb.DB` open cannot have the storage open the same path again. Pass the open database instead. Only the `GCInterval` and `ReadOnly` options are read.

The database stays yours to close: `Close` on a storage built this way stops the garbage collector but leaves the database open, so the rest of your application keeps working. The storage itself is closed: any operation on it afterwards returns `ErrClosed`. `Close` returns once the calls in flight on the database have finished, so close the storage before the database, as the example below does.

Storages built on the same database share one write-order lock and one collector cursor, so each one's collector coordinates with the others' writes and a `Reset` by any of them rewinds them all. Closing the storage that opened the database closes the database itself: the others then report `ErrClosed` rather than reaching a closed handle.

> **Warning:** the storage treats the whole keyspace as its own — `Reset` deletes every key in the database, and the background collector reclaims any value that looks like an expired entry. Keep application data out of a database backing this storage.

```go
import (
    leveldbstorage "github.com/gofiber/storage/leveldb"
    "github.com/syndtr/goleveldb/leveldb"
)

func main() {
    db, err := leveldb.OpenFile("./fiber.leveldb", nil)
    if err != nil {
        panic(err)
    }
    defer db.Close()

    store := leveldbstorage.NewFromConnection(db)
    defer store.Close()
}
```

---
id: memory
title: Memory
---


![Release](https://img.shields.io/github/v/tag/gofiber/storage?filter=memory*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://img.shields.io/github/actions/workflow/status/gofiber/storage/test-memory.yml?label=Tests)

An in-memory storage driver.

### Table of Contents
- [Signatures](#signatures)
- [Installation](#installation)
- [Examples](#examples)
- [Config](#config)
- [Default Config](#default-config)


### Signatures
```go
func New(config ...Config) Storage
func (s *Storage) Get(key string) ([]byte, error)
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error)
func (s *Storage) Set(key string, val []byte, exp time.Duration) error
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error
func (s *Storage) Delete(key string) error
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error
func (s *Storage) Reset() error
func (s *Storage) ResetWithContext(ctx context.Context) error
func (s *Storage) IncrementWithContext(ctx context.Context, key string, delta int64, exp time.Duration) (int64, time.Duration, error)
func (s *Storage) Close() error
func (s *Storage) Conn() map[string]entry
func (s *Storage) Keys() ([][]byte, error)
```

**Note:** `Conn` returns a snapshot copy of the stored entries rather than the live map, so reading it cannot race the garbage collector. Writing to the returned map does not affect the storage.

**Note:** Expirations are stored with nanosecond precision, so an entry stays readable for exactly the duration given, no matter how short. Expired entries are reclaimed by a garbage collector that runs on `GCInterval`, but a `Get` never returns one that is past its expiration.

**Note:** memory storage has no native context support, so the context methods run the operation to completion. They do honour a context that is already cancelled or past its deadline, returning the context error without touching the storage.

**Note:** Without `MaxEntries` the storage has no size limit, so a client that keeps sending new keys can use up the memory. With it, a full storage deletes expired entries to make room, and otherwise `Set` and `IncrementWithContext` return `ErrFull` for a new key. Entries that have not expired are never evicted: a rate limiter keeps its counts, but new clients get an error until entries expire. The limit counts entries, not bytes.

**Note:** Do not limit a storage used by the idempotency middleware. It saves the response after the handler has run, so when a new key is refused, a retry runs the handler again.

### Installation
Memory is tested on the 2 last [Go versions](https://golang.org/dl/) with support for modules. So make sure to initialize one first if you didn't do that yet:
```bash
go mod init github.com/<user>/<repo>
```
And then install the memory implementation:
```bash
go get github.com/gofiber/storage/memory/v2
```

### Examples
Import the storage package.
```go
import "github.com/gofiber/storage/memory/v2"
```

You can use the following possibilities to create a storage:
```go
// Initialize default config
store := memory.New()

// Initialize custom config
store := memory.New(memory.Config{
	GCInterval: 10 * time.Second,
	MaxEntries: 100_000,
})
```

### Config
```go
type Config struct {
	// Time before deleting expired keys
	//
	// Default is 10 * time.Second
	GCInterval time.Duration

	// MaxEntries is the most entries the storage holds. Once it is full of entries
	// that have not expired, storing a new key returns ErrFull; the keys it holds
	// can still be read, updated and deleted.
	//
	// Optional. Default is 0, which means no limit
	MaxEntries int
}
```

### Default Config
```go
var ConfigDefault = Config{
	GCInterval: 10 * time.Second,
	MaxEntries: 0,
}
```

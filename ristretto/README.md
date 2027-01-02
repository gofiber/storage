---
id: ristretto
title: Ristretto
---

![Release](https://img.shields.io/github/v/tag/gofiber/storage?filter=ristretto*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://img.shields.io/github/actions/workflow/status/gofiber/storage/test-ristretto.yml?label=Tests)

A Memory-bound storage driver using [`dgraph-io/ristretto`](https://github.com/dgraph-io/ristretto).

### Table of Contents

- [Signatures](#signatures)
- [Installation](#installation)
- [Examples](#examples)
- [Config](#config)
- [Default Config](#default-config)


### Signatures

```go
func New(config ...Config) Storage
func NewFromConnection(cache *ristretto.Cache, config ...Config) *Storage
func (s *Storage) Get(key string) ([]byte, error)
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error)
func (s *Storage) Set(key string, val []byte, exp time.Duration) error
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error
func (s *Storage) Delete(key string) error
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error
func (s *Storage) Reset() error
func (s *Storage) ResetWithContext(ctx context.Context) error
func (s *Storage) Close() error
func (s *Storage) Conn() *ristretto.Cache
```

**Note:** `Set` calls Ristretto's `Wait` before returning, so a `Get` that follows a `Set` no longer races the cache's background writer. `Wait` drains the write buffer; it does not guarantee the entry was admitted. Ristretto is a cache with an admission policy, so an entry may be rejected on write or evicted later and a `Get` can still report a miss — read-after-write here is best-effort, not a guarantee, and this driver should not be used where a value must be readable once stored. Set `SkipWaitForWrite: true` to wait only when the key is new, which is faster on a `Set` that overwrites. A new key has to wait, because Ristretto discards a second `Set` of a key whose first one is still buffered. Since a `Set` that waits needs Ristretto's write goroutine, which is also the one that runs the cache's `OnEvict` and `OnReject` callbacks, a `Set` from one of them blocks: for a new key in either mode, and for any key without `SkipWaitForWrite`. Store such a fallback from a goroutine of your own instead.

**Note:** `MaxCost` is a byte budget: each entry costs the length of its value plus `DefaultCost` (which used to be the entry's whole cost), and Ristretto charges another 56 bytes per entry, so a new entry close to or larger than `MaxCost` is never stored, and `Set` returns nil as for any dropped write. Ristretto's own bookkeeping takes roughly 150 more bytes per entry that are not charged, so a cache of very small values can use a few times `MaxCost`.

**Note:** Overwriting an existing key stores the new value at any size, even one larger than `MaxCost`, without evicting anything. While the cache is over `MaxCost`, each new key makes Ristretto evict some rarely read entries, and it drops the new key without an error once it samples entries read more often. This lasts until the grown entries expire or are deleted, so bound the size of values you overwrite, or keep growing values out of this storage.

**Note:** Ristretto has no native context support, so the context methods run the operation to completion. They do honour a context that is already cancelled or past its deadline, returning the context error without touching the storage.

### Installation
Ristretto is tested on the 2 last [Go versions](https://golang.org/dl/) with support for modules. So make sure to initialize one first if you didn't do that yet:
```bash
go mod init github.com/<user>/<repo>
```
And then install the ristretto implementation:
```bash
go get github.com/gofiber/storage/ristretto/v2
```

### Examples
Import the storage package.
```go
import "github.com/gofiber/storage/ristretto/v2"
```

You can use the following possibilities to create a storage:
```go
// Initialize default config
store := ristretto.New()

// Initialize custom config
store := ristretto.New(ristretto.Config{
  NumCounters: 1e7, // number of keys to track frequency of (10M).
  MaxCost:     1 << 30, // maximum cost of cache (1GB).
  BufferItems: 64, // number of keys per Get buffer.
})
```

### Config
```go
type Config struct {
	// NumCounters number of keys to track frequency of (10M).
	NumCounters int64

	// MaxCost maximum cost of cache (1GB). An entry costs the length of its value plus DefaultCost.
	MaxCost int64

	// BufferItems number of keys per Get buffer.
	BufferItems int64

	// DefaultCost is charged per entry on top of the length of its value.
	DefaultCost int64

	// SkipWaitForWrite makes Set of a key the cache already holds return without
	// waiting for the write buffer, which is faster. Set of a new key still waits:
	// Ristretto discards a second Set of a key whose first one is still buffered.
	//
	// Optional. Default is false
	SkipWaitForWrite bool
}
```

### Default Config
```go
var ConfigDefault = Config{
  NumCounters: 1e7,
  MaxCost:     1 << 30,
  BufferItems: 64,
  DefaultCost: 1,
}
```

### Using an Existing Ristretto Cache
If your application already holds a `*ristretto.Cache`, you can build the storage on it instead of creating a second one. Only `DefaultCost` and `SkipWaitForWrite` are read; the sizing options come from the cache. The storage charges each entry the length of its value plus `DefaultCost`, so size the cache's `MaxCost` in bytes.

The cache stays yours to close: `Close` on a storage built this way leaves it open, so the rest of your application keeps working.

Storages built on the same cache share one operation lock, so each one's `Reset` excludes the others' operations the same way it excludes its own. Closing the storage that created the cache closes the cache itself: the others then report `ErrClosed`, since a closed Ristretto cache drops operations in silence rather than reporting them.

> **Warning:** `Reset` clears the entire shared cache, not just this storage's entries.

> **Note:** A cache that `New` creates hashes `string` and `[]byte` keys with a random secret of its own, so two such keys cannot be chosen to share an entry. Keys of other types, which only `Conn()` takes, get Ristretto's default hashes. Those, which a cache passed to `NewFromConnection` uses unless it sets `KeyToHash`, have no such secret.

> **Warning:** Ristretto keeps two hashes of a key instead of the key, and reads a second (conflict) hash of zero as "matches whatever entry is in the slot". The storage renames the keys that Ristretto's default `KeyToHash` gives a conflict hash of zero; a cache configured with its own `KeyToHash` must never return a conflict hash of zero for a string key.

```go
import (
    "github.com/dgraph-io/ristretto"
    ristrettostorage "github.com/gofiber/storage/ristretto/v2"
)

func main() {
    cache, err := ristretto.NewCache(&ristretto.Config{
        NumCounters: 1e7,
        MaxCost:     1 << 30,
        BufferItems: 64,
    })
    if err != nil {
        panic(err)
    }
    defer cache.Close()

    store := ristrettostorage.NewFromConnection(cache)
    defer store.Close()
}
```

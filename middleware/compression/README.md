---
id: compression
title: Compression
---


![Release](https://img.shields.io/github/v/tag/gofiber/storage?filter=middleware/compression*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://img.shields.io/github/actions/workflow/status/gofiber/storage/test-middleware-compression.yml?label=Tests)

A wrapper that compresses the values of any storage in this repository with zstd, zlib, lz4 or snappy, and decompresses
them when they are read. Large values such as the response bodies of the cache middleware take less memory in Redis,
less network between the app and the store, and less heap in the Memory storage.

### Table of Contents
- [Signatures](#signatures)
- [Installation](#installation)
- [Examples](#examples)
- [Choosing an Algorithm](#choosing-an-algorithm)
- [Config](#config)
- [Default Config](#default-config)


### Signatures
```go
func New(store Storage, config ...Config) Storage

// Storage, which New takes and returns, has the methods of fiber.Storage:
type Storage interface {
	GetWithContext(ctx context.Context, key string) ([]byte, error)
	Get(key string) ([]byte, error)
	SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error
	Set(key string, val []byte, exp time.Duration) error
	DeleteWithContext(ctx context.Context, key string) error
	Delete(key string) error
	ResetWithContext(ctx context.Context) error
	Reset() error
	Close() error
}

// What New returns also has this method when the wrapped store has it, as Redis and Memory do:
IncrementWithContext(ctx context.Context, key string, delta int64, exp time.Duration) (int64, time.Duration, error)
```

**Note:** Only a value of `MinSize` to `MaxSize` bytes that compression makes smaller is compressed. Every other value,
such as a small session, a counter or a body that is already gzip-compressed, is stored exactly as it is. So values
written before the wrapper was added stay readable.

**Note:** Compressed values are binary, so the wrapped storage must keep values byte for byte. The ArangoDB storage
does not: it passes values to the database as JSON strings, which replace bytes that are not valid UTF-8, so a
compressed value would come back altered, with no error. Don't use the wrapper with the ArangoDB storage.

**Note:** The ClickHouse storage already compresses its values: its table stores them with `CODEC(ZSTD(1))`. Wrapping it
still shrinks what goes over the network, but saves little storage, and each value is compressed twice.

**Note:** Each compressed value records its algorithm, so you can change `Algorithm` or `Level` at any time: a value is
always read with the algorithm that wrote it. `LevelDisabled` stores new values uncompressed and still reads compressed
ones.

**Note:** On a store that several instances of an app share, an instance without the wrapper reads a compressed value
as its raw bytes, so it would serve a cached page as garbage. Turn compression on in two steps:

1. Deploy every instance with `Level: compression.LevelDisabled`.
2. Once all of them run it, deploy with compression on.

To remove the wrapper, deploy every instance with `Level: compression.LevelDisabled`. Then wait until every compressed value has
expired, been rewritten or been deleted, and only then remove the wrapper. A key stored without an expiration never
expires, so rewrite or delete it.

**Note:** Anything that reads the keys directly sees compressed bytes: the wrapped storage's `Conn()` and `Keys()`,
`redis-cli`, Lua scripts and other services. Server-side commands such as `GETRANGE` or `APPEND` do not work on
compressed values. A compressed value starts with the bytes `0xC1 'G' 'F' 'Z'`, then the algorithm (`1` zstd, `2` zlib,
`3` lz4, `4` snappy), then the original length as a varint, then the compressed data.

**Note:** Those four bytes are reserved. Text, JSON, numbers and MessagePack never start with `0xC1`, but other binary
data can:

- A value that was in the store before the wrapper was added and starts with these bytes is read as one of the
  wrapper's own values. Rewrite such values before adding the wrapper.
- The wrapper stores a value that starts with these bytes behind a 5-byte prefix, at every level including
  `LevelDisabled`. An instance without the wrapper reads that prefix too, so during the rollout above such values look
  different to it. Before removing the wrapper, rewrite them without it as well.

**Note:** When the wrapped storage has atomic counters (`IncrementWithContext`, as Redis and Memory do), the wrapper
passes them through unchanged, so the limiter's `AtomicFixedWindow` keeps working. Counters are never compressed, and
an integer written with `Set`, leading zeros included, is stored as it is, so it can still be incremented.

**Note:** `Close` closes the wrapped storage. `Conn()` and `Keys()` are not on the wrapper: call them on the wrapped
storage.

**Note:** One `Get` never decompresses more than `MaxSize` (8 MiB by default). A compressed value that claims more is
refused with an error wrapping `compression.ErrTooLarge` before it is decompressed, so a small value planted in the
store cannot make a read allocate more than `MaxSize` to decompress it. `MaxSize` does not limit what the wrapped
storage reads: it returns each stored value at its full size, and an uncompressed value of any size passes through. An
instance that reads a store needs a `MaxSize` at least as large as that of every instance that writes it, or it refuses
their larger values.

**Note:** A value that cannot be decoded, because it was corrupted or written by a later version with an algorithm this
one does not know, makes `Get` return an error that wraps `compression.ErrCorrupt`. Zstd and Zlib carry a checksum
and refuse corrupted data. LZ4 and Snappy store blocks without one: they catch a broken structure, but a flipped bit
can decode to wrong data without an error.

### Installation
Compression is tested on the 2 last [Go versions](https://golang.org/dl/) with support for modules. So make sure to initialize one first if you didn't do that yet:
```bash
go mod init github.com/<user>/<repo>
```
And then install the compression wrapper, along with the storage it wraps:
```bash
go get github.com/gofiber/storage/middleware/compression
```

### Examples
Import the wrapper and a storage package.
```go
import (
	"github.com/gofiber/storage/middleware/compression"
	"github.com/gofiber/storage/redis/v3"
)
```

You can use the following possibilities to create a storage:
```go
// Compress values of 1 KiB and more with zstd
store := compression.New(redis.New())

// Initialize custom config
store := compression.New(redis.New(), compression.Config{
	Algorithm: compression.LZ4,
	Level:     compression.LevelBestSpeed,
	MinSize:   2048,
})

// Use it like any other storage, for example with the cache middleware
app.Use(cache.New(cache.Config{
	Storage: store,
}))
```

### Choosing an Algorithm
Measured on one core of a 2.1 GHz Xeon at `LevelDefault`, on slices of an HTML page. Each cell shows the space saved,
then the time to compress and to decompress one value:

| Value size | Zstd               | Zlib               | LZ4                | Snappy             |
|------------|--------------------|--------------------|--------------------|--------------------|
| 1 KB       | 54% · 8.6 / 3.0 µs | 57% · 7.4 / 3.4 µs | 36% · 1.6 / 0.2 µs | 42% · 1.1 / 0.2 µs |
| 16 KB      | 66% · 65 / 22 µs   | 67% · 150 / 35 µs  | 48% · 25 / 2.8 µs  | 50% · 17 / 3.9 µs  |

JSON compresses further: zstd saves 73% of a 1 KB value and 86% of a 16 KB one. Values under 1 KB save little, which
is why `MinSize` defaults to 1024.

- **Zstd**, the default, saves the most for its speed.
- **LZ4** and **Snappy** decompress several times faster and save less. They suit stores read far more often than
  written, and the Memory storage, where there is no network to hide the time.
- **Zlib** saves about as much as Zstd but compresses up to 2.7 times slower on larger values.

`LevelBetter` and `LevelBestCompression` save a few percent more and cost much more:

- Zstd's encoders hold about 20 MB (`LevelBetter`) and 50 MB (`LevelBestCompression`) each. At most 4 of them are kept,
  so those levels compress at most 4 values at a time.
- Snappy's `LevelBestCompression` takes about 0.5 ms per 16 KB value.

Decompression costs about the same whatever the level.

### Config
```go
type Config struct {
	// Algorithm compresses new values. Values already stored with another algorithm are still read.
	//
	// Optional. Default is Zstd
	Algorithm Algorithm

	// Level sets how new values are compressed. LevelDisabled stores them uncompressed and still reads compressed
	// ones. An unknown level is replaced by the default.
	//
	// Optional. Default is LevelDefault
	// LevelDisabled:        -1
	// LevelDefault:          0
	// LevelBestSpeed:        1
	// LevelBestCompression:  2
	// LevelBetter:           3
	Level Level

	// MinSize is the size in bytes from which a value is compressed. Smaller values are stored as they are.
	//
	// Optional. Default is 1024
	MinSize int

	// MaxSize is the size in bytes above which a value is stored uncompressed. On Get, a compressed value that claims
	// more is refused with ErrTooLarge before it is decompressed, so one Get never decompresses more than this.
	// An instance that reads a store needs a MaxSize at least as large as that of every instance that writes it.
	//
	// Optional. Default is 8 MiB (8 << 20); at most 512 MiB
	MaxSize int
}
```

`Algorithm` is one of `compression.Zstd`, `compression.Zlib`, `compression.LZ4` and `compression.Snappy`. The levels
have the names and values of Fiber's compress middleware, with `compression.LevelBetter` added between the default and
the best compression.

### Default Config
```go
var ConfigDefault = Config{
	Algorithm: Zstd,
	Level:     LevelDefault,
	MinSize:   1024,
	MaxSize:   8 << 20,
}
```

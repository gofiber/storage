---
id: valkey
title: Valkey
---

![Release](https://img.shields.io/github/v/tag/gofiber/storage?filter=valkey*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://img.shields.io/github/actions/workflow/status/gofiber/storage/test-valkey.yml?label=Tests)

A fast Valkey Storage that does auto pipelining and supports client side caching. Implementation is based on [valkey-io/valkey](https://github.com/valkey-io/valkey-go).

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
func NewFromConnection(conn valkey.Client, config ...Config) *Storage
func NewFromConnectionWithContext(ctx context.Context, conn valkey.Client, config ...Config) *Storage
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
func (s *Storage) Conn() valkey.Client
```

**Note:** `AlwaysPipelining` defaults to true and this config reads a zero value as "not set", so setting it to false has no effect. Use `DisableAlwaysPipelining: true` to turn it off, the same way `DisableRetry` and `DisableCache` work.

**Note:** `IncrementWithContext` sends its script once and never retries it, whatever `DisableRetry` says. If the reply is lost, for example when the connection drops after the server ran the script, the call returns an error and the increment may or may not have been applied, but never more than once: a lost reply never gives back or counts more than one hit. The one exception is a client passed to `NewFromConnection` or `NewFromConnectionWithContext` with `ConnLifetime` set: if its connection expires while a reply is outstanding and the server does not answer within about a second, the client sends the script again, so it can run more than once. The script calls `PTTL`, `GET`, `SET` and `INCRBY`, so an ACL user needs `EVAL` and those commands.

### Installation

The valkey driver is tested on the latest two [Go version](https://golang.org/dl/) with support for modules. So make sure to initialize one first if you didn't do that yet:

```bash
go mod init github.com/<user>/<repo>
```

And then install the valkey implementation:

```bash
go get github.com/gofiber/storage/valkey
```

### Examples

Import the storage package.

```go
import "github.com/gofiber/storage/valkey"
```

You can use the one of the following options to create a Valkey Storage:

```go
// Initialize default config (localhost:6379)
store := valkey.New()

// Initialize custom config 
store := valkey.New(valkey.Config{
    InitAddress:    []string{"localhost:6380"},
    Username:       "",
    Password:       "",
    Database:       0,
    Reset:          false,
    TLSConfig:      nil,
})

// Initialize using Redis-style URL
store := valkey.New(valkey.Config{
    URL:    "redis://localhost:6379",
})

// Initialize Valkey Cluster Client
store := valkey.New(valkey.Config{
    InitAddress:    []string{":6379", ":6380"},
})

// Create a client with support for TLS
cer, err := tls.LoadX509KeyPair("./client.crt", "./client.key")
if err != nil {
	log.Println(err)
	return
}
tlsCfg := &tls.Config{
	MinVersion:            tls.VersionTLS12,
	InsecureSkipVerify:    true,
	Certificates:          []tls.Certificate{cer},
}
store = valkey.New(valkey.Config{
    InitAddress:    []string{"localhost:6380"},
    Username:       "<user>",
    Password:       "<password>",
    SelectDB:       0,
    TLSConfig:      tlsCfg,
})

```

### Config

```go
type Config struct {
	// Server username
	//
	// Optional. Default is ""
	Username string

	// Server password
	//
	// Optional. Default is ""
	Password string

	// ClientName will execute the `CLIENT SETNAME ClientName` command for each conn.
	//
	// Optional. Default is ""
	ClientName string

	// URL standard format Redis-style URL. If this is set all other config options, InitAddress, Username, Password, ClientName, and SelectDB have no effect.
	//
	// Example: redis://<user>:<pass>@localhost:6379/<db>
	// Optional. Default is ""
	URL string

	// SelectDB to be selected after connecting to the server.
	//
	// Optional. Default is 0
	SelectDB int

	// Either a single address or a seed list of host:port addresses, this enables FailoverClient and ClusterClient
	//
	// Optional. Default is []string{"127.0.0.1:6379"}
	InitAddress []string

	// TLS Config to use. When set TLS will be negotiated.
	//
	// Optional. Default is nil
	TLSConfig *tls.Config

	// CacheSizeEachConn is valkey client side cache size that bind to each TCP connection to a single valkey instance.
	//
	// Optional. The default is DefaultCacheBytes: 128 * (1 << 20)
	CacheSizeEachConn int

	// RingScaleEachConn sets the size of the ring buffer in each connection to (2 ^ RingScaleEachConn).
	//
	// Optional. The default is RingScaleEachConn, which results into having a ring of size 2^10 for each connection.
	RingScaleEachConn int

	// ReadBufferEachConn is the size of the bufio.NewReaderSize for each connection, default to DefaultReadBuffer (0.5 MiB).
	//
	// Optional. The default is DefaultReadBuffer: 1 << 19
	ReadBufferEachConn int

	// WriteBufferEachConn is the size of the bufio.NewWriterSize for each connection, default to DefaultWriteBuffer (0.5 MiB).
	//
	// Optional. The default is DefaultWriteBuffer: 1 << 19
	WriteBufferEachConn int

	// BlockingPoolSize is the size of the connection pool shared by blocking commands (ex BLPOP, XREAD with BLOCK).
	//
	// Optional. The default is DefaultPoolSize: 1000
	BlockingPoolSize int

	// PipelineMultiplex determines how many tcp connections used to pipeline commands to one valkey instance.
	//
	// Optional. The default for single and sentinel clients is 2, which means 4 connections (2^2).
	PipelineMultiplex int

	// DisableRetry disables retrying read-only commands under network errors
	//
	// Optional. The default is False
	DisableRetry bool

	// DisableCache falls back Client.DoCache/Client.DoMultiCache to Client.Do/Client.DoMulti
	//
	// Optional. The default is false
	DisableCache bool

	// AlwaysPipelining makes valkey.Client always pipeline valkey commands even if they are not issued concurrently.
	//
	// Optional. The default is true
	AlwaysPipelining bool

	// DisableAlwaysPipelining turns AlwaysPipelining off. That field defaults to
	// true and a zero value reads as "not set", so setting it false does nothing;
	// this is the way to disable it, matching DisableRetry and DisableCache.
	//
	// Optional. Default is false
	DisableAlwaysPipelining bool

	// Reset clears any existing keys in existing Collection
	//
	// Optional. Default is false
	Reset bool

	// CacheTTL, when positive, serves Get from the client-side cache for up to this long. A cached Get can
	// briefly return a value the storage's own write just replaced or deleted, and the server keeps a record of every
	// key read this way, so leave it off for sessions, limiters and keys taken from requests.
	//
	// Optional. Default is 0 (Get always reads from the server)
	CacheTTL time.Duration
}
```

### Default Config

```go
var ConfigDefault = Config{
	Username:                "",
	Password:                "",
	ClientName:              "",
	SelectDB:                0,
	InitAddress:             []string{"127.0.0.1:6379"},
	TLSConfig:               nil,
	CacheSizeEachConn:       valkey.DefaultCacheBytes,
	RingScaleEachConn:       valkey.DefaultRingScale,
	ReadBufferEachConn:      valkey.DefaultReadBuffer,
	WriteBufferEachConn:     valkey.DefaultWriteBuffer,
	BlockingPoolSize:        valkey.DefaultPoolSize,
	PipelineMultiplex:       2,
	DisableRetry:            false,
	DisableCache:            false,
	AlwaysPipelining:        true,
	DisableAlwaysPipelining: false,
	Reset:                   false,
	CacheTTL:                0,
}
```

### Using an Existing Valkey Connection
If your application already holds a `valkey.Client`, you can build the storage on it instead of creating a second one. Only `CacheTTL` and `Reset` are read from the config; the connection settings come from the client, and nothing touches the network unless `Reset` is set.

The client stays yours to close: `Close` on a storage built this way leaves it open, so the rest of your application keeps working. The storage itself is closed, and any operation on it afterwards returns `ErrClosed`.

> **Warning:** `Reset` — the config option and the method — issues `FLUSHDB` on the client's database, deleting every key in it, not just this storage's entries.

```go
import (
    "github.com/gofiber/storage/valkey"
    valkeylib "github.com/valkey-io/valkey-go"
)

func main() {
    client, err := valkeylib.NewClient(valkeylib.ClientOption{
        InitAddress: []string{"127.0.0.1:6379"},
    })
    if err != nil {
        panic(err)
    }
    defer client.Close()

    store := valkey.NewFromConnection(client)
    defer store.Close()
}
```

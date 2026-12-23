---
id: etcd
title: Etcd
---

![Release](https://img.shields.io/github/v/tag/gofiber/storage?filter=etcd*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://img.shields.io/github/actions/workflow/status/gofiber/storage/test-etcd.yml?label=Tests)

A Etcd storage driver using [`etcd-io/etcd`](https://github.com/etcd-io/etcd).

### Table of Contents
- [Signatures](#signatures)
- [Installation](#installation)
- [Examples](#examples)
- [Config](#config)
- [Default Config](#default-config)

### Signatures
```go
func New(config ...Config) *Storage
func NewFromConnection(db *clientv3.Client, config ...Config) *Storage
func (s *Storage) Get(key string) ([]byte, error)
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error)
func (s *Storage) Set(key string, val []byte, exp time.Duration) error
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error
func (s *Storage) Delete(key string) error
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error
func (s *Storage) Reset() error
func (s *Storage) ResetWithContext(ctx context.Context) error
func (s *Storage) Close() error
func (s *Storage) Conn() *clientv3.Client
```

### Installation
Etcd requires Go 1.26 or newer — the version required by [`etcd-io/etcd`](https://github.com/etcd-io/etcd) v3.7 — and is tested on the latest [Go versions](https://golang.org/dl/) with support for modules. So make sure to initialize one first if you didn't do that yet:
```bash
go mod init github.com/<user>/<repo>
```
And then install the etcd implementation:
```bash
go get github.com/gofiber/storage/etcd/v2
```

### Examples
Import the storage package.
```go
import "github.com/gofiber/storage/etcd/v2"
```

You can use the following possibilities to create a storage:
```go
// Initialize default config
store := etcd.New()

// Initialize custom config
store := etcd.New(Config{
    Endpoints: []string{"localhost:2379"},
})

```

### Config
```go
type Config struct {
    // Endpoints is a list of URLs.
    Endpoints   []string
    // DialTimeout is the timeout for failing to establish a connection.
    DialTimeout time.Duration
    // Username is a username for authentication.
    Username    string
    // Password is a password for authentication.
    Password    string
	// TLS holds the client secure credentials, if any.
	TLS *tls.Config
    // Prefix is put in front of every key, and Reset deletes the keys that start with it.
    // End it with a separator, or Reset also deletes the keys of a longer prefix.
    //
    // Optional. Default is "fiber_storage/"
    Prefix string
}
```

### Default Config
```go
var ConfigDefault = Config{
    Endpoints:   []string{"localhost:2379"},
    DialTimeout: 2 * time.Second,
    Username:    "",
    Password:    "",
    TLS:         nil,
    Prefix:      "fiber_storage/",
}
```

### Keys on a Shared Cluster
The storage keeps its entries under `Prefix`: it reads, writes and resets only keys that start with it. Applications that share a cluster need a prefix each, or they read each other's entries and a `Reset` of one deletes those of all.

`Set` and `Delete` revoke the lease of the entry they replace, while `Reset` leaves leases to expire. A lease that other code attached to several keys, such as a `concurrency.Session` lease, takes all of its keys with it, so do not store keys of your own under the prefix. With authentication enabled, `Set` and `Delete` also need read permission on the prefix, since they fetch the entry they replace.

> **Upgrading:** versions up to v2.3.7 stored keys at the root of the keyspace, without a prefix. This version does not find those entries, so sessions start over. Entries with an expiration leave etcd on their own; delete those stored without one with `etcdctl`. With authentication enabled, give the role access to the prefix before you upgrade. Upgrade all instances of an application together: old and new ones do not see each other's entries, and a `Reset` on an old one still deletes every key in the cluster.

### Using an Existing Etcd Connection
If your application already holds a `*clientv3.Client`, you can build the storage on it instead of dialing a second time.

The client stays yours to close: `Close` on a storage built this way leaves it open, so the rest of your application keeps working. The storage itself is closed: any operation on it afterwards returns `ErrClosed`.

Of the config, only `Prefix` is read. Your own keys are safe from the storage as long as none of them starts with it.

```go
import (
    "github.com/gofiber/storage/etcd/v2"
    clientv3 "go.etcd.io/etcd/client/v3"
)

func main() {
    client, err := clientv3.New(clientv3.Config{
        Endpoints: []string{"localhost:2379"},
    })
    if err != nil {
        panic(err)
    }
    defer client.Close()

    store := etcd.NewFromConnection(client, etcd.Config{
        Prefix: "my_app/sessions/",
    })
    defer store.Close()
}
```

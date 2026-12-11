---
id: azureblob
title: Azure Blob
---

![Release](https://img.shields.io/github/v/tag/gofiber/storage?filter=azureblob*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://img.shields.io/github/actions/workflow/status/gofiber/storage/test-azureblob.yml?label=Tests)

[Azure Blob storage](https://azure.microsoft.com/en-us/products/storage/blobs/#overview) is Microsoft's object storage solution for the cloud.

**Note:** Azure Blob has no per-blob time to live, so the expiration passed to `Set` is stored in the blob metadata `exp` (Unix seconds, rounded up) and `Get` treats a blob past that deadline as missing. Expired blobs are not deleted by the driver: they are replaced by the next `Set` or removed by `Delete` or `Reset`. A [lifecycle management policy](https://learn.microsoft.com/en-us/azure/storage/blobs/lifecycle-management-overview) can reclaim them, but it only knows the blob age: count days since the last modification (each `Set` rewrites the blob), pick an age above your longest expiration, and note that it also removes entries stored without one. Blobs written by earlier versions carry no deadline and never expire; to drop them, clear the container (for example with `Reset`) once every instance runs this version.

**Note:** Azure Blob Storage stores a backslash in a blob name as a forward slash, so a key such as `a\b` would share the entry of `a/b`. Keys that contain a backslash are therefore refused: `Set` returns `ErrInvalidKey`, and `Get` and `Delete` treat them as missing. An entry that an earlier version wrote under such a key is in the blob of the forward-slash key; remove it with `Delete` of that key or with `Reset`.

**Note:** The text of an error returned by `Get`, `Set`, `Delete` and `Reset` holds the operation and the status and error code of the response, or the cause of a failed connection (`azureblob: get failed: 503 ServerBusy`), and leaves out the request URL, which names the account, the container and the key. The Azure SDK's error stays in the chain: `bloberror.HasCode` and `errors.Is` work as before, and `errors.As` with an `*azcore.ResponseError` gives the full response.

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
func NewFromConnection(client *azblob.Client, config ...Config) *Storage
func NewFromConnectionWithContext(ctx context.Context, client *azblob.Client, config ...Config) *Storage
func (s *Storage) Get(key string) ([]byte, error)
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error)
func (s *Storage) Set(key string, val []byte, exp time.Duration) error
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error
func (s *Storage) Delete(key string) error
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error
func (s *Storage) Reset() error
func (s *Storage) ResetWithContext(ctx context.Context) error
func (s *Storage) Close() error
func (s *Storage) Conn() *azblob.Client
```

### Installation

Azure blob storage driver is tested on the 2 last [Go versions](https://golang.org/dl/) with support for modules. So make sure to initialize one first if you didn't do that yet:

```bash
go mod init github.com/<user>/<repo>
```

And then install the azure blob implementation:

```bash
go get github.com/gofiber/storage/azureblob/v2
```

### Examples

Import the storage package.

```go
import "github.com/gofiber/storage/azureblob/v2"
```

You can use the following possibilities to create a storage:

```go
// Initialize default config
store := azureblob.New()

// Initialize custom config
store := azureblob.New(azureblob.Config{
    Account:   "test",
    Container: "test",
    Credentials: Credentials{
        Account: "test",
        Key:     "YXp1cml0ZWtleQo=",
    },
})
```

### Config

```go
type Config struct {
    // Storage account name.
    Account string
    // Container name.
    Container string
    // Storage endpoint.
    // Optional. Default: "https://STORAGEACCOUNTNAME.blob.core.windows.net"
    Endpoint string
    // Request timeout.
    // Optional. Default is 0 (no timeout)
    RequestTimeout time.Duration
    // Reset clears any existing keys in existing container.
    // Optional. Default is false
    Reset bool
    // Credentials overrides AWS access key and AWS secret access key. Not recommended.
    // Optional. Default is Credentials{}
    Credentials Credentials
    // The maximum number of times requests that encounter retryable failures should be attempted.
    // Optional. Default is 3
    MaxAttempts int
}
```

### Default Config

```go
var ConfigDefault = Config{
    Account:        "",
    Container:      "",
    Endpoint:       "",
    RequestTimeout: 0,
    Reset:          false,
    MaxAttempts:    3,
}
```

### Using an Existing Azure Blob Client
If your application already holds an `*azblob.Client`, you can build the storage on it instead of creating a second one. Only the `Container`, `RequestTimeout` and `Reset` options are read; the endpoint and credentials come from the client.

The client stays yours to manage: `Close` on a storage built this way is a no-op, so the rest of your application keeps working.

```go
import (
    "github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
    "github.com/gofiber/storage/azureblob/v2"
)

func main() {
    cred, err := azblob.NewSharedKeyCredential("account", "key")
    if err != nil {
        panic(err)
    }

    client, err := azblob.NewClientWithSharedKeyCredential("https://account.blob.core.windows.net/", cred, nil)
    if err != nil {
        panic(err)
    }

    store := azureblob.NewFromConnection(client, azureblob.Config{
        Container: "fiber",
    })
    defer store.Close()
}
```

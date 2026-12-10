---
id: firestore
title: Firestore
---

![Release](https://img.shields.io/github/v/tag/gofiber/storage?filter=firestore*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://img.shields.io/github/actions/workflow/status/gofiber/storage/test-firestore.yml?label=Tests)

A Firestore storage driver using [cloud.google.com/go/firestore](https://pkg.go.dev/cloud.google.com/go/firestore).

**Note:** If no credentials are provided, the driver uses Application Default Credentials (ADC) or the `GOOGLE_APPLICATION_CREDENTIALS` environment variable. If credentials are provided via config (`Credentials` or `CredentialsPath`), those take precedence. See: [Google Cloud Authentication Guide](https://cloud.google.com/docs/authentication)

**Note:** An expired entry is never returned, but the driver deletes its document only when that key is read again. To have Firestore remove the others, enable a [TTL policy](https://cloud.google.com/firestore/docs/ttl) on the `exp_at` field of the collection, e.g. `gcloud firestore fields ttls update exp_at --collection-group=fiber_storage --enable-ttl` (add `--database=<id>` for a named database). Entries stored without an expiration have no `exp_at` field and are kept.

**Note:** A key is used as the document ID when Firestore accepts it as one. A key that contains `/`, is `.` or `..`, has the form `__x__`, is longer than 1500 bytes, is not valid UTF-8 or starts with `_fiber_sha256_` is stored under `_fiber_sha256_` followed by the hex SHA-256 of the key, so every entry is a document of the configured collection and `Reset` removes it. Earlier versions used a key with slashes as a path below the collection: a key such as `a/b/c` was written to a subcollection, and one such as `a/b` failed. Entries in those subcollections are no longer read, `Reset` does not remove them, and they have to be deleted by hand. A document stored by an earlier version under a key that starts with `_fiber_sha256_` is not read for the key that hashes to its ID either: its `k` field holds the ID itself, and `Get` checks that field under a hashed ID. The `k` field of a key that is not valid UTF-8 holds `_fiber_base64_` followed by the key in base64.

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
func NewFromConnection(client *firestore.Client, collection string) *Storage
func (s *Storage) Get(key string) ([]byte, error)
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error)
func (s *Storage) Set(key string, val []byte, exp time.Duration) error
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error
func (s *Storage) Delete(key string) error
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error
func (s *Storage) Reset() error
func (s *Storage) ResetWithContext(ctx context.Context) error
func (s *Storage) Close() error
func (s *Storage) Conn() *firestore.Client
```

### Installation

Firestore is tested on the last [Go versions](https://golang.org/dl/) with support for modules. So make sure to initialize one first if you didn't do that yet:

```bash
go mod init github.com/<user>/<repo>
```

And then install the firestore implementation:

```bash
go get github.com/gofiber/storage/firestore
```

### Examples

Import the storage package.

```go
import firestorage "github.com/gofiber/storage/firestore"
```

You can use the following possibilities to create a storage:

```go
// Initialize with Application Default Credentials
store := firestorage.New(firestorage.Config{
	ProjectID: "my-gcp-project",
})

// Initialize with service account JSON file
store := firestorage.New(firestorage.Config{
	ProjectID:       "my-gcp-project",
	CredentialsPath: "/path/to/service-account-key.json",
	Collection:      "sessions",
})

// Initialize with embedded credentials JSON
store := firestorage.New(firestorage.Config{
	ProjectID:   "my-gcp-project",
	Credentials: `{"type": "service_account", ...}`,
})

// Initialize with custom timeout
store := firestorage.New(firestorage.Config{
	ProjectID:      "my-gcp-project",
	Collection:     "fiber_storage",
	RequestTimeout: 10 * time.Second,
	Reset:          false,
})
```

#### Using an Existing Firestore Client

If you already have a Firestore client configured in your application, you can create a Storage instance directly from that client.

The client stays yours to close: `Close` on a storage built this way leaves it open, so the rest of your application keeps working. The storage itself is closed: any operation on it afterwards returns `ErrClosed`.

> **Behavior change:** `Close` used to close the client passed to `NewFromConnection`. It no longer does. If your application relied on `store.Close()` to release a client it created itself, close that client directly (`defer client.Close()`).

```go
import (
	"cloud.google.com/go/firestore"
	"context"
	firestorage "github.com/gofiber/storage/firestore"
)

ctx := context.Background()
client, err := firestore.NewClient(ctx, "my-gcp-project")
if err != nil {
	panic(err)
}
// The client is yours: closing the storage no longer closes it.
defer client.Close()

store := firestorage.NewFromConnection(client, "my_collection")
defer store.Close()
```

### Config

```go
type Config struct {
	// ProjectID is the Google Cloud project ID
	// Required. Will panic if empty
	ProjectID string

	// Collection name where data will be stored
	//
	// Optional. Default is "fiber_storage"
	Collection string

	// CredentialsPath is the path to the service account JSON key file
	// If not provided, Application Default Credentials (ADC) will be used
	//
	// Optional. Default is ""
	CredentialsPath string

	// Credentials is a JSON string with service account credentials
	// Takes precedence over CredentialsPath if both are provided
	//
	// Optional. Default is ""
	Credentials string

	// RequestTimeout is the timeout for Firestore requests
	//
	// Optional. Default is 10 seconds
	RequestTimeout time.Duration

	// Reset clears all documents in the collection on initialization; New panics if that fails
	//
	// Optional. Default is false
	Reset bool
}
```

### Default Config

```go
var ConfigDefault = Config{
	Collection:     "fiber_storage",
	RequestTimeout: 10 * time.Second,
	Reset:          false,
}
```

### Additional Resources

- [Firestore Go SDK Documentation](https://pkg.go.dev/cloud.google.com/go/firestore)
- [Firebase Console](https://console.firebase.google.com)
- [Google Cloud Firestore Documentation](https://cloud.google.com/firestore/docs)
- [Google Cloud Authentication Guide](https://cloud.google.com/docs/authentication)
- [Firestore Quotas and Limits](https://cloud.google.com/firestore/quotas)

---
id: s3
title: S3
---

![Release](https://img.shields.io/github/v/tag/gofiber/storage?filter=s3*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://img.shields.io/github/actions/workflow/status/gofiber/storage/test-s3.yml?label=Tests)

A S3 storage driver using [aws/aws-sdk-go-v2](https://github.com/aws/aws-sdk-go-v2).

**Note:** If config fields of credentials not given, credentials are using from the environment variables, ~/.aws/credentials, or EC2 instance role. If config fields of credentials given, credentials are using from config. Look at: [specifying credentials](https://aws.github.io/aws-sdk-go-v2/docs/configuring-sdk/#specifying-credentials)

**Note:** S3 has no per-object time to live, so `Set` stores the expiration as the object's user metadata `exp` (a Unix timestamp, rounded up to the second) and `Get` treats an object past it as missing. Expired objects are not deleted. A bucket lifecycle rule can reclaim them, but it only knows the object age: pick an age above your longest expiration, and note that it also removes entries stored without one. Objects written by earlier versions, or by `SetWithChecksum`, carry no expiration and never expire; to drop them, clear the bucket (for example with `Reset`) once every instance runs this version.

**Note:** Values above 5 MiB are sent as a multipart upload, which is aborted when `Set` fails. If `RequestTimeout` or the caller's context ended the upload, the abort is sent after it and can take up to 5 more seconds. The abort is best effort (a crash or an unreachable S3 leaves the parts), and such parts are invisible to `Get`, `Delete`, `Reset` and object-age rules: add an `AbortIncompleteMultipartUpload` lifecycle rule to the bucket to reclaim them.

**Note:** A key is used as the object name, except for the slashes and percent signs it starts with, which are stored percent-encoded (`/a` is the object `%2Fa`, `%a` is `%25a`): MinIO drops leading slashes from object names, so `/a`, `//a` and `a` would share one object. Entries that earlier versions stored under keys starting with `/` or `%` are no longer found; to drop them, clear the bucket (for example with `Reset`). Such an entry is not read through another key either: an object whose name was encoded carries the user metadata `x-amz-meta-encoded`, and `Get` ignores an object under an encoded name without it, such as the object `%2Fa` that an earlier version stored for the key `%2Fa` and that `/a` maps to now. `Set` and `Delete` of `/a` still replace or remove that object, so clear the bucket before the first `New` of this version if entries under keys starting with `/` or `%` matter. An earlier version does not know the marker, and reads the object this version writes for `/a` as the entry of `%2Fa`: do not let earlier versions use the bucket alongside this one, as in a rolling upgrade, and before rolling back, stop the writes and delete the objects that carry `x-amz-meta-encoded`, or clear the bucket. Each encoded character takes three bytes of the 1024 bytes S3 allows in an object name, two more than in the key, so a key starting with `/` or `%` must be two bytes shorter for each.

### Table of Contents

- [Signatures](#signatures)
- [Installation](#installation)
- [Examples](#examples)
- [Config](#config)
- [Default Config](#default-config)

### Signatures

```go
func New(config ...Config) Storage
func NewFromConnection(svc *s3.Client, config ...Config) *Storage
func (s *Storage) Get(key string) ([]byte, error)
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error)
func (s *Storage) Set(key string, val []byte, exp time.Duration) error
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error
func (s *Storage) Delete(key string) error
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error
func (s *Storage) Reset() error
func (s *Storage) ResetWithContext(ctx context.Context) error
func (s *Storage) Close() error
func (s *Storage) Conn() *s3.Client

// Additional useful methods.
func (s *Storage) CreateBucket(bucket string) error
func (s *Storage) DeleteBucket(bucket string) error
func (s *Storage) DeleteMany(keys ...string) error
func (s *Storage) SetWithChecksum(key string, val []byte, checksum map[types.ChecksumAlgorithm][]byte) error
```

### Installation

S3 is tested on the 2 last [Go versions](https://golang.org/dl/) with support for modules. So make sure to initialize one first if you didn't do that yet:
```bash
go mod init github.com/<user>/<repo>
```
And then install the s3 implementation:
```bash
go get github.com/gofiber/storage/s3/v2
```

### Examples

Import the storage package.

```go
import "github.com/gofiber/storage/s3/v2"
```

You can use the following possibilities to create a storage:
```go
// Initialize default config
store := s3.New()

// Initialize custom config
store := s3.New(s3.Config{
	Bucket:   "my-bucket-url",
	Endpoint: "my-endpoint",
	Region:   "my-region",
	Reset:    false,
})
```

Create an object with `Set()`:
```go
err := store.Set("my-key", []byte("my-value"), 0)
```

Or, call `SetWithChecksum()` to create an object with checksum to
ask S3 server to verify data integrity on server side:

> Currently 4 algorithms are supported:
>   - types.ChecksumAlgorithmCrc32 (`CRC32`)
>   - types.ChecksumAlgorithmCrc32c (`CRC32C`)
>   - types.ChecksumAlgorithmSha1 (`SHA1`)
>   - types.ChecksumAlgorithmSha256 (`SHA256`)
>
> For more information, see [PutObjectInput](https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/service/s3#PutObjectInput).

```go
key := "my-key"
val := []byte("my-value")

hash := sha256.New()
hash.Write(val)
sha256sum := hash.Sum(nil)

// import "github.com/aws/aws-sdk-go-v2/service/s3/types"
checksum  = map[types.ChecksumAlgorithm][]byte{
    types.ChecksumAlgorithmSha256: sha256sum,
}

err := store.SetWithChecksum(key, val, checksum)
```

The checksum is that of the whole value, which S3 only verifies on a single `PutObject`. A value with a checksum is therefore sent in one request whatever its size (S3 accepts up to 5 GB), while `Set` switches to a multipart upload above 5 MiB.

### Config
```go
// Config defines the config for storage.
type Config struct {
	// S3 bucket name
	Bucket string

	// AWS endpoint
	Endpoint string

	// AWS region
	Region string

	// Request timeout
	//
	// Optional. Default is 0 (no timeout)
	RequestTimeout time.Duration

	// Reset clears any existing keys in existing Bucket
	//
	// Optional. Default is false
	Reset bool

    // Credentials overrides AWS access key and AWS secret access key. Not recommended.
	//
	// Optional. Default is Credentials{}
	Credentials Credentials

	// The maximum number of times requests that encounter retryable failures should be attempted.
	//
	// Optional. Default is 3
	MaxAttempts int

}

type Credentials struct {
	AccessKey       string
	SecretAccessKey string
}
```

### Default Config

The default configuration lacks Bucket, Region, and Endpoint which are all required and must be overwritten:

```go
// ConfigDefault is the default config
var ConfigDefault = Config{
	Bucket:         "",
	Region:         "",
	Endpoint:       "",
	Credentials:    Credentials{},
	MaxAttempts:    3,
	RequestTimeout: 0,
	Reset:          false,
}
```

### Using an Existing S3 Client
If your application already holds an `*s3.Client`, you can build the storage on it instead of creating a second one. Only the `Bucket`, `RequestTimeout` and `Reset` options are read; the endpoint and credentials come from the client.

The client stays yours to manage: `Close` on a storage built this way is a no-op, so the rest of your application keeps working.

```go
import (
    "context"

    awsconfig "github.com/aws/aws-sdk-go-v2/config"
    awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
    "github.com/gofiber/storage/s3/v2"
)

func main() {
    awscfg, err := awsconfig.LoadDefaultConfig(context.Background())
    if err != nil {
        panic(err)
    }

    client := awss3.NewFromConfig(awscfg)

    store := s3.NewFromConnection(client, s3.Config{
        Bucket: "my-bucket",
    })
    defer store.Close()
}
```

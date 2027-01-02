package minio

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// Storage interface that is implemented by storage providers
type Storage struct {
	minio *minio.Client
	cfg   Config
}

// maxPresize bounds how far Get trusts Content-Length for its up-front allocation.
const maxPresize = 64 << 20

// errBucketNotFound is returned by CheckBucketWithContext when the configured
// bucket does not exist, as opposed to an operational error (auth, network,
// context cancellation) where the bucket should not be (re)created.
var errBucketNotFound = errors.New("the specified bucket does not exist")

// expMetadataKey is the user metadata (x-amz-meta-exp) that holds an entry's deadline in Unix seconds.
const expMetadataKey = "exp"

// New creates a new minio storage using context.Background() for initialization.
func New(config ...Config) *Storage {
	return NewWithContext(context.Background(), config...)
}

// NewWithContext creates a new minio storage, using ctx for the initialization
// operations (optional reset and bucket check/creation).
func NewWithContext(ctx context.Context, config ...Config) *Storage {
	// Set default config
	cfg := configDefault(config...)

	// Set MaxRetry
	minio.MaxRetry = cfg.MaxRetry

	transport, err := newTransport(cfg.Secure)
	if err != nil {
		panic(err)
	}

	// Minio instance
	minioClient, err := minio.New(cfg.Endpoint, &minio.Options{
		Creds:     credentials.NewStaticV4(cfg.Credentials.AccessKeyID, cfg.Credentials.SecretAccessKey, cfg.Token),
		Secure:    cfg.Secure,
		Region:    cfg.Region,
		Transport: transport,
	})
	if err != nil {
		panic(err)
	}

	return newStorage(ctx, minioClient, cfg)
}

// maxConns is the most connections a storage opens to the server, as many as the AWS SDK opens to a host by default.
const maxConns = 2048

// newTransport returns minio-go's default transport with an idle pool as large as the connections it may open. The
// library keeps 16 idle connections to a host and opens as many as there are calls: all calls of a storage go to one
// host, so every burst of concurrent calls would close all but 16 of the connections it opened and the next burst
// dial them again, each closed connection holding its local port in TIME_WAIT until none is left to dial from. Here
// at most maxConns are opened, further calls wait for a free one, and idle ones still close after the idle timeout.
func newTransport(secure bool) (*http.Transport, error) {
	tr, err := minio.DefaultTransport(secure)
	if err != nil {
		return nil, err
	}

	tr.MaxConnsPerHost = maxConns
	tr.MaxIdleConnsPerHost = maxConns
	tr.MaxIdleConns = max(tr.MaxIdleConns, maxConns)

	return tr, nil
}

// NewFromConnection creates a minio storage on an existing client, using context.Background()
// for the initialization operations.
func NewFromConnection(client *minio.Client, config ...Config) *Storage {
	return NewFromConnectionWithContext(context.Background(), client, config...)
}

// NewFromConnectionWithContext creates a minio storage on an existing client, which stays the caller's
// to manage, using ctx for the initialization operations (optional reset and bucket check/creation).
// Only the Bucket, Region, Reset and object options are read; the endpoint and credentials come from the client.
func NewFromConnectionWithContext(ctx context.Context, client *minio.Client, config ...Config) *Storage {
	if client == nil {
		panic("minio: nil client")
	}

	return newStorage(ctx, client, configDefault(config...))
}

// newStorage prepares the bucket on client.
func newStorage(ctx context.Context, client *minio.Client, cfg Config) *Storage {
	storage := &Storage{minio: client, cfg: cfg}

	// check bucket — before the reset, which lists the bucket and so needs it to exist
	err := storage.CheckBucketWithContext(ctx)
	if err != nil {
		// Only create the bucket when it is genuinely missing; surface any
		// other (auth/network/context) error instead of masking it.
		if !errors.Is(err, errBucketNotFound) {
			panic(err)
		}
		if err = storage.CreateBucketWithContext(ctx); err != nil {
			panic(err)
		}
	}

	// Reset all entries if set to true
	if cfg.Reset {
		if err := storage.ResetWithContext(ctx); err != nil {
			panic(err)
		}
	}

	return storage
}

// GetWithContext retrieves the value associated with the given key using the provided context.
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	if len(key) <= 0 {
		return nil, errors.New("the key value is required")
	}

	// Core returns the size with the body of the same GET, so the caller-owned value is allocated once.
	body, info, _, err := minio.Core{Client: s.minio}.GetObject(ctx, s.cfg.Bucket, key, s.cfg.GetObjectOptions)
	if minio.ToErrorResponse(err).Code == minio.NoSuchKey {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := body.Close(); err != nil {
			log.Printf("Error closing object: %v\n", err)
		}
	}()

	// objects without a deadline, such as those written by older versions, never expire
	exp, _ := strconv.ParseInt(info.Metadata.Get("X-Amz-Meta-"+expMetadataKey), 10, 64)
	if exp != 0 && exp <= time.Now().Unix() {
		// drain small bodies so the keep-alive connection is reused
		_, _ = io.Copy(io.Discard, io.LimitReader(body, 64<<10))
		return nil, nil
	}

	var bb bytes.Buffer
	if info.Size > 0 && info.Size <= maxPresize {
		// MinRead spare bytes take the final EOF read, which is where GetObjectOptions.Checksum is verified.
		bb.Grow(int(info.Size) + bytes.MinRead)
	}
	if _, err := bb.ReadFrom(body); err != nil {
		return nil, err
	}
	return bb.Bytes(), nil
}

// Get value by key
func (s *Storage) Get(key string) ([]byte, error) {
	return s.GetWithContext(context.Background(), key)
}

// SetWithContext key with value with context
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	if len(key) <= 0 {
		return errors.New("the key value is required")
	}

	// create Reader
	file := bytes.NewReader(val)

	// set content type on a per-call copy, so the shared config is only read and puts need no lock
	opts := s.cfg.PutObjectOptions
	opts.ContentType = http.DetectContentType(val)
	// Copied per call so a deadline never leaks into another call; a configured exp in any spelling maps to the
	// same header and would override (or, with exp 0, invent) the deadline, so it is dropped.
	opts.UserMetadata = make(map[string]string, len(s.cfg.PutObjectOptions.UserMetadata)+1)
	for k, v := range s.cfg.PutObjectOptions.UserMetadata {
		if !strings.EqualFold(k, expMetadataKey) && !strings.EqualFold(k, "X-Amz-Meta-"+expMetadataKey) {
			opts.UserMetadata[k] = v
		}
	}
	if exp > 0 {
		// Round the one-second deadline up: truncating expires early, and a sub-second expiration would be stored as past.
		deadline := time.Now().Add(exp)
		expireAt := deadline.Unix()
		if deadline.Nanosecond() != 0 {
			expireAt++
		}
		opts.UserMetadata[expMetadataKey] = strconv.FormatInt(expireAt, 10)
	}

	// put object
	_, err := s.minio.PutObject(ctx, s.cfg.Bucket, key, file, file.Size(), opts)

	return err
}

// Set key with value
func (s *Storage) Set(key string, val []byte, exp time.Duration) error {
	return s.SetWithContext(context.Background(), key, val, exp)
}

// DeleteWithContext key with value with context
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error {
	if len(key) <= 0 {
		return errors.New("the key value is required")
	}

	// remove
	err := s.minio.RemoveObject(ctx, s.cfg.Bucket, key, s.cfg.RemoveObjectOptions)

	return err
}

// Delete entry by key
func (s *Storage) Delete(key string) error {
	return s.DeleteWithContext(context.Background(), key)
}

// ResetWithContext all keys with context
func (s *Storage) ResetWithContext(ctx context.Context) error {
	objectsCh := make(chan minio.ObjectInfo)

	// Send object names that are needed to be removed to objectsCh
	go func() {
		defer close(objectsCh)
		// List all objects from a bucket-name with a matching prefix.
		for object := range s.minio.ListObjects(ctx, s.cfg.Bucket, s.cfg.ListObjectsOptions) {
			if object.Err != nil {
				log.Println(object.Err)
			}
			objectsCh <- object
		}
	}()

	opts := minio.RemoveObjectsOptions{
		GovernanceBypass: true,
	}

	var errs []error
	for err := range s.minio.RemoveObjects(ctx, s.cfg.Bucket, objectsCh, opts) {
		errs = append(errs, err.Err)
	}

	return errors.Join(errs...)
}

func (s *Storage) Reset() error {
	return s.ResetWithContext(context.Background())
}

// Close the storage
func (s *Storage) Close() error {
	return nil
}

// CheckBucket Check to see if bucket already exists
func (s *Storage) CheckBucket() error {
	return s.CheckBucketWithContext(context.Background())
}

// CheckBucketWithContext Check to see if bucket already exists, using the provided context
func (s *Storage) CheckBucketWithContext(ctx context.Context) error {
	exists, err := s.minio.BucketExists(ctx, s.cfg.Bucket)
	if err != nil {
		return err
	}
	if !exists {
		return errBucketNotFound
	}
	return nil
}

// CreateBucket Bucket not found so Make a new bucket
func (s *Storage) CreateBucket() error {
	return s.CreateBucketWithContext(context.Background())
}

// CreateBucketWithContext Bucket not found so Make a new bucket, using the provided context
func (s *Storage) CreateBucketWithContext(ctx context.Context) error {
	return s.minio.MakeBucket(ctx, s.cfg.Bucket, minio.MakeBucketOptions{Region: s.cfg.Region})
}

// RemoveBucket Bucket remove if bucket is empty
func (s *Storage) RemoveBucket() error {
	return s.minio.RemoveBucket(context.Background(), s.cfg.Bucket)
}

// Conn Return minio client
func (s *Storage) Conn() *minio.Client {
	return s.minio
}

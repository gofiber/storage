// Package firestore provides a Firestore storage driver for Fiber.
// It uses cloud.google.com/go/firestore v1.14.0 for Google Cloud Firestore operations.
//
// Key dependencies:
//   - cloud.google.com/go/firestore: Official Firestore Go SDK
//   - google.golang.org/api/option: Authentication options (ADC, service account)
//   - google.golang.org/grpc: gRPC communication and status codes
package firestore

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"cloud.google.com/go/firestore"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ErrClosed is returned by every operation attempted after Close; a borrowed client stays open, so the latch is the only signal.
var ErrClosed = errors.New("firestore: storage is closed")

// Reset holds at most twice resetChunk delete jobs before checking the older half.
const resetChunk = 1000

// Storage interface that is implemented by storage providers
type Storage struct {
	closed     atomic.Bool
	client     *firestore.Client
	collection string
	timeout    time.Duration
	ownsClient bool
	ctx        context.Context
	cancel     context.CancelFunc
}

// document represents the structure of a document in Firestore
type document struct {
	Key       string    `firestore:"k"`
	Value     []byte    `firestore:"v"`
	ExpiresAt time.Time `firestore:"exp_at,omitempty"`
}

const (
	// maxDocumentIDBytes is the longest document ID Firestore accepts.
	maxDocumentIDBytes = 1500
	// hashedIDPrefix marks a document ID derived from a key that cannot be one itself.
	hashedIDPrefix = "_fiber_sha256_"
	// encodedKeyPrefix marks a k field that holds a key in base64, as a string field cannot hold invalid UTF-8.
	encodedKeyPrefix = "_fiber_base64_"
)

// keyField returns what the k field of key's document holds: the key, or its base64 form if it is not valid UTF-8.
// Under a hashed ID it tells the key's document from one an earlier version stored there: that version used each
// key as its document's ID and stored it in k too, so such a document's k is the ID itself, which is never the
// field of the key that hashes to it.
func keyField(key string) string {
	if utf8.ValidString(key) {
		return key
	}
	return encodedKeyPrefix + base64.StdEncoding.EncodeToString([]byte(key))
}

// documentID returns the ID of the document that holds key. CollectionRef.Doc joins its argument
// onto the collection path, so a key with a slash would name a document in a subcollection, which
// Reset does not list, and Firestore refuses ".", "..", "__x__", more than 1500 bytes and invalid
// UTF-8. Such a key is stored under a hash of it instead. A key that starts with the hash's prefix
// is hashed too, so that no key can name the document of another.
func documentID(key string) string {
	reserved := len(key) >= 4 && strings.HasPrefix(key, "__") && strings.HasSuffix(key, "__")
	if len(key) <= maxDocumentIDBytes && utf8.ValidString(key) && !strings.Contains(key, "/") &&
		key != "." && key != ".." && !reserved && !strings.HasPrefix(key, hashedIDPrefix) {
		return key
	}
	sum := sha256.Sum256([]byte(key))
	return hashedIDPrefix + hex.EncodeToString(sum[:])
}

// New creates a new Firestore storage instance using context.Background() for initialization.
func New(config ...Config) *Storage {
	return NewWithContext(context.Background(), config...)
}

// NewWithContext creates a new Firestore storage instance, using ctx as the
// parent context for creating the client. The long-lived context the storage
// uses for its own operations is independent of ctx.
func NewWithContext(ctx context.Context, config ...Config) *Storage {
	cfg := configDefault(config...)

	initCtx, cancel := context.WithTimeout(ctx, cfg.RequestTimeout)
	defer cancel()

	var opts []option.ClientOption

	if cfg.Credentials != "" {
		//nolint:staticcheck // Needed to support raw service account JSON passed directly in config.
		opts = append(opts, option.WithCredentialsJSON([]byte(cfg.Credentials)))
	} else if cfg.CredentialsPath != "" {
		//nolint:staticcheck // Needed to support explicit credentials file path in existing public API.
		opts = append(opts, option.WithCredentialsFile(cfg.CredentialsPath))
	}

	client, err := firestore.NewClient(initCtx, cfg.ProjectID, opts...)
	if err != nil {
		panic(fmt.Sprintf("firestore: unable to create client: %v", err))
	}

	storageCtx, storageCancel := context.WithCancel(context.Background())

	storage := &Storage{
		client:     client,
		collection: cfg.Collection,
		timeout:    cfg.RequestTimeout,
		ownsClient: true,
		ctx:        storageCtx,
		cancel:     storageCancel,
	}

	if cfg.Reset {
		if err := storage.Reset(); err != nil {
			panic(fmt.Sprintf("firestore: unable to reset collection: %v", err))
		}
	}

	return storage
}

// Get value by key
func (s *Storage) Get(key string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), s.timeout)
	defer cancel()
	return s.GetWithContext(ctx, key)
}

// GetWithContext gets value by key with context
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}
	if len(key) <= 0 {
		return nil, nil
	}

	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.timeout)
		defer cancel()
	}

	id := documentID(key)
	doc, err := s.client.Collection(s.collection).Doc(id).Get(ctx)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, nil
		}
		return nil, err
	}

	var data document
	if err := doc.DataTo(&data); err != nil {
		return nil, err
	}
	// A document under a hashed ID may be one an earlier version stored for a key that spells that ID.
	if id != key && data.Key != keyField(key) {
		return nil, nil
	}

	if !data.ExpiresAt.IsZero() && time.Now().After(data.ExpiresAt) {
		// Copy the key: the delete outlives this call, and Fiber's pooled buffers may be reused once it returns.
		// doc.Ref still holds the caller's string as its ID, so the delete gets a reference of its own.
		key = strings.Clone(key)
		ref := s.client.Collection(s.collection).Doc(documentID(key))
		updateTime := doc.UpdateTime
		go func() {
			delCtx, cancel := context.WithTimeout(s.ctx, s.timeout)
			defer cancel()
			// Only the version read as expired: a Set that landed since must survive.
			if _, err := ref.Delete(delCtx, firestore.LastUpdateTime(updateTime)); err != nil {
				if code := status.Code(err); code == codes.FailedPrecondition || code == codes.NotFound {
					return
				}
				if err != context.Canceled && err != context.DeadlineExceeded {
					log.Printf("firestore: failed to delete expired document %s: %v", key, err)
				}
			}
		}()
		return nil, nil
	}

	return data.Value, nil
}

// Set key with value and expiration
func (s *Storage) Set(key string, val []byte, exp time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), s.timeout)
	defer cancel()
	return s.SetWithContext(ctx, key, val, exp)
}

// SetWithContext key with value and expiration with context
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	if s.closed.Load() {
		return ErrClosed
	}
	if len(key) <= 0 || len(val) <= 0 {
		return nil
	}

	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.timeout)
		defer cancel()
	}

	id := documentID(key)
	doc := document{
		Key:   keyField(key),
		Value: val,
	}

	if exp > 0 {
		doc.ExpiresAt = time.Now().Add(exp)
	}

	_, err := s.client.Collection(s.collection).Doc(id).Set(ctx, doc)
	return err
}

// Delete entry by key
func (s *Storage) Delete(key string) error {
	ctx, cancel := context.WithTimeout(context.Background(), s.timeout)
	defer cancel()
	return s.DeleteWithContext(ctx, key)
}

// DeleteWithContext deletes entry by key with context
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error {
	if s.closed.Load() {
		return ErrClosed
	}
	if len(key) <= 0 {
		return nil
	}

	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.timeout)
		defer cancel()
	}

	_, err := s.client.Collection(s.collection).Doc(documentID(key)).Delete(ctx)
	if err != nil && status.Code(err) == codes.NotFound {
		return nil
	}
	return err
}

// Reset all keys
func (s *Storage) Reset() error {
	ctx, cancel := context.WithTimeout(context.Background(), s.timeout)
	defer cancel()
	return s.ResetWithContext(ctx)
}

// ResetWithContext reset all keys with context
func (s *Storage) ResetWithContext(ctx context.Context) error {
	if s.closed.Load() {
		return ErrClosed
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.timeout)
		defer cancel()
	}

	bulkWriter := s.client.BulkWriter(ctx)
	defer bulkWriter.Flush()

	docs := s.client.Collection(s.collection).Documents(ctx)
	defer docs.Stop()

	var jobs []*firestore.BulkWriterJob
	// Results also waits for deletes BulkWriter re-queued after a retryable error, which Flush does not.
	waitFor := func(jobs []*firestore.BulkWriterJob) error {
		for _, job := range jobs {
			if _, err := job.Results(); err != nil {
				return fmt.Errorf("failed to delete documents: %w", err)
			}
		}
		return nil
	}
	for {
		doc, err := docs.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return fmt.Errorf("failed to iterate documents: %w", err)
		}

		job, err := bulkWriter.Delete(doc.Ref)
		if err != nil {
			return fmt.Errorf("failed to schedule delete for doc %s: %w", doc.Ref.ID, err)
		}
		jobs = append(jobs, job)
		// The newer half stays in flight while the older one is checked, so the writer never stalls.
		if len(jobs) == 2*resetChunk {
			if err := waitFor(jobs[:resetChunk]); err != nil {
				return err
			}
			jobs = append(jobs[:0], jobs[resetChunk:]...)
		}
	}

	bulkWriter.Flush()
	return waitFor(jobs)
}

// Close the storage, and the client unless it came from NewFromConnection.
// Safe to call more than once; only the first call closes and reports.
func (s *Storage) Close() error {
	// Idempotent: closing a Firestore client twice returns a gRPC "connection is closing"
	// error, so a second Close would report a failure that has not happened.
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	if s.cancel != nil {
		s.cancel()
	}
	if s.client == nil || !s.ownsClient {
		return nil
	}
	return s.client.Close()
}

// Return database client
func (s *Storage) Conn() *firestore.Client {
	return s.client
}

// NewFromConnection creates a new Storage instance from an existing Firestore client, which stays the
// caller's to close. Note: Close used to close that client and no longer does.
func NewFromConnection(client *firestore.Client, collection string) *Storage {
	if client == nil {
		panic("firestore: nil client")
	}

	if collection == "" {
		collection = ConfigDefault.Collection
	}

	storageCtx, storageCancel := context.WithCancel(context.Background())

	return &Storage{
		client:     client,
		collection: collection,
		timeout:    ConfigDefault.RequestTimeout,
		ctx:        storageCtx,
		cancel:     storageCancel,
	}
}

// LoadCredentialsFromFile loads credentials from a file and returns as JSON string.
// This is a utility function for consumers of this package who need to load credentials
// from a file path and pass them to the Config.Credentials field.
//
// Example:
//
//	credentials, err := firestore.LoadCredentialsFromFile("/path/to/service-account-key.json")
//	if err != nil {
//		log.Fatal(err)
//	}
//	store := firestore.New(firestore.Config{
//		ProjectID:   "my-gcp-project",
//		Credentials: credentials,
//	})
func LoadCredentialsFromFile(filepath string) (string, error) {
	content, err := os.ReadFile(filepath)
	if err != nil {
		return "", err
	}

	var data any
	if err := json.Unmarshal(content, &data); err != nil {
		return "", fmt.Errorf("invalid JSON in credentials file: %w", err)
	}

	return string(content), nil
}

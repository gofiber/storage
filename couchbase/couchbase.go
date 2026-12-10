package couchbase

import (
	"bytes"
	"context"
	"errors"
	"math"
	"sync/atomic"
	"time"

	"github.com/couchbase/gocb/v2"
)

// ErrClosed is returned by every operation attempted after Close.
var ErrClosed = errors.New("couchbase: storage is closed")

type Storage struct {
	cb     *gocb.Cluster
	bucket *gocb.Bucket
	ownsCb bool
	closed atomic.Bool
}

// transcoder is passed on every operation rather than left to the cluster: values here are raw bytes,
// and gocb's default JSONTranscoder rejects them, so a cluster the caller configured would fail on Set.
var transcoder gocb.Transcoder = gocb.NewLegacyTranscoder()

func New(config ...Config) *Storage {
	// Set default config
	cfg := configDefault(config...)

	cb, err := gocb.Connect(cfg.Host, gocb.ClusterOptions{
		Authenticator: gocb.PasswordAuthenticator{
			Username: cfg.Username,
			Password: cfg.Password,
		},
		TimeoutsConfig: gocb.TimeoutsConfig{
			ConnectTimeout: cfg.ConnectionTimeout,
			KVTimeout:      cfg.KVTimeout,
		},
		// Kept although operations pass their own transcoder: callers using Conn() rely on the
		// cluster this driver built handling raw bytes.
		Transcoder: transcoder,
	})
	if err != nil {
		panic(err)
	}

	_, err = cb.Ping(&gocb.PingOptions{
		Timeout: cfg.ConnectionTimeout,
	})

	if err != nil {
		panic(err)
	}

	b := cb.Bucket(cfg.Bucket)

	return &Storage{cb: cb, bucket: b, ownsCb: true}
}

// NewFromConnection builds a Storage on an existing cluster, which stays the caller's to close.
// Only the Bucket option is read; the connection settings come from the cluster.
func NewFromConnection(cluster *gocb.Cluster, config ...Config) *Storage {
	if cluster == nil {
		panic("couchbase: nil cluster")
	}

	cfg := configDefault(config...)

	return &Storage{cb: cluster, bucket: cluster.Bucket(cfg.Bucket)}
}

func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	if s.isClosed() {
		return nil, ErrClosed
	}
	out, err := s.bucket.DefaultCollection().Get(key, &gocb.GetOptions{
		Context:    ctx,
		Transcoder: transcoder,
	})
	if err != nil {
		if errors.Is(err, gocb.ErrDocumentNotFound) {
			return nil, nil
		}
		return nil, err
	}

	var value []byte
	if err := out.Content(&value); err != nil {
		return nil, err
	}

	return value, nil
}

func (s *Storage) Get(key string) ([]byte, error) {
	return s.GetWithContext(context.Background(), key)
}

func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	if s.isClosed() {
		return ErrClosed
	}
	// Copy the value: gocb queues the slice itself for the connection's writer and does not wait for it
	// when ctx ends or the KV timeout fires, while Fiber's pooled buffers may be reused once Set returns.
	if _, err := s.bucket.DefaultCollection().Upsert(key, bytes.Clone(val), &gocb.UpsertOptions{
		Context:    ctx,
		Expiry:     expiry(exp),
		Transcoder: transcoder,
	}); err != nil {
		return err
	}

	return nil
}

// expirySlack keeps a clamped deadline inside the 32 bit field when gocb reads the clock again after expiry did.
const expirySlack = time.Hour

// expiry converts exp to a duration gocb sends as meant: none at or below zero, whole seconds rounded up,
// and a deadline the protocol's 32 bit Unix stamp can hold.
func expiry(exp time.Duration) time.Duration {
	if exp <= 0 {
		return 0
	}

	secs := int64(exp / time.Second)
	if exp%time.Second != 0 {
		// Round up, since gocb truncates and would end the entry up to a second early.
		secs++
	}

	// gocb sends 30 days and more as uint32(now+exp), so a deadline past 2106 would wrap around into the past.
	latest := math.MaxUint32 - time.Now().Add(expirySlack).Unix()

	return time.Duration(min(secs, latest)) * time.Second
}

func (s *Storage) Set(key string, val []byte, exp time.Duration) error {
	return s.SetWithContext(context.Background(), key, val, exp)
}

func (s *Storage) DeleteWithContext(ctx context.Context, key string) error {
	if s.isClosed() {
		return ErrClosed
	}
	if _, err := s.bucket.DefaultCollection().Remove(key, &gocb.RemoveOptions{
		Context: ctx,
	}); err != nil && !errors.Is(err, gocb.ErrDocumentNotFound) {
		return err
	}
	return nil
}

func (s *Storage) Delete(key string) error {
	return s.DeleteWithContext(context.Background(), key)
}

func (s *Storage) ResetWithContext(ctx context.Context) error {
	if s.isClosed() {
		return ErrClosed
	}
	return s.cb.Buckets().FlushBucket(s.bucket.Name(), &gocb.FlushBucketOptions{
		Context: ctx,
	})
}

func (s *Storage) Reset() error {
	return s.ResetWithContext(context.Background())
}

// isClosed reports whether Close ran; a borrowed cluster stays open, so the latch is the only signal.
func (s *Storage) isClosed() bool {
	return s.closed.Load()
}

// Close the cluster unless it came from NewFromConnection. Safe to call more than once.
func (s *Storage) Close() error {
	// Idempotent: only the first Close tears anything down.
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}

	if !s.ownsCb {
		return nil
	}

	return s.cb.Close(nil)
}

func (s *Storage) Conn() *gocb.Cluster {
	return s.cb
}

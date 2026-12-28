package etcd

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/gofiber/utils/v2"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// ErrClosed is returned by every operation attempted after Close.
var ErrClosed = errors.New("etcd: storage is closed")

type Storage struct {
	db     *clientv3.Client
	ownsDB bool
	prefix string

	// defaultKV is the KV that came with a client New opened, nil for a client of the caller's.
	defaultKV clientv3.KV

	closed atomic.Bool
}

func New(config ...Config) *Storage {
	cfg := configDefault(config...)

	cli, err := clientv3.New(clientv3.Config{
		Endpoints:   cfg.Endpoints,
		DialTimeout: cfg.DialTimeout,
		Username:    cfg.Username,
		Password:    cfg.Password,
		TLS:         cfg.TLS,
	})
	if err != nil {
		panic(err)
	}

	store := &Storage{
		db:        cli,
		ownsDB:    true,
		prefix:    cfg.Prefix,
		defaultKV: cli.KV,
	}

	return store
}

// NewFromConnection builds a Storage on an existing client, which stays the caller's to close.
// Only the Prefix option is read.
func NewFromConnection(db *clientv3.Client, config ...Config) *Storage {
	if db == nil {
		panic("etcd: nil client")
	}

	return &Storage{
		db:     db,
		prefix: configDefault(config...).Prefix,
	}
}

func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	if s.isClosed() {
		return nil, ErrClosed
	}
	if len(key) <= 0 {
		return nil, nil
	}
	item, err := s.db.Get(ctx, s.prefix+key)
	if err != nil {
		return nil, err
	}

	if len(item.Kvs) <= 0 {
		return nil, nil
	}

	return item.Kvs[0].Value, nil
}

func (s *Storage) Get(key string) ([]byte, error) {
	return s.GetWithContext(context.Background(), key)
}

func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	if s.isClosed() {
		return ErrClosed
	}
	// Ain't Nobody Got Time For That
	if len(key) <= 0 || len(val) <= 0 {
		return nil
	}

	key = s.prefix + key

	// Not copied for the default KV, which copies the value into the request before it sends anything.
	// One of the caller's, on their own client or set through Conn, can keep it.
	var value string
	if s.db.KV == s.defaultKV {
		value = utils.UnsafeString(val)
	} else {
		value = string(val)
	}

	// Each Put asks for the previous entry, to revoke its lease. Reading only the key before the Put would spare the
	// transfer of the old value, but etcd 3.7 reports no lease for such a read, and the old one would be left behind.

	// An expiration of 0 never expires, so no lease: etcd would raise the TTL to its minimum and drop the key.
	if exp <= 0 {
		resp, err := s.db.Put(ctx, key, value, clientv3.WithPrevKV())
		if err != nil {
			return err
		}
		s.revoke(ctx, clientv3.LeaseID(resp.PrevKv.GetLease()))
		return nil
	}

	// Leases have a one-second granularity, so round up rather than letting etcd expire the key at once.
	lease, err := s.db.Grant(ctx, ttlSeconds(exp))
	if err != nil {
		return err
	}

	resp, err := s.db.Put(ctx, key, value, clientv3.WithLease(lease.ID), clientv3.WithPrevKV())
	if err != nil {
		// Revoked even after ctx ended rather than left on the server, unless the Put took effect after all.
		s.revokeUnlessHeld(context.WithoutCancel(ctx), key, lease.ID)
		return err
	}

	// The Put only detached the old entry from its lease, which would otherwise live on until its TTL. A Put the
	// client had to send twice reports the lease granted above as the old one: that lease holds the entry, so it stays.
	if prev := clientv3.LeaseID(resp.PrevKv.GetLease()); prev != lease.ID {
		s.revoke(ctx, prev)
	}
	return nil
}

// revokeTimeout bounds a revoke, so an unresponsive server cannot hang the caller.
const revokeTimeout = 5 * time.Second

// revokeUnlessHeld revokes the lease of a Put that returned an error, unless key is on it: a Put can take effect and
// still report an error, when its deadline passes after the commit for one, and revoking the lease would then
// delete the entry. If that cannot be told, the lease is left to expire with its TTL.
func (s *Storage) revokeUnlessHeld(ctx context.Context, key string, id clientv3.LeaseID) {
	ctx, cancel := context.WithTimeout(ctx, revokeTimeout)
	defer cancel()

	resp, err := s.db.Get(ctx, key)
	if err != nil || (len(resp.Kvs) > 0 && clientv3.LeaseID(resp.Kvs[0].Lease) == id) {
		return
	}
	_, _ = s.db.Revoke(ctx, id)
}

// revoke drops a lease left without a key, best effort. Leases granted here hold one key; a lease another
// writer attached to a key under the prefix takes its other keys with it.
func (s *Storage) revoke(ctx context.Context, id clientv3.LeaseID) {
	if id == clientv3.NoLease {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, revokeTimeout)
	defer cancel()
	_, _ = s.db.Revoke(ctx, id)
}

// ttlSeconds rounds exp up so an expiration shorter than a second never becomes zero.
func ttlSeconds(exp time.Duration) int64 {
	secs := int64(exp / time.Second)
	if exp%time.Second != 0 {
		secs++
	}
	return secs
}

func (s *Storage) Set(key string, val []byte, exp time.Duration) error {
	return s.SetWithContext(context.Background(), key, val, exp)
}

func (s *Storage) DeleteWithContext(ctx context.Context, key string) error {
	if s.isClosed() {
		return ErrClosed
	}
	if len(key) <= 0 {
		return nil
	}

	resp, err := s.db.Delete(ctx, s.prefix+key, clientv3.WithPrevKV())
	if err != nil {
		return err
	}

	for _, kv := range resp.PrevKvs {
		s.revoke(ctx, clientv3.LeaseID(kv.GetLease()))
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
	_, err := s.db.Delete(ctx, s.prefix, clientv3.WithPrefix())
	if err != nil {
		return err
	}

	return nil
}

func (s *Storage) Reset() error {
	return s.ResetWithContext(context.Background())
}

// isClosed reports whether Close ran; a borrowed client stays open, so the latch is the only signal.
func (s *Storage) isClosed() bool {
	return s.closed.Load()
}

// Close the client unless it came from NewFromConnection. Safe to call more than once; a failed close is reported once.
func (s *Storage) Close() error {
	// Idempotent: only the first Close tears anything down.
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}

	if !s.ownsDB {
		return nil
	}

	// Latched even on failure: the client's context is cancelled before this returns, so a retry cannot undo it.
	err := s.db.Close()
	return err
}

func (s *Storage) Conn() *clientv3.Client {
	return s.db
}

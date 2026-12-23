package mongodb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Storage interface that is implemented by storage providers
type Storage struct {
	db     *mongo.Database
	col    *mongo.Collection
	ownsDB bool
	items  *sync.Pool

	closeMu sync.Mutex
	closed  bool
}

type item struct {
	ObjectID   bson.ObjectID `json:"_id,omitempty" bson:"_id,omitempty"`
	Key        string        `json:"key" bson:"key"`
	Value      []byte        `json:"value" bson:"value"`
	Expiration time.Time     `json:"exp" bson:"exp,omitempty"`
}

// ErrClosed is returned after Close, rather than a driver error that says nothing about why.
var ErrClosed = errors.New("mongodb: storage is closed")

// closeTimeout bounds the cleanup disconnect performed when initialization fails.
const closeTimeout = 10 * time.Second

// initTimeout bounds an initialization step when the caller supplied no deadline.
const initTimeout = 20 * time.Second

// withDefaultTimeout bounds ctx at initTimeout unless it already has a deadline of the caller's choosing.
func withDefaultTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, initTimeout)
}

// New creates a new MongoDB storage using context.Background() for initialization.
func New(config ...Config) *Storage {
	return NewWithContext(context.Background(), config...)
}

// NewWithContext creates a new MongoDB storage, using ctx as the parent context
// for the initialization operations (ping, optional drop, index creation).
func NewWithContext(ctx context.Context, config ...Config) *Storage {
	// Set default config
	cfg := configDefault(config...)

	// Create data source name
	var dsn string

	// Check if user supplied connection string
	if cfg.ConnectionURI != "" {
		dsn = cfg.ConnectionURI
	} else {
		dsn = "mongodb://"
		if cfg.Username != "" {
			dsn += url.QueryEscape(cfg.Username)
		}
		if cfg.Password != "" {
			dsn += ":" + cfg.Password
		}
		if cfg.Username != "" || cfg.Password != "" {
			dsn += "@"
		}
		dsn += fmt.Sprintf("%s:%d", url.QueryEscape(cfg.Host), cfg.Port)
	}

	// Set mongo options
	opt := options.Client().ApplyURI(dsn)

	client, err := mongo.Connect(opt)
	if err != nil {
		panic(err)
	}

	pingCtx, pingCancel := withDefaultTimeout(ctx)
	defer pingCancel()

	if err = client.Ping(pingCtx, nil); err != nil {
		disconnectBounded(client)
		panic(err)
	}

	return newStorage(ctx, client, true, cfg)
}

// disconnectBounded releases client on a bounded context of its own: the caller's may be what failed.
func disconnectBounded(client *mongo.Client) {
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	_ = client.Disconnect(ctx)
}

// NewFromConnection creates a MongoDB storage on an existing client, which stays the caller's to disconnect.
func NewFromConnection(client *mongo.Client, config ...Config) *Storage {
	return NewFromConnectionWithContext(context.Background(), client, config...)
}

// NewFromConnectionWithContext creates a MongoDB storage on an existing client, using ctx as the parent
// context for the initialization operations (optional drop and index creation). Only the Database,
// Collection and Reset options are read; the connection settings come from the client.
func NewFromConnectionWithContext(ctx context.Context, client *mongo.Client, config ...Config) *Storage {
	if client == nil {
		panic("mongodb: nil client")
	}

	return newStorage(ctx, client, false, configDefault(config...))
}

// newStorage prepares the collection on client; client is disconnected only when this driver connected it.
func newStorage(ctx context.Context, client *mongo.Client, ownsDB bool, cfg Config) *Storage {
	closeOwned := func() {
		if ownsDB {
			disconnectBounded(client)
		}
	}

	// Get collection from database
	db := client.Database(cfg.Database)
	col := db.Collection(cfg.Collection)

	if cfg.Reset {
		dropCtx, dropCancel := withDefaultTimeout(ctx)
		if err := col.Drop(dropCtx); err != nil {
			dropCancel()
			closeOwned()
			panic(err)
		}
		dropCancel()
	}

	// Use a dedicated timeout for index creation so it is not starved by time
	// already spent on connect/ping above.
	indexCtx, indexCancel := withDefaultTimeout(ctx)
	defer indexCancel()

	// expired data may exist for some time beyond the 60 second period between runs of the background task.
	// more on https://docs.mongodb.com/manual/core/index-ttl/
	indexModel := mongo.IndexModel{
		Keys: bson.D{{
			Key:   "exp",
			Value: 1,
		}},
		// setting to 0
		// means that documents will remain in the collection
		// until they're explicitly deleted or the collection is dropped.
		Options: options.Index().SetExpireAfterSeconds(0),
	}

	if _, err := col.Indexes().CreateOne(indexCtx, indexModel); err != nil {
		closeOwned()
		panic(err)
	}

	// Create unique index for the "key" field
	keyIndexModel := mongo.IndexModel{
		Keys: bson.D{{
			Key:   "key",
			Value: 1,
		}},
		Options: options.Index().SetUnique(true),
	}

	if _, err := col.Indexes().CreateOne(indexCtx, keyIndexModel); err != nil {
		closeOwned()
		panic(err)
	}

	store := &Storage{
		db:     db,
		col:    col,
		ownsDB: ownsDB,
		items: &sync.Pool{
			New: func() any {
				return new(item)
			},
		},
	}
	return store
}

// GetWithContext gets value by key with context
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	if len(key) <= 0 {
		return nil, nil
	}
	if s.isClosed() {
		return nil, ErrClosed
	}

	res := s.col.FindOne(ctx, keyFilter(key))
	doc, err := res.Raw()
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, nil
		}
		return nil, err
	}

	val, expiration, ok := readDocument(doc)
	// A client of the caller's can have codecs of its own, which only the decoder uses.
	if !ok || !s.ownsDB {
		var it item
		if err := res.Decode(&it); err != nil {
			return nil, err
		}
		val, expiration = it.Value, it.Expiration
	}

	// Compare the deadline itself: truncating both sides to seconds dropped entries up to a second early.
	if !expiration.IsZero() && !time.Now().Before(expiration) {
		return nil, nil
	}

	// Copied so the result does not depend on how long the driver leaves the response alone.
	return cloneBytes(val), nil
}

// keyFilter matches the document of key.
func keyFilter(key string) bson.D {
	return bson.D{{Key: "key", Value: key}}
}

// readDocument returns the value and the expiration of a document as Set stores it, a binary value and a date
// or none, without decoding it. Any other document is left to the decoder, which also accepts field names in
// another case.
func readDocument(doc bson.Raw) (val []byte, expiration time.Time, ok bool) {
	for i := uint(0); ; i++ {
		field, err := doc.IndexErr(i)
		if err != nil {
			// Past the last field, unless the document is malformed.
			return val, expiration, val != nil && doc.Validate() == nil
		}
		// The name lies between the type and a NUL byte; field.Key would allocate a string for it.
		name, _, _ := bytes.Cut(field[1:], []byte{0})
		switch string(name) {
		case "_id", "key":
		case "value":
			var subtype byte
			if subtype, val, ok = field.Value().BinaryOK(); !ok || subtype != bson.TypeBinaryGeneric {
				return nil, time.Time{}, false
			}
		case "exp":
			millis, ok := field.Value().DateTimeOK()
			if !ok {
				return nil, time.Time{}, false
			}
			expiration = time.UnixMilli(millis)
		default:
			return nil, time.Time{}, false
		}
	}
}

// Get gets value by key
func (s *Storage) Get(key string) ([]byte, error) {
	return s.GetWithContext(context.Background(), key)
}

// SetWithContext sets key with value, replace if document exits with context
//
// document will be remove automatically if exp is set, based on MongoDB TTL Indexes
// Set key with value
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	// Ain't Nobody Got Time For That
	if len(key) <= 0 || len(val) <= 0 {
		return nil
	}

	if s.isClosed() {
		return ErrClosed
	}

	item := s.acquireItem()
	item.Key = key
	item.Value = val

	if exp > 0 {
		item.Expiration = time.Now().Add(exp).UTC()
	}
	_, err := s.col.ReplaceOne(ctx, keyFilter(key), item, options.Replace().SetUpsert(true))

	s.releaseItem(item)
	return err
}

// Set sets key with value, replace if document exits
//
// document will be remove automatically if exp is set, based on MongoDB TTL Indexes
// Set key with value
func (s *Storage) Set(key string, val []byte, exp time.Duration) error {
	return s.SetWithContext(context.Background(), key, val, exp)
}

// DeleteWithContext deletes document by key with context
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error {
	// Ain't Nobody Got Time For That
	if len(key) <= 0 {
		return nil
	}

	if s.isClosed() {
		return ErrClosed
	}

	_, err := s.col.DeleteOne(ctx, keyFilter(key))
	return err
}

// Delete deletes document by key
func (s *Storage) Delete(key string) error {
	return s.DeleteWithContext(context.Background(), key)
}

// ResetWithContext deletes all keys with context
func (s *Storage) ResetWithContext(ctx context.Context) error {
	if s.isClosed() {
		return ErrClosed
	}

	// Not Drop: that also removes the TTL and unique key indexes, which only New creates.
	_, err := s.col.DeleteMany(ctx, bson.D{})
	return err
}

// Reset deletes all keys
func (s *Storage) Reset() error {
	return s.ResetWithContext(context.Background())
}

func (s *Storage) isClosed() bool {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()

	return s.closed
}

// Close disconnects the client unless it came from NewFromConnection. Safe to call more than once, and a failed disconnect is reported so it can be retried.
func (s *Storage) Close() error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()

	if s.closed {
		return nil
	}

	if !s.ownsDB {
		s.closed = true
		return nil
	}

	// Bounded because Close takes no context; a timeout is transient, so it is reported without latching.
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()

	if err := s.db.Client().Disconnect(ctx); err != nil {
		// An already-disconnected client is closed, which is what this call was for.
		if !errors.Is(err, mongo.ErrClientDisconnected) {
			return err
		}
	}

	s.closed = true
	return nil
}

// Acquire item from pool
func (s *Storage) acquireItem() *item {
	return s.items.Get().(*item)
}

// Release item from pool
func (s *Storage) releaseItem(item *item) {
	if item != nil {
		// Nothing of this document may reach the next Set, nor its value stay reachable from the pool.
		item.ObjectID = bson.ObjectID{}
		item.Key = ""
		item.Value = nil
		item.Expiration = time.Time{}

		s.items.Put(item)
	}
}

// Return database client
func (s *Storage) Conn() *mongo.Database {
	return s.db
}

// cloneBytes returns a copy of b sized exactly to it. bytes.Clone appends to an
// empty slice, so growslice rounds the capacity up to the next size class.
func cloneBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	c := make([]byte, len(b))
	copy(c, b)
	return c
}

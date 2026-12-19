package compression

import (
	"context"
	"time"
)

// Storage is the method set of fiber.Storage, which every driver in this repository implements. New takes any of
// them, and what it returns can be given to Fiber's middleware.
type Storage interface {
	GetWithContext(ctx context.Context, key string) ([]byte, error)
	Get(key string) ([]byte, error)
	SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error
	Set(key string, val []byte, exp time.Duration) error
	DeleteWithContext(ctx context.Context, key string) error
	Delete(key string) error
	ResetWithContext(ctx context.Context) error
	Reset() error
	Close() error
}

// counters is fiber.IncrementStorage, the optional capability the limiter's AtomicFixedWindow looks for.
type counters interface {
	IncrementWithContext(ctx context.Context, key string, delta int64, exp time.Duration) (int64, time.Duration, error)
}

// wrapper compresses the values of the store it wraps.
type wrapper struct {
	store Storage
	codec codec
}

// counterWrapper is a wrapper whose store has atomic counters, which it passes through.
type counterWrapper struct {
	*wrapper
	counters counters
}

// New wraps store so that values of at least Config.MinSize bytes are compressed when that makes them smaller, and
// decompressed when read. Every other value is stored as it is, so values written without the wrapper stay readable.
// A value is read with the algorithm it was written with, whatever the Config. New panics on a nil store and on an
// unknown Algorithm; an unknown Level falls back to LevelDefault.
//
// The result has IncrementWithContext, unchanged, exactly when store has it. Close closes store. Conn and Keys stay
// on store, where values appear as stored: compressed.
func New(store Storage, config ...Config) Storage {
	if store == nil {
		panic("compression: nil store")
	}
	c, err := newCodec(configDefault(config...))
	if err != nil {
		panic(err)
	}
	w := &wrapper{store: store, codec: c}
	if cs, ok := store.(counters); ok {
		return &counterWrapper{wrapper: w, counters: cs}
	}
	return w
}

// GetWithContext gets the value for the given key with a context, decompressed.
// `nil, nil` is returned when the key does not exist
func (w *wrapper) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	return w.decoded(w.store.GetWithContext(ctx, key))
}

// Get gets the value for the given key, decompressed.
// `nil, nil` is returned when the key does not exist
func (w *wrapper) Get(key string) ([]byte, error) {
	return w.decoded(w.store.Get(key))
}

// SetWithContext stores the given value for the given key with a context, compressed when it is at least
// Config.MinSize bytes and compression makes it smaller.
func (w *wrapper) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	// A context that is already done gets its error before any compression work.
	if err := ctx.Err(); err != nil {
		return err
	}
	return w.store.SetWithContext(ctx, key, w.encode(key, val), exp)
}

// Set stores the given value for the given key, compressed when it is at least Config.MinSize bytes and compression
// makes it smaller.
func (w *wrapper) Set(key string, val []byte, exp time.Duration) error {
	return w.store.Set(key, w.encode(key, val), exp)
}

// DeleteWithContext deletes the value for the given key with a context.
func (w *wrapper) DeleteWithContext(ctx context.Context, key string) error {
	return w.store.DeleteWithContext(ctx, key)
}

// Delete deletes the value for the given key.
func (w *wrapper) Delete(key string) error {
	return w.store.Delete(key)
}

// ResetWithContext resets the wrapped store with a context.
func (w *wrapper) ResetWithContext(ctx context.Context) error {
	return w.store.ResetWithContext(ctx)
}

// Reset resets the wrapped store.
func (w *wrapper) Reset() error {
	return w.store.Reset()
}

// Close closes the wrapped store.
func (w *wrapper) Close() error {
	return w.store.Close()
}

// IncrementWithContext passes the call to the wrapped store unchanged: counters are never compressed.
func (w *counterWrapper) IncrementWithContext(ctx context.Context, key string, delta int64, exp time.Duration) (int64, time.Duration, error) {
	return w.counters.IncrementWithContext(ctx, key, delta, exp)
}

// encode returns what to store for val. An empty key or value is passed on as it is, for the store to ignore.
func (w *wrapper) encode(key string, val []byte) []byte {
	if key == "" || len(val) == 0 {
		return val
	}
	return w.codec.encode(val)
}

// decoded decompresses what the wrapped store's Get returned, up to MaxSize.
func (w *wrapper) decoded(val []byte, err error) ([]byte, error) {
	if err != nil || val == nil {
		return val, err
	}
	return decode(val, w.codec.maxSize)
}

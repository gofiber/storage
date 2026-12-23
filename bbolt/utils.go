package bbolt

import (
	"encoding/binary"
	"errors"
	"time"

	"github.com/gofiber/utils/v2"
	"go.etcd.io/bbolt"
	berrors "go.etcd.io/bbolt/errors"
)

// An entry is stored as entryMagic, its deadline in Unix milliseconds as a big-endian uint64, 0 meaning none, and
// the value. Up to v2.2.10 it was the bare value, which is still read and never expires.
const (
	entryMagic     = "\x00FS\x01"
	entryHeaderLen = len(entryMagic) + 8
)

func encodeEntry(value []byte, exp time.Duration) []byte {
	var deadline uint64
	if exp > 0 {
		// Rounded up, so an entry never expires early.
		deadline = uint64(time.Now().Add(exp).Add(time.Millisecond - 1).UnixMilli())
	}

	entry := make([]byte, 0, entryHeaderLen+len(value))
	entry = append(entry, entryMagic...)
	entry = binary.BigEndian.AppendUint64(entry, deadline)
	return append(entry, value...)
}

// decodeEntry returns the value inside entry, without copying it, and whether its deadline has passed.
func decodeEntry(entry []byte, now time.Time) (value []byte, expired bool) {
	if len(entry) < entryHeaderLen || string(entry[:len(entryMagic)]) != entryMagic {
		return entry, false
	}

	deadline := binary.BigEndian.Uint64(entry[len(entryMagic):])
	return entry[entryHeaderLen:], deadline != 0 && uint64(now.UnixMilli()) >= deadline
}

func createBucket(cfg Config, conn *bbolt.DB) error {
	return conn.Update(func(tx *bbolt.Tx) error {
		_, err := tx.CreateBucketIfNotExists(utils.UnsafeBytes(cfg.Bucket))

		return err
	})
}

func removeBucket(cfg Config, conn *bbolt.DB) error {
	return conn.Update(func(tx *bbolt.Tx) error {
		err := tx.DeleteBucket(utils.UnsafeBytes(cfg.Bucket))
		if errors.Is(err, berrors.ErrBucketNotFound) {
			return nil
		}

		return err
	})
}

// checkBucket reports whether the bucket exists, for a read-only database where it cannot be created.
func checkBucket(cfg Config, conn *bbolt.DB) error {
	return conn.View(func(tx *bbolt.Tx) error {
		if tx.Bucket(utils.UnsafeBytes(cfg.Bucket)) == nil {
			return ErrBucketNotFound
		}
		return nil
	})
}

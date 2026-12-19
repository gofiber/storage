package compression

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
)

const (
	// magic starts every value this package changed. 0xC1 never starts valid UTF-8 or MessagePack, so text, JSON,
	// counters and msgp-encoded entries never begin with it, and Fiber's stamped cache bodies begin with 0x00.
	magic = "\xc1GFZ"

	// escaped is the id byte of a raw value that itself begins with magic: magic, this byte, then the value.
	escaped = 0

	// maxValueSize is the format's limit: the largest MaxSize, and the largest length a valid header claims.
	maxValueSize = 512 << 20
)

// ErrCorrupt is returned for a stored value that carries this package's header but cannot be decoded.
var ErrCorrupt = errors.New("compression: corrupt value")

// ErrTooLarge is returned for a compressed value that claims more than the reader's MaxSize. It is not damaged: it was
// written by an instance with a larger MaxSize.
var ErrTooLarge = errors.New("compression: value is larger than MaxSize")

// codec turns values into the bytes the wrapped store keeps.
type codec struct {
	compress  compressFunc
	algorithm Algorithm
	minSize   int
	maxSize   int
	disabled  bool
}

// newCodec builds the codec for a config as New was given it. configDefault fills in its defaults and keeps its
// level and sizes within range, so the only setting left to refuse is an unknown algorithm.
func newCodec(config ...Config) (codec, error) {
	cfg := configDefault(config...)
	im, ok := implFor(cfg.Algorithm)
	if !ok {
		return codec{}, fmt.Errorf("compression: unknown algorithm %d", cfg.Algorithm)
	}
	c := codec{
		algorithm: cfg.Algorithm,
		minSize:   cfg.MinSize,
		maxSize:   cfg.MaxSize,
		disabled:  cfg.Level == LevelDisabled,
	}
	// A disabled codec only stores values as they are, so it builds no compressor.
	if c.disabled {
		return c, nil
	}
	compress, err := im.newCompressor(cfg.Level)
	if err != nil {
		return codec{}, fmt.Errorf("compression: %s: %w", cfg.Algorithm, err)
	}
	c.compress = compress
	return c, nil
}

// encode returns the bytes to store for val, which is not empty: val compressed behind a header when that makes it
// smaller, and val as it is otherwise.
func (c codec) encode(val []byte) []byte {
	if c.disabled || len(val) < c.minSize || len(val) > c.maxSize || isInteger(val) {
		return raw(val)
	}
	dst := make([]byte, 0, len(magic)+1+binary.MaxVarintLen64+len(val))
	dst = append(dst, magic...)
	dst = append(dst, byte(c.algorithm))
	dst = binary.AppendUvarint(dst, uint64(len(val)))
	out, err := c.compress(dst, val)
	// A value that does not shrink, such as an already-compressed body, is kept as it is.
	if err != nil || len(out) >= len(val) {
		return raw(val)
	}
	// Copied to its own size: out has room for the original, which a store that keeps the slice would hold on to.
	exact := make([]byte, len(out))
	copy(exact, out)
	return exact
}

// isInteger reports whether val is a decimal int64 as strconv.ParseInt reads it, with any number of leading zeros.
// Such a value is never compressed, so a store's IncrementWithContext can still read it.
func isInteger(val []byte) bool {
	digits := val
	if len(digits) > 0 && (digits[0] == '+' || digits[0] == '-') {
		digits = digits[1:]
	}
	if len(digits) == 0 {
		return false
	}
	// Leading zeros change nothing; an int64 has at most 19 significant digits, and a sign only comes first.
	significant := bytes.TrimLeft(digits, "0")
	if len(significant) == 0 {
		return true
	}
	if len(significant) > 19 || significant[0] < '1' || significant[0] > '9' {
		return false
	}
	_, err := strconv.ParseInt(string(val[:len(val)-len(digits)])+string(significant), 10, 64)
	return err == nil
}

// raw returns val as it is stored uncompressed: unchanged, unless it begins with magic and so would be misread.
func raw(val []byte) []byte {
	if !hasMagic(val) {
		return val
	}
	out := make([]byte, 0, len(magic)+1+len(val))
	out = append(out, magic...)
	out = append(out, escaped)
	return append(out, val...)
}

// hasMagic reports whether b begins with magic, without allocating.
func hasMagic(b []byte) bool {
	return len(b) >= len(magic) && string(b[:len(magic)]) == magic
}

// decode returns the value behind stored bytes, whichever algorithm wrote them. A value without the header is
// returned as it is. The codec's maxSize bounds the decoded size.
func (c codec) decode(stored []byte) ([]byte, error) {
	if !hasMagic(stored) {
		return stored, nil
	}
	if len(stored) == len(magic) {
		return nil, fmt.Errorf("%w: header ends after the magic bytes", ErrCorrupt)
	}
	id, rest := stored[len(magic)], stored[len(magic)+1:]
	if id == escaped {
		return rest, nil
	}
	a := Algorithm(id)
	im, ok := implFor(a)
	if !ok {
		return nil, fmt.Errorf("%w: unknown algorithm %d", ErrCorrupt, id)
	}
	size, n := binary.Uvarint(rest)
	if n <= 0 {
		return nil, fmt.Errorf("%w: %s: unreadable length", ErrCorrupt, a)
	}
	payload := rest[n:]
	// All checked before anything is allocated, so no length can make decode allocate more than maxSize. A length no
	// valid value has is corruption; one over maxSize is a value written with a larger MaxSize.
	if size > maxValueSize {
		return nil, fmt.Errorf("%w: %s: length %d is over the format's limit of %d", ErrCorrupt, a, size, maxValueSize)
	}
	if size > im.maxRatio*uint64(len(payload)) {
		return nil, fmt.Errorf("%w: %s: length %d is more than a %d-byte payload can hold", ErrCorrupt, a, size, len(payload))
	}
	if size > uint64(c.maxSize) {
		return nil, fmt.Errorf("%w: %s: %d bytes, and MaxSize is %d", ErrTooLarge, a, size, c.maxSize)
	}
	val, err := im.decompress(payload, int(size))
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrCorrupt, a, err)
	}
	return val, nil
}

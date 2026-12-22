package nats

import (
	"bytes"
	"encoding/gob"
	"fmt"
	"math/bits"
	"time"
)

// entry is what a stored value holds. It is stored as a gob stream, which is written and read here without
// encoding/gob: a gob Encoder or Decoder is made for long streams, and setting one up for a single entry
// costs far more than the entry.
type entry struct {
	Data   []byte
	Expiry int64
}

func init() {
	gob.Register(entry{})
}

// gobPrefix opens the gob stream of an entry: the message describing the type, which numbers it 64, the first
// number gob gives out. The message holding the entry follows. A program that used gob for another type first
// numbers the entry differently; its streams, like any other gob stream, are left to gob to decode.
const gobPrefix = "\x26\x7f\x03\x01\x01\x05entry\x01\xff\x80\x00\x01\x02\x01\x04Data\x01\x0a\x00\x01\x06Expiry\x01\x04\x00\x00\x00"

// gobTypeID opens the message holding an entry.
const gobTypeID = "\xff\x80"

// maxGobUint is the longest encoding of an unsigned number: its length and 8 bytes.
const maxGobUint = 9

// appendGobUint appends x the way gob encodes unsigned numbers: one byte below 128, otherwise the negated
// count of the bytes needed and the bytes, most significant first.
func appendGobUint(dst []byte, x uint64) []byte {
	if x < 128 {
		return append(dst, byte(x))
	}
	n := gobUintBytes(x)
	dst = append(dst, byte(-n))
	for i := n - 1; i >= 0; i-- {
		dst = append(dst, byte(x>>(8*i)))
	}
	return dst
}

// gobUintBytes returns how many bytes x needs.
func gobUintBytes(x uint64) int {
	return (bits.Len64(x) + 7) / 8
}

// gobUintLen returns the length of what appendGobUint appends for x.
func gobUintLen(x uint64) int {
	if x < 128 {
		return 1
	}
	return 1 + gobUintBytes(x)
}

// readGobUint reads a number written by appendGobUint and returns what follows it.
func readGobUint(b []byte) (x uint64, rest []byte, ok bool) {
	if len(b) == 0 {
		return 0, nil, false
	}
	if b[0] < 128 {
		return uint64(b[0]), b[1:], true
	}
	n := -int(int8(b[0]))
	if n > 8 || len(b) <= n {
		return 0, nil, false
	}
	for _, c := range b[1 : 1+n] {
		x = x<<8 | uint64(c)
	}
	return x, b[1+n:], true
}

// encodeEntry returns the gob stream of an entry with data, which is not empty, and an expiry that is not negative.
func encodeEntry(data []byte, expiry int64) []byte {
	// Each field is preceded by its distance from the last one, gob leaves out a zero, and a 0 ends the struct.
	size := len(gobTypeID) + 1 + gobUintLen(uint64(len(data))) + len(data) + 1
	// gob keeps the sign of a signed number in the lowest bit.
	exp := uint64(expiry) << 1
	if exp != 0 {
		size += 1 + gobUintLen(exp)
	}

	b := make([]byte, 0, len(gobPrefix)+maxGobUint+size)
	b = append(b, gobPrefix...)
	b = appendGobUint(b, uint64(size))
	b = append(b, gobTypeID...)
	b = append(b, 1)
	b = appendGobUint(b, uint64(len(data)))
	b = append(b, data...)
	if exp != 0 {
		b = append(b, 1)
		b = appendGobUint(b, exp)
	}
	return append(b, 0)
}

// parseEntry reads a stream laid out as encodeEntry writes it, and reports whether value is one.
// The data returned is part of value.
func parseEntry(value []byte) (e entry, ok bool) {
	b, ok := bytes.CutPrefix(value, []byte(gobPrefix))
	if !ok {
		return entry{}, false
	}
	size, b, ok := readGobUint(b)
	if !ok || size != uint64(len(b)) {
		return entry{}, false
	}
	b, ok = bytes.CutPrefix(b, []byte(gobTypeID+"\x01"))
	if !ok {
		return entry{}, false
	}
	n, b, ok := readGobUint(b)
	if !ok || n >= uint64(len(b)) {
		return entry{}, false
	}
	e.Data, b = b[:n:n], b[n:]
	if b[0] == 1 {
		var exp uint64
		exp, b, ok = readGobUint(b[1:])
		if !ok || exp&1 != 0 {
			return entry{}, false
		}
		e.Expiry = int64(exp >> 1)
	}
	return e, len(b) == 1 && b[0] == 0
}

// decodeEntry decodes a stored value and reports whether it has expired. The data returned may be part of value.
func decodeEntry(value []byte) (data []byte, expired bool, err error) {
	e, ok := parseEntry(value)
	if !ok {
		e = entry{}
		if err := gob.NewDecoder(bytes.NewReader(value)).Decode(&e); err != nil {
			// A value this driver cannot decode is a real failure; reporting it as an expiry deleted the data.
			return nil, false, fmt.Errorf("decode: %w", err)
		}
	}

	// Expiry == 0 means the entry never expires (see SetWithContext).
	return e.Data, e.Expiry != 0 && e.Expiry <= time.Now().Unix(), nil
}

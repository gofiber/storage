package compression

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/klauspost/compress/zlib"
)

// zlibImpl is the Zlib implementation.
var zlibImpl = impl{
	name:          "zlib",
	newCompressor: zlibCompressor,
	decompress:    zlibDecompress,
	// Deflate's limit.
	maxRatio: 1032,
}

// zlibLevels maps each Level to a zlib level.
var zlibLevels = [...]int{
	LevelDefault:         6,
	LevelBestSpeed:       1,
	LevelBestCompression: 9,
	LevelBetter:          8,
}

// zlibWriters keeps the writers of each level, so the deflate state is not allocated anew for every value.
var zlibWriters [len(zlibLevels)]sync.Pool

// zlibReaders keeps readers, which are reset onto each payload.
var zlibReaders sync.Pool

// zlibWriter is a pooled zlib writer and the slice it appends to.
type zlibWriter struct {
	zw  *zlib.Writer
	out appendWriter
}

// appendWriter appends what is written to it to a slice.
type appendWriter struct{ b []byte }

func (w *appendWriter) Write(p []byte) (int, error) {
	w.b = append(w.b, p...)
	return len(p), nil
}

func zlibCompressor(l Level) (compressFunc, error) {
	level, pool := zlibLevels[l], &zlibWriters[l]
	return func(dst, src []byte) ([]byte, error) {
		w, _ := pool.Get().(*zlibWriter)
		if w == nil {
			w = new(zlibWriter)
			zw, err := zlib.NewWriterLevel(&w.out, level)
			if err != nil {
				return nil, err
			}
			w.zw = zw
		} else {
			w.zw.Reset(&w.out)
		}
		w.out.b = dst
		_, err := w.zw.Write(src)
		if err == nil {
			err = w.zw.Close()
		}
		// The pooled writer must not keep the value alive.
		out := w.out.b
		w.out.b = nil
		if err != nil {
			return nil, err
		}
		pool.Put(w)
		return out, nil
	}, nil
}

func zlibDecompress(src []byte, size int) ([]byte, error) {
	br := bytes.NewReader(src)
	zr, _ := zlibReaders.Get().(io.ReadCloser)
	if zr == nil {
		var err error
		if zr, err = zlib.NewReader(br); err != nil {
			return nil, err
		}
	} else if err := zr.(zlib.Resetter).Reset(br, nil); err != nil {
		return nil, err
	}
	out := make([]byte, size)
	_, err := io.ReadFull(zr, out)
	if err == nil {
		err = zlibEnd(zr, br)
	}
	// The pooled reader keeps br, so br lets go of the payload first. A reader is reset before every use, so one that
	// met corrupt data goes back too.
	br.Reset(nil)
	zlibReaders.Put(zr)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// zlibEnd checks that the stream ends where the value does: the reader reports EOF, which also checks the Adler-32,
// and nothing follows the stream.
func zlibEnd(zr io.Reader, br *bytes.Reader) error {
	var next [1]byte
	n, err := zr.Read(next[:])
	switch {
	case n != 0:
		return errors.New("the stream holds more than the header's length")
	case err == nil:
		return errors.New("the stream does not end at the header's length")
	case !errors.Is(err, io.EOF):
		return err
	case br.Len() != 0:
		return fmt.Errorf("%d bytes follow the stream", br.Len())
	}
	return nil
}

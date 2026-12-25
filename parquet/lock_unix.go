//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package parquet

import (
	"os"

	"golang.org/x/sys/unix"
)

func tryLock(f *os.File) error {
	err := flock(f, unix.LOCK_EX|unix.LOCK_NB)
	if err == unix.EWOULDBLOCK {
		return errInUse
	}
	return err
}

func unlock(f *os.File) error {
	return flock(f, unix.LOCK_UN)
}

// flock tries again when it is interrupted. On a network file system the signals
// that the Go runtime sends to itself can do that.
func flock(f *os.File, how int) error {
	for {
		if err := unix.Flock(int(f.Fd()), how); err != unix.EINTR {
			return err
		}
	}
}

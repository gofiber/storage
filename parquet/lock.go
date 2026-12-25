package parquet

import (
	"errors"
	"fmt"
	"os"
)

var errInUse = errors.New("in use by another storage")

// lockFile locks the file at path and creates it if it is missing. The system
// drops the lock when the process ends, however it does.
func lockFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("parquet: %w", err)
	}
	if err := tryLock(f); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("parquet: lock %s: %w", path, err)
	}
	return f, nil
}

// unlockFile gives the lock back. Closing the file is not enough: a process that
// the app is just starting has a copy of it for a moment, which keeps the lock.
func unlockFile(f *os.File) error {
	if err := errors.Join(unlock(f), f.Close()); err != nil {
		return fmt.Errorf("parquet: unlock %s: %w", f.Name(), err)
	}
	return nil
}

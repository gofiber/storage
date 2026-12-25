package parquet

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"runtime"
	"syscall"
)

// disk is how the driver changes files. Tests replace it to make a step fail or
// to look at the folder ahead of one.
type disk interface {
	create(path string) (diskFile, error) // mode 0600, empty; takes the place of a file that is there
	rename(from, to string) error
	remove(path string) error   // no error when there is nothing to remove
	syncFile(path string) error // no error when there is no such file
	syncDir(dir string) error   // does nothing where folders cannot be synced, such as on Windows
}

type diskFile interface {
	io.Writer
	io.ReaderAt
	Sync() error
	Chmod(mode os.FileMode) error
	Close() error
}

type osDisk struct{}

// create does not truncate a file that is there, because that would keep its
// permissions, and who has it open could read on.
func (d osDisk) create(path string) (diskFile, error) {
	if err := d.remove(path); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	return f, nil
}

func (osDisk) rename(from, to string) error {
	return os.Rename(from, to)
}

func (osDisk) remove(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// syncFile opens the file for writing, because Windows syncs no other.
func (osDisk) syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func (osDisk) syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = f.Sync()
	// Some file systems, mostly network ones, cannot sync a folder and say so. If
	// that were an error, the driver could not even start there.
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, errors.ErrUnsupported) {
		err = nil
	}
	return errors.Join(err, f.Close())
}

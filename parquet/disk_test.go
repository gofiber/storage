package parquet

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// testDisk is the real disk with a hook ahead of every step. A step whose hook fails is not done. A write is done in
// two halves with the hook ahead of each, so that one which fails is cut short, as on a full disk.
type testDisk struct {
	osDisk
	before func(op, name string) error        // op: create, write, sync, chmod, close, rename, remove, syncfile, syncdir
	mangle func(name string, p []byte) []byte // changes what is written; nil for never
}

type testFile struct {
	diskFile
	disk testDisk
	name string
}

// step runs do unless the hook objects.
func (d testDisk) step(op, path string, do func() error) error {
	if err := d.before(op, filepath.Base(path)); err != nil {
		return err
	}
	return do()
}

func (d testDisk) create(path string) (f diskFile, err error) {
	err = d.step("create", path, func() (err error) { f, err = d.osDisk.create(path); return err })
	return testFile{f, d, path}, err
}

func (d testDisk) rename(from, to string) error {
	return d.step("rename", from, func() error { return d.osDisk.rename(from, to) })
}

func (d testDisk) remove(path string) error {
	return d.step("remove", path, func() error { return d.osDisk.remove(path) })
}

func (d testDisk) syncFile(path string) error {
	return d.step("syncfile", path, func() error { return d.osDisk.syncFile(path) })
}

func (d testDisk) syncDir(dir string) error {
	return d.step("syncdir", dir, func() error { return d.osDisk.syncDir(dir) })
}

func (f testFile) Sync() error { return f.disk.step("sync", f.name, f.diskFile.Sync) }

func (f testFile) Chmod(mode os.FileMode) error {
	return f.disk.step("chmod", f.name, func() error { return f.diskFile.Chmod(mode) })
}

// Close always closes the file, so that a test which makes it fail does not leave it open.
func (f testFile) Close() error {
	err := f.disk.before("close", filepath.Base(f.name))
	if closeErr := f.diskFile.Close(); err == nil {
		err = closeErr
	}
	return err
}

func (f testFile) Write(p []byte) (n int, err error) {
	if f.disk.mangle != nil {
		p = f.disk.mangle(filepath.Base(f.name), p)
	}
	for _, half := range [][]byte{p[:len(p)/2], p[len(p)/2:]} {
		m := 0
		err = f.disk.step("write", f.name, func() (err error) { m, err = f.diskFile.Write(half); return err })
		if n += m; err != nil {
			return n, err
		}
	}
	return n, nil
}

func Test_Parquet_OSDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x")
	require.NoError(t, osDisk{}.remove(path), "there is nothing to remove")

	require.NoError(t, os.WriteFile(path, []byte("what a killed process left"), 0o600))
	require.NoError(t, os.Chmod(path, 0o644))
	f, err := osDisk{}.create(path)
	require.NoError(t, err)
	if runtime.GOOS != "windows" { // which has no such permissions
		st, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), st.Mode().Perm(), "whatever the old one had")
	}
	_, err = f.Write([]byte("new"))
	require.NoError(t, err)
	require.NoError(t, f.Close())
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "new", string(content))

	require.NoError(t, osDisk{}.syncFile(path))
	require.Error(t, osDisk{}.syncFile(filepath.Dir(path)), "a folder cannot be opened like that")
	require.NoError(t, osDisk{}.syncDir(filepath.Dir(path)))
	if runtime.GOOS == "linux" {
		require.NoError(t, osDisk{}.syncDir("/proc"), "a file system that cannot sync a folder")
	}
	require.NoError(t, osDisk{}.remove(path))
	require.NoFileExists(t, path)
	require.NoError(t, osDisk{}.syncFile(path), "there is nothing to sync")
	if runtime.GOOS != "windows" {
		require.ErrorIs(t, osDisk{}.syncDir(path), fs.ErrNotExist, "any other failure is an error")
	}
}

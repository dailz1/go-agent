package fileversion

import (
	"io"
	"os"
)

// file is one open handle in the storage core's seam. Every byte the store
// reads or writes flows through it, so tests can sit between the store and
// the disk.
type file interface {
	io.Reader
	io.WriterAt
	io.ReaderAt
	Sync() error
	Stat() (os.FileInfo, error)
	Truncate(size int64) error
	Close() error
}

// fsys is the storage core's only window onto the filesystem. The
// production implementation wraps os directly; tests replace it with the
// power-loss model. Methods mirror their os counterparts one to one; Sync
// on a directory handle makes that directory's entries durable.
type fsys interface {
	OpenFile(name string, flag int, perm os.FileMode) (file, error)
	Mkdir(name string, perm os.FileMode) error
	Remove(name string) error
	Link(oldname, newname string) error
	Rename(oldname, newname string) error
	Stat(name string) (os.FileInfo, error)
	Lstat(name string) (os.FileInfo, error)
	ReadDir(name string) ([]os.DirEntry, error)
	OpenDir(name string) (file, error)
	// Fallocate reserves backing space for [off, off+length) without
	// changing the file's apparent size (FALLOC_FL_KEEP_SIZE semantics).
	Fallocate(f file, off, length int64) error
}

// osFS is the production fsys: a thin, stateless wrapper around os.
type osFS struct{}

func (osFS) OpenFile(name string, flag int, perm os.FileMode) (file, error) {
	return os.OpenFile(name, flag, perm)
}

func (osFS) Mkdir(name string, perm os.FileMode) error {
	return os.Mkdir(name, perm)
}

func (osFS) Remove(name string) error {
	return os.Remove(name)
}

func (osFS) Link(oldname, newname string) error {
	return os.Link(oldname, newname)
}

func (osFS) Rename(oldname, newname string) error {
	return os.Rename(oldname, newname)
}

func (osFS) Stat(name string) (os.FileInfo, error) {
	return os.Stat(name)
}

func (osFS) Lstat(name string) (os.FileInfo, error) { return os.Lstat(name) }

func (osFS) ReadDir(name string) ([]os.DirEntry, error) {
	return os.ReadDir(name)
}

// OpenDir opens a directory handle whose Sync runs fsync on the directory.
func (osFS) OpenDir(name string) (file, error) {
	return os.Open(name)
}

package fileversion

import (
	"fmt"
	"io"
	"os"
	"strconv"
)

// The seam the write service installs into.
//
// Every name is resolved inside one held directory, so a name that leaves
// the directory cannot be reached and a parent that was moved cannot be
// written through by accident. The descriptor of the candidate is kept
// until the installation is verified, so the verification reads the bytes
// that were installed and not a later state of the name.

// writeHandle is one open file of the managed tree.
type writeHandle interface {
	io.Reader
	io.ReaderAt
	io.Writer
	Sync() error
	Stat() (os.FileInfo, error)
	Chmod(mode os.FileMode) error
	Close() error
}

// writeDir is one held directory of the managed tree.
type writeDir interface {
	OpenFile(name string, flag int, perm os.FileMode) (writeHandle, error)
	Open(name string) (writeHandle, error)
	Lstat(name string) (os.FileInfo, error)
	Stat() (os.FileInfo, error)
	Link(oldname, newname string) error
	Rename(oldname, newname string) error
	Remove(name string) error
	Mkdir(name string, perm os.FileMode) error
	Sync() error
	Close() error
}

// openWriteDir opens one directory of the managed tree for the write
// service. It is the seam the tests replace.
var openWriteDir = func(path string) (writeDir, error) { return openOSWriteDir(path) }

// osWriteDir is the production seam: the directory opened as a descriptor,
// so every name is resolved inside it.
type osWriteDir struct {
	root *os.Root
}

// openOSWriteDir opens one directory of the managed tree as a descriptor.
func openOSWriteDir(path string) (writeDir, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, fmt.Errorf("fileversion: open the directory %s: %w", path, err)
	}
	return &osWriteDir{root: root}, nil
}

func (d *osWriteDir) OpenFile(name string, flag int, perm os.FileMode) (writeHandle, error) {
	f, err := d.root.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return f, nil
}

func (d *osWriteDir) Open(name string) (writeHandle, error) {
	f, err := d.root.Open(name)
	if err != nil {
		return nil, err
	}
	return f, nil
}

func (d *osWriteDir) Lstat(name string) (os.FileInfo, error) { return d.root.Lstat(name) }

func (d *osWriteDir) Stat() (os.FileInfo, error) { return d.root.Stat(".") }

func (d *osWriteDir) Link(oldname, newname string) error { return d.root.Link(oldname, newname) }

func (d *osWriteDir) Rename(oldname, newname string) error { return d.root.Rename(oldname, newname) }

func (d *osWriteDir) Remove(name string) error { return d.root.Remove(name) }

func (d *osWriteDir) Mkdir(name string, perm os.FileMode) error { return d.root.Mkdir(name, perm) }

// Sync makes the entries of the directory durable.
func (d *osWriteDir) Sync() error {
	f, err := d.root.Open(".")
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func (d *osWriteDir) Close() error { return d.root.Close() }

// identityOf names the physical identity of an entry. The identity is the
// device and inode numbers, never a path.
func identityOf(info os.FileInfo) (string, bool) {
	id, ok := devInoOf(info)
	if !ok {
		return "", false
	}
	return strconv.FormatUint(id.Dev, 10) + ":" + strconv.FormatUint(id.Ino, 10), true
}

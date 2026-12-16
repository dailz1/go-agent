package fileversion

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
)

type liveTree interface {
	// Open opens a path relative to the managed root.
	Open(name string) (liveFile, error)

	// Lstat stats a path relative to the managed root without following
	// the last element.
	Lstat(name string) (os.FileInfo, error)

	// ReadDir lists the entries of a directory relative to the managed
	// root.
	ReadDir(name string) ([]string, error)

	// Stat stats the managed root itself.
	Stat() (os.FileInfo, error)

	// Close releases the root.
	Close() error
}

// liveFile is one open file of the managed tree.
type liveFile interface {
	io.Reader
	Stat() (os.FileInfo, error)
	Close() error
}

// openLiveTree opens the managed root for a scan. It is the seam the
// tests replace.
var openLiveTree = func(path string) (liveTree, error) { return openOSTree(path) }

// osTree is the production seam: the managed root opened as a descriptor,
// so every path is resolved inside it and a link cannot lead out of it.
type osTree struct {
	root *os.Root
}

// openOSTree opens the managed root as a descriptor.
func openOSTree(path string) (*osTree, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, fmt.Errorf("fileversion: open the managed root: %w", err)
	}
	return &osTree{root: root}, nil
}

// Open opens a path relative to the managed root.
func (t *osTree) Open(name string) (liveFile, error) { return t.root.Open(name) }

// Lstat stats a path relative to the managed root.
func (t *osTree) Lstat(name string) (os.FileInfo, error) { return t.root.Lstat(name) }

// ReadDir lists the entries of a directory relative to the managed root.
func (t *osTree) ReadDir(name string) ([]string, error) {
	dir := name
	if dir == "" {
		dir = "."
	}
	entries, err := fs.ReadDir(t.root.FS(), dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	return names, nil
}

// Stat stats the managed root itself.
func (t *osTree) Stat() (os.FileInfo, error) { return t.root.Stat(".") }

// Close releases the root.
func (t *osTree) Close() error { return t.root.Close() }

// liveTreeOf opens the managed tree of a scan and checks it against the
// held root descriptor: the registered name must still name the same
// physical directory.
func (w *Workspace) liveTreeOf() (liveTree, error) {
	info, err := w.root.Stat()
	if err != nil {
		return nil, fmt.Errorf("fileversion: stat the held root: %w", err)
	}
	held, ok := devInoOf(info)
	if !ok {
		return nil, fmt.Errorf("fileversion: the identity of the held root is not available: %w", ErrUnsupported)
	}
	if held.Dev != w.rootID.Dev || held.Ino != w.rootID.Ino {
		return nil, fmt.Errorf("fileversion: the held root changed: %w", ErrRootChanged)
	}
	tree, err := openLiveTree(w.path)
	if err != nil {
		return nil, err
	}
	opened, err := tree.Stat()
	if err != nil {
		_ = tree.Close()
		return nil, fmt.Errorf("fileversion: stat the managed root: %w", err)
	}
	id, ok := devInoOf(opened)
	if !ok {
		_ = tree.Close()
		return nil, fmt.Errorf("fileversion: the identity of the managed root is not available: %w", ErrUnsupported)
	}
	if id.Dev != w.rootID.Dev || id.Ino != w.rootID.Ino {
		_ = tree.Close()
		return nil, fmt.Errorf("fileversion: the registered name names another directory: %w", ErrRootChanged)
	}
	return tree, nil
}

// neverPaths are the paths a scan of this workspace never reads: the
// version repository with its locks, the root registry with its lock, and
// the paths the caller named.
func (w *Workspace) neverPaths(named []string) []string {
	paths := []string{w.store.root, w.registry.path, w.registry.lockPath, w.registry.pinPath}
	return append(paths, named...)
}

// scanTimeout is the bound of one scan invocation: the request first, then

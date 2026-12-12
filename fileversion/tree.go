package fileversion

import (
	"fmt"
	"slices"
	"strings"
)

// treeReader returns immutable, decoded entries in canonical order. The
// empty root can be used before any object has been staged.
type treeReader func(Hash) ([]treeEntry, error)

// treeObjects holds raw canonical payloads for the caller to stage.
type treeObjects map[Hash][]byte

func (read treeReader) load(root Hash) ([]treeEntry, error) {
	if root == emptyTreeHash {
		return nil, nil
	}
	return read(root)
}

func treePath(path string) ([]string, error) {
	parts := strings.Split(path, "/")
	for _, part := range parts {
		if !validTreeName(part) {
			return nil, fmt.Errorf("tree path %q: %w", path, ErrInvalid)
		}
	}
	return parts, nil
}

func searchTree(entries []treeEntry, name string, dir bool) (int, bool) {
	return slices.BinarySearchFunc(entries, treeEntry{Name: name, Dir: dir}, compareTreeEntries)
}

func (read treeReader) lookup(root Hash, path string) (Entry, bool, error) {
	parts, err := treePath(path)
	if err != nil {
		return Entry{}, false, err
	}
	for i, name := range parts {
		dir, err := read.load(root)
		if err != nil {
			return Entry{}, false, err
		}
		isDir := i < len(parts)-1
		at, ok := searchTree(dir, name, isDir)
		if !ok {
			return Entry{}, false, nil
		}
		if !isDir {
			return dir[at].Entry, true, nil
		}
		root = dir[at].Hash
	}
	return Entry{}, false, nil
}

func (read treeReader) set(root Hash, path string, entry Entry) (Hash, treeObjects, error) {
	return read.edit(root, path, &entry)
}

func (read treeReader) remove(root Hash, path string) (Hash, treeObjects, error) {
	return read.edit(root, path, nil)
}

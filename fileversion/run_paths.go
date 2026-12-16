package fileversion

// The paths of a committed opening.
//
// A committed opening carries the difference it published: the paths the
// scan found changed outside the agent. The entries of a node are read
// through the tree reader, so no lock is needed for the objects: they are
// immutable once they are published.

import (
	"fmt"
	"slices"
)

// changedPaths lists the paths the committed node changed against the base.
//
// A path that the base holds and the node does not is a removal, a path
// the node adds is an addition, and a path both hold with another hash, size
// or mode is a change.
func (s *Store) changedPaths(base, committed NodeID) ([]string, error) {
	oldEntries, err := s.pathEntries(base)
	if err != nil {
		return nil, err
	}
	newEntries, err := s.pathEntries(committed)
	if err != nil {
		return nil, err
	}
	changed := make([]string, 0, len(oldEntries)+len(newEntries))
	for path, entry := range oldEntries {
		other, ok := newEntries[path]
		if !ok || other.Hash != entry.Hash || other.Size != entry.Size || other.Mode != entry.Mode {
			changed = append(changed, path)
		}
	}
	for path := range newEntries {
		if _, ok := oldEntries[path]; !ok {
			changed = append(changed, path)
		}
	}
	slices.Sort(changed)
	return changed, nil
}

// pathEntries reads the entries of one node by path.
//
// The caller holds the project lock: the objects it reads are immutable.
func (s *Store) pathEntries(id NodeID) (map[string]Entry, error) {
	node := s.idx.nodes[id]
	if node == nil || node.deleted {
		return nil, fmt.Errorf("fileversion: node %v: %w", id, ErrNotFound)
	}
	entries := map[string]Entry{}
	read := s.treeReader(nil)
	if err := read.walk(node.root, func(path string, entry Entry) error {
		entries[path] = entry
		return nil
	}); err != nil {
		return nil, err
	}
	return entries, nil
}

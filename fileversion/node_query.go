package fileversion

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
)

// ManifestEntry is one file of a version's manifest: the path inside the
// version and the entry the version's directory tree records there.
type ManifestEntry struct {
	Path string
	Entry
}

// Lines lists every published line with its name and current head. A line
// a pending switch preparation reserved stays private until the frame of
// that preparation publishes it.
func (s *Store) Lines(ctx context.Context) ([]LineInfo, error) {
	var lines []LineInfo
	err := s.withReadIndex(ctx, func(idx *index) error {
		for _, line := range idx.lines {
			if idx.ext.resPins[reservationLine+"/"+lineReservationID(line.ID)] != nil {
				continue
			}
			lines = append(lines, line)
		}
		slices.SortFunc(lines, func(a, b LineInfo) int {
			return cmp.Compare(a.ID, b.ID)
		})
		return nil
	})
	return lines, err
}

// Node returns one node's projection. A deleted or unknown node is not
// found.
func (s *Store) Node(ctx context.Context, id NodeID) (NodeInfo, error) {
	var info NodeInfo
	err := s.withReadIndex(ctx, func(idx *index) error {
		node := idx.nodes[id]
		if node == nil || node.deleted {
			return fmt.Errorf("fileversion: node %v: %w", id, ErrNotFound)
		}
		info = node.NodeInfo
		return nil
	})
	return info, err
}

// Manifest returns the files of one version, sorted by path. The tree is
// read inside the project lock.
func (s *Store) Manifest(ctx context.Context, id NodeID) ([]ManifestEntry, error) {
	var entries []ManifestEntry
	err := s.withProject(ctx, func() error {
		node := s.idx.nodes[id]
		if node == nil || node.deleted {
			return fmt.Errorf("fileversion: node %v: %w", id, ErrNotFound)
		}
		read := s.treeReader(nil)
		if err := read.walk(node.root, func(path string, entry Entry) error {
			entries = append(entries, ManifestEntry{Path: path, Entry: entry})
			return nil
		}); err != nil {
			return err
		}
		slices.SortFunc(entries, func(a, b ManifestEntry) int {
			return strings.Compare(a.Path, b.Path)
		})
		return nil
	})
	return entries, err
}

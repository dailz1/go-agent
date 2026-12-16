package fileversion

import (
	"context"
	"fmt"
	"slices"
)

// Timeline lists the versions of one line, newest first.
//
// The walk follows the parent pointers from the line's head back to the
// root of the chain, so a deleted version never appears: the fold rewires
// the surviving successors onto the nearest surviving ancestor and counts
// the folded versions on that edge. Every entry carries the count of the
// edge it ends on.
//
// The read happens under the project lock.
func (s *Store) Timeline(ctx context.Context, line LineID) ([]TimelineEntry, error) {
	var entries []TimelineEntry
	err := s.withReadIndex(ctx, func(idx *index) error {
		info, ok := idx.lines[line]
		if !ok {
			return fmt.Errorf("fileversion: line %v: %w", line, ErrNotFound)
		}
		for id := info.Head; id != 0; {
			node := idx.nodes[id]
			if node == nil {
				break
			}
			entries = append(entries, TimelineEntry{Node: id, Folded: node.Gap})
			id = node.Parent
		}
		return nil
	})
	return entries, err
}

// History lists the versions of one path along one line.
//
// The walk follows the parent chain from the root to the line's head and
// reads the path's value in every surviving version's tree. Only the
// versions where the value changes are reported: Added where the path
// appears, Modified where its content or mode differs, Removed where the
// path disappears.
//
// Every entry carries the number of deleted versions the walk crossed
// since the previous reported version, so the gaps in the list are
// visible. The walk reads one path per version, never the whole tree.
//
// The read happens under the project lock.
func (s *Store) History(ctx context.Context, line LineID, path string) ([]PathVersion, error) {
	var versions []PathVersion
	err := s.withReadIndex(ctx, func(idx *index) error {
		info, ok := idx.lines[line]
		if !ok {
			return fmt.Errorf("fileversion: line %v: %w", line, ErrNotFound)
		}
		read := s.treeReader(nil)
		var crossed uint64
		var previous Entry
		var present bool
		for _, node := range chainOf(idx, info.Head) {
			crossed += node.Gap
			entry, found, err := read.lookup(node.root, path)
			if err != nil {
				return err
			}
			var change ChangeKind
			switch {
			case found && !present:
				change = Added
			case found && entry != previous:
				change = Modified
			case !found && present:
				change = Removed
			default:
				previous, present = entry, found
				continue
			}
			versions = append(versions, PathVersion{
				Node: node.ID, Entry: entry, Change: change, Folded: crossed,
			})
			crossed = 0
			previous, present = entry, found
		}
		return nil
	})
	return versions, err
}

// chainOf collects the surviving versions from the root of the chain to the
// given node.
func chainOf(idx *index, head NodeID) []*indexNodeState {
	var chain []*indexNodeState
	for id := head; id != 0; {
		node := idx.nodes[id]
		if node == nil {
			break
		}
		chain = append(chain, node)
		id = node.Parent
	}
	slices.Reverse(chain)
	return chain
}

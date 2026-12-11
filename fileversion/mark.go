package fileversion

import (
	"errors"
	"io"
)

// referenced operates only on the final projection. Sharing a block across
// trees costs one verified read; a hash reused with the wrong kind is corrupt.
func (s *Store) referenced(idx *index) (map[Hash]byte, int64, error) {
	var roots []NodeID
	for _, line := range idx.lines {
		roots = append(roots, line.Head)
	}
	for id, n := range idx.nodes {
		if n.deleted {
			continue
		}
		if n.Named {
			roots = append(roots, id)
		}
		if n.Origin.From != 0 {
			roots = append(roots, n.Origin.From)
		}
	}
	type objectRef struct {
		h    Hash
		kind byte
	}
	var pending []objectRef
	seen := make(map[NodeID]bool)
	for _, root := range roots {
		for id := root; id != 0 && !seen[id]; id = idx.nodes[id].Parent {
			seen[id] = true
			pending = append(pending, objectRef{idx.nodes[id].root, treeKind})
		}
	}
	marked := make(map[Hash]byte)
	var total int64
	for len(pending) > 0 {
		last := len(pending) - 1
		ref := pending[last]
		pending = pending[:last]
		if k := marked[ref.h]; k != 0 {
			if k != ref.kind {
				return nil, 0, corruptObject(ref.h, "inconsistent reference kinds")
			}
			continue
		}
		size, entries, err := s.markObject(ref.h, ref.kind)
		if err != nil {
			return nil, 0, err
		}
		marked[ref.h] = ref.kind
		total += size
		for _, e := range entries {
			kind := byte(blobKind)
			if e.Dir {
				kind = treeKind
			}
			pending = append(pending, objectRef{e.Hash, kind})
		}
	}
	return marked, total, nil
}
func (s *Store) markObject(h Hash, kind byte) (size int64, entries []treeEntry, err error) {
	r, err := s.openObjectFile(h, kind)
	if err != nil {
		return 0, nil, err
	}
	defer func() { err = errors.Join(err, r.Close()) }()
	size = objectHeaderSize + r.limited.N
	if kind == blobKind {
		return size, nil, nil
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		return 0, nil, err
	}
	entries, err = decodeTree(raw)
	return size, entries, err
}

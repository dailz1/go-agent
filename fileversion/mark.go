package fileversion

import (
	"errors"
	"io"
	"os"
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
	// The object roots of the typed operation records keep their objects
	// alive: a pending preparation, an observation, an export or the
	// baseline of an offline copy.
	for name := range idx.ext.roots {
		hash, err := parseHash(name)
		if err != nil {
			return nil, 0, err
		}
		kind, err := s.objectKind(hash)
		if err != nil {
			return nil, 0, err
		}
		pending = append(pending, objectRef{hash, kind})
	}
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

// objectKind reads the kind byte of a published object header.
func (s *Store) objectKind(h Hash) (byte, error) {
	fd, err := s.fs.OpenFile(s.objectPath(h), os.O_RDONLY, 0)
	if err != nil {
		return 0, objectOpenError(h, err)
	}
	defer fd.Close()
	var header [objectHeaderSize]byte
	if _, err := io.ReadFull(fd, header[:]); err != nil {
		return 0, corruptObject(h, "truncated header")
	}
	if string(header[:4]) != objectMagic {
		return 0, corruptObject(h, "invalid magic")
	}
	kind := header[4]
	if kind != blobKind && kind != treeKind {
		return 0, corruptObject(h, "invalid kind")
	}
	return kind, nil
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

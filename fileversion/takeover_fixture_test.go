package fileversion

import (
	"encoding/json"
	"testing"
)

func fixtureObject(t *testing.T, s *Store, kind byte, raw []byte) Hash {
	t.Helper()
	h, _, _, tmp, err := s.stageObject(kind, Source{Data: raw})
	if err != nil {
		t.Fatal(err)
	}
	mustPublish(t, s, tmp, h)
	return h
}
func fixtureTree(t *testing.T, s *Store, entries ...treeEntry) Hash {
	t.Helper()
	raw, err := encodeTree(entries)
	if err != nil {
		t.Fatal(err)
	}
	return fixtureObject(t, s, treeKind, raw)
}
func rooted(t *testing.T, r record, h Hash) record {
	t.Helper()
	var out nodeOut
	if err := json.Unmarshal(r.Out, &out); err != nil {
		t.Fatal(err)
	}
	out.Root = h.String()
	r.Out = indexJSON(t, out)
	return r
}
func firstNode(t *testing.T, s *Store) record {
	t.Helper()
	return rooted(t, indexNode(t, 1, 1, 0, 1, "main", false, 0), fixtureTree(t, s))
}
func frames(t *testing.T, records ...record) []byte {
	t.Helper()
	var b []byte
	for _, r := range records {
		b = append(b, logFrame(t, indexJSON(t, r))...)
	}
	return b
}

// Each version has a unique tree and blob. Q and branch R both descend from M.
func deletedMiddle(t *testing.T, s *Store) ([]record, []Hash, []Hash) {
	t.Helper()
	var roots, blobs []Hash
	var rs []record
	for i, text := range []string{"P", "M", "Q", "R"} {
		h := fixtureObject(t, s, blobKind, []byte(text))
		root := fixtureTree(t, s, treeEntry{Name: "a", Entry: Entry{Hash: h, Size: 1}})
		blobs = append(blobs, h)
		roots = append(roots, root)
		id := NodeID(i + 1)
		parent, line, name := id-1, LineID(1), ""
		if i == 0 {
			name = "main"
		}
		if i == 3 {
			parent, line, name = 2, 2, "branch"
		}
		rs = append(rs, rooted(t, indexNode(t, uint64(id), id, parent, line, name, false, 0), root))
	}
	return append(rs, indexDelete(t, 5, []NodeID{2}, nil)), roots, blobs
}

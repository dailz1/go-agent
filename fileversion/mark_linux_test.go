//go:build linux

package fileversion

import (
	"os"
	"testing"
)

func TestMark_UnreferencedTreesOfDeletedVersion(t *testing.T) {
	s := logRepo(t, osFS{})
	rs, roots, blobs := deletedMiddle(t, s)
	m, _, err := s.referenced(mustFold(t, rs...))
	requireOK(t, err)
	for i := range roots {
		for _, h := range []Hash{roots[i], blobs[i]} {
			if _, ok := m[h]; ok != (i != 1) {
				t.Fatalf("version %d hash %s: marked=%v", i+1, h, ok)
			}
		}
	}
}
func TestMark_CollectsBlobsAndBlocks(t *testing.T) {
	s := logRepo(t, osFS{})
	h := fixtureObject(t, s, blobKind, []byte("abc"))
	leaf := fixtureTree(t, s, treeEntry{Name: "f", Entry: Entry{Hash: h, Size: 3}})
	root := fixtureTree(t, s, treeEntry{Name: "sub", Dir: true, Entry: Entry{Hash: leaf}})
	r := rooted(t, indexNode(t, 1, 1, 0, 1, "main", false, 0), root)
	m, total, err := s.referenced(mustFold(t, r))
	requireOK(t, err)
	var want int64
	for _, k := range []Hash{h, leaf, root} {
		if _, ok := m[k]; !ok {
			t.Fatalf("missing %s", k)
		}
		want += mustStatObject(t, s, s.objectPath(k)).Size()
	}
	if len(m) != 3 || total != want {
		t.Fatalf("marks=%d bytes=%d want 3,%d", len(m), total, want)
	}
}

type countObjectOpens struct {
	fsys
	path  string
	count int
}

func (c *countObjectOpens) OpenFile(n string, f int, m os.FileMode) (file, error) {
	if n == c.path {
		c.count++
	}
	return c.fsys.OpenFile(n, f, m)
}
func TestMark_MemoizesSharedBlocks(t *testing.T) {
	s := logRepo(t, osFS{})
	sub := fixtureTree(t, s)
	r := fixtureTree(t, s, treeEntry{Name: "left", Dir: true, Entry: Entry{Hash: sub}}, treeEntry{Name: "right", Dir: true, Entry: Entry{Hash: sub}})
	probe := &countObjectOpens{fsys: s.fs, path: s.objectPath(sub)}
	s.fs = probe
	_, _, err := s.referenced(mustFold(t, rooted(t, indexNode(t, 1, 1, 0, 1, "main", false, 0), r)))
	requireOK(t, err)
	if probe.count != 1 {
		t.Fatalf("shared block opened %d times", probe.count)
	}
}
func TestMark_NamedAndOriginAreRoots(t *testing.T) {
	s := logRepo(t, osFS{})
	rs, roots, _ := deletedMiddle(t, s)
	idx := mustFold(t, rs[:4]...) // Isolate root classes from their usually overlapping line ancestry.
	delete(idx.lines, 2)
	idx.nodes[3].Parent = 0
	idx.nodes[3].Origin.From = 2
	idx.nodes[4].Named = true
	idx.nodes[4].Parent = 0
	m, _, err := s.referenced(idx)
	requireOK(t, err)
	for _, h := range roots {
		if _, ok := m[h]; !ok {
			t.Fatalf("missed head, named, origin or parent root %s", h)
		}
	}
}
func TestTakeover_UsageAndAdmission(t *testing.T) {
	s := logRepo(t, osFS{})
	rs, roots, blobs := deletedMiddle(t, s)
	injectLog(t, s, frames(t, rs...))
	u, err := s.Usage(t.Context())
	requireOK(t, err)
	var total, garbage int64
	for i := range roots {
		for _, h := range []Hash{roots[i], blobs[i]} {
			n := mustStatObject(t, s, s.objectPath(h)).Size()
			total += n
			if i == 1 {
				garbage += n
			}
		}
	}
	if u.Total != total || u.Reclaimable != garbage || u.Live != total-garbage {
		t.Fatalf("usage %+v, total %d garbage %d", u, total, garbage)
	}
	s.info.quota = total + 1
	requireOK(t, s.admit(1))
	requireError(t, s.admit(2), ErrQuotaExceeded)
	s.info.quota = -1
	requireOK(t, s.admit(1000000))
}

package fileversion

import (
	"errors"
	"io"
	"os"
	"testing"
)

// The fold rebuilds the projection from the log alone. It must not read the
// objects of the versions that were deleted, because those objects may
// already be gone.

// failingReaderFS fails to open the named paths.
type failingReaderFS struct {
	fsys
	fail map[string]bool
}

// OpenFile refuses the paths the test marks.
func (f *failingReaderFS) OpenFile(name string, flag int, perm os.FileMode) (file, error) {
	if f.fail[name] {
		return nil, errors.New("fileversion: the historical object must not be read")
	}
	return f.fsys.OpenFile(name, flag, perm)
}

// objectPathsOf returns the paths of the tree of a node and of the blobs it
// names.
func objectPathsOf(t *testing.T, s *Store, id NodeID) []string {
	t.Helper()
	node := s.idx.nodes[id]
	if node == nil {
		t.Fatalf("node %v is not in the projection", id)
	}
	paths := []string{s.objectPath(node.root)}
	reader, err := s.openObjectFile(node.root, treeKind)
	requireOK(t, err)
	raw, err := io.ReadAll(reader)
	requireOK(t, err)
	requireOK(t, reader.Close())
	entries, err := decodeTree(raw)
	requireOK(t, err)
	for _, entry := range entries {
		paths = append(paths, s.objectPath(entry.Hash))
	}
	return paths
}

func TestFoldReadsNoHistoricalBlobs(t *testing.T) {
	s := logRepo(t, osFS{})
	first := commitNode(t, s, "op:node-1", NodeRequest{
		NewLine: "main", Changes: []Change{blobChange("a.txt", "one", 0o644)},
	})
	second := commitNode(t, s, "op:node-2", NodeRequest{
		Line: first.Line, Parent: first.ID, Changes: []Change{blobChange("a.txt", "two", 0o644)},
	})
	historical := objectPathsOf(t, s, first.ID)

	// The first version is deleted, so its objects leave the live graph.
	_, err := s.Delete(t.Context(), "op:delete", DeleteRequest{Nodes: []NodeID{first.ID}})
	requireOK(t, err)
	requireOK(t, s.Close())

	failing := &failingReaderFS{fsys: osFS{}, fail: make(map[string]bool)}
	for _, path := range historical {
		failing.fail[path] = true
	}
	reopened, err := Open(t.Context(), s.root, withFS(failing))
	requireOK(t, err)
	defer reopened.Close()

	// The projection knows the deleted version and the version that
	// replaced it.
	requireOK(t, reopened.withReadIndex(t.Context(), func(idx *index) error {
		deleted := idx.nodes[first.ID]
		if deleted == nil || !deleted.deleted {
			t.Fatalf("node %v is not a tombstone after the reopen", first.ID)
		}
		if !idx.alive(second.ID) {
			t.Fatalf("node %v is not alive after the reopen", second.ID)
		}
		return nil
	}))
}

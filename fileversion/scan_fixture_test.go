package fileversion

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

type fakeFile struct {
	liveFile
	tree *fakeTree
	path string
}

// Read reads and reports the end of the read.
func (f *fakeFile) Read(p []byte) (int, error) {
	n, err := f.liveFile.Read(p)
	if errors.Is(err, io.EOF) && f.tree.markRead(f.path) && f.tree.afterRead != nil {
		f.tree.afterRead(f.path)
	}
	return n, err
}

// scanFixture is the fixture of the scan tests: a workspace with a managed
// root, a registered copy and a committed base.
type scanFixture struct {
	*workspaceFixture
	tree *fakeTree
	held *Seat
}

// newScanFixture builds the fixture and replaces the seam of the scan.
func newScanFixture(t *testing.T) *scanFixture {
	t.Helper()
	fixture := &scanFixture{workspaceFixture: newWorkspaceFixture(t)}
	fixture.tree = newFakeTree(t, fixture.root)
	openLiveTree = func(string) (liveTree, error) { return fixture.tree, nil }
	t.Cleanup(func() {
		openLiveTree = func(path string) (liveTree, error) { return openOSTree(path) }
	})
	return fixture
}

// seat takes the seat of the copy of the fixture. One copy has one seat,
// so the test keeps it for the whole run.
func (f *scanFixture) seat(t *testing.T) *Seat {
	t.Helper()
	if f.held != nil {
		return f.held
	}
	seat, err := f.workspace.Acquire(t.Context(), AdmissionRequest{
		CopyID: "copy-1",
		Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
	})
	requireOK(t, err)
	f.held = seat
	t.Cleanup(func() { _ = seat.Release(t.Context()) })
	return seat
}

// base is the committed version the fixture's copy stands at.
func (f *scanFixture) base() VersionRef {
	return VersionRef{LineID: f.line, NodeID: f.node}
}

// writeFile writes one file of the managed root.
func writeFile(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	requireOK(t, os.MkdirAll(filepath.Dir(path), 0o755))
	requireOK(t, os.WriteFile(path, []byte(content), 0o644))
}

// rewrite changes the content of a file and puts its modification time
// back where it was.
func rewrite(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	info, err := os.Stat(path)
	requireOK(t, err)
	requireOK(t, os.WriteFile(path, []byte(content), info.Mode().Perm()))
	requireOK(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
}

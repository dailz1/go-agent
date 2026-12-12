package fileversion

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The workspace, the registry and the seat. The named tests below cover the
// physical identity of a root, the fixed lock order, the uniqueness of the
// control project, the identity of a lock file and the single writer of a
// physical copy.

// workspaceFixture is one workspace over a managed directory: a
// repository, a central registry, a registered copy and the workspace that
// holds them.
type workspaceFixture struct {
	store        *Store
	registry     *RootRegistry
	workspace    *Workspace
	repo         string
	root         string
	registryPath string
	line         LineID
	node         NodeID
	tree         string
}

// newWorkspaceFixture builds the fixture: a repository with a line, a
// registered copy, a managed directory and the workspace over it.
func newWorkspaceFixture(t *testing.T) *workspaceFixture {
	t.Helper()
	nodes := newNodeFixture(t)
	root := filepath.Join(t.TempDir(), "work")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	registryPath := filepath.Join(t.TempDir(), "roots.json")
	registry, err := OpenRootRegistry(registryPath)
	requireOK(t, err)
	registration, err := registry.RegisterRoot(t.Context(), root)
	requireOK(t, err)

	appendRecord(t, nodes.store, "op:project", &ProjectOpenAsk{
		Project: operationProject, MetaProjectID: "meta-1", ShortRadix: 36, ShortWidth: 6,
	}, &ProjectOpenOut{AtUTCns: 1})
	appendRecord(t, nodes.store, "op:copy", &CopyRegisterAsk{
		Project:       operationProject,
		CopyID:        "copy-1",
		Registration:  &registration,
		ScopeHash:     "scope-1",
		Visibility:    "online",
		InitialV:      VersionRef{LineID: nodes.second.Line, NodeID: nodes.second.ID},
		BaselineImage: NodeImage{Kind: "existing", NodeID: nodes.second.ID, Tree: nodes.treeSecond},
	}, &CopyRegisterOut{
		AtUTCns: 2, NewCopyCodes: []uint64{1}, Generation: 1, CopyCode: 1,
		Node: nodes.second.ID, Line: nodes.second.Line,
	})
	appendRecord(t, nodes.store, "op:bind", &BindAsk{
		Project: operationProject,
		Effect: BindEffect{
			Reason: "register", CopyID: "copy-1", NewR: registration, NewGeneration: 1,
			NewV:   VersionRef{LineID: nodes.second.Line, NodeID: nodes.second.ID},
			Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
			ExpectedAfter: Expectation{
				CopyID: "copy-1", ExpectedLine: nodes.second.Line,
				ExpectedGeneration: 1, AnchorNode: nodes.second.ID,
			},
		},
	}, &BindOut{AtUTCns: 3, Generation: 1})
	requireOK(t, registry.RegisterCopy(t.Context(), registration.RegistrationID, "copy-1"))

	workspace, err := OpenWorkspace(t.Context(), WorkspaceConfig{
		RepositoryPath:   nodes.root,
		RootRegistryPath: registryPath,
		WorkspacePath:    root,
		Project:          operationProject,
		StoreNamespace:   "ns",
		ThreadID:         "th-1",
	})
	requireOK(t, err)
	t.Cleanup(func() { _ = workspace.Close() })
	return &workspaceFixture{
		store: nodes.store, registry: registry, workspace: workspace,
		repo: nodes.root, root: root, registryPath: registryPath,
		line: nodes.second.Line, node: nodes.second.ID, tree: nodes.treeSecond,
	}
}

// registerCopy adds another copy of the fixture's root to the ledger and to
// the physical index.
func (f *workspaceFixture) registerCopy(t *testing.T, copyID string, code uint64) {
	t.Helper()
	f.registerCopyInLedger(t, copyID, code)
	requireOK(t, f.registry.RegisterCopy(t.Context(), f.workspace.Registration().RegistrationID, copyID))
}

// registerCopyInLedger adds a copy to the ledger without naming it in the
// physical index of the root.
func (f *workspaceFixture) registerCopyInLedger(t *testing.T, copyID string, code uint64) {
	t.Helper()
	registration := f.workspace.Registration()
	appendRecord(t, f.store, "op:copy:"+copyID, &CopyRegisterAsk{
		Project:       operationProject,
		CopyID:        copyID,
		Registration:  &registration,
		ScopeHash:     "scope-1",
		Visibility:    "online",
		InitialV:      VersionRef{LineID: f.line, NodeID: f.node},
		BaselineImage: NodeImage{Kind: "existing", NodeID: f.node, Tree: f.tree},
	}, &CopyRegisterOut{
		AtUTCns: 4, NewCopyCodes: []uint64{code}, Generation: 1, CopyCode: code,
		Node: f.node, Line: f.line,
	})
}

// openWorkspaceOver opens a workspace over another managed directory in the
// same repository and the same registry.
func (f *workspaceFixture) openWorkspaceOver(t *testing.T, path string) *Workspace {
	t.Helper()
	workspace, err := OpenWorkspace(t.Context(), WorkspaceConfig{
		RepositoryPath:   f.repo,
		RootRegistryPath: f.registryPath,
		WorkspacePath:    path,
		Project:          operationProject,
		StoreNamespace:   "ns",
		ThreadID:         "th-1",
	})
	requireOK(t, err)
	t.Cleanup(func() { _ = workspace.Close() })
	return workspace
}

// openSecondWorkspace opens a second handle on the same repository, the
// registry and the managed directory.
func openSecondWorkspace(t *testing.T, f *workspaceFixture) *Workspace {
	t.Helper()
	workspace, err := OpenWorkspace(t.Context(), WorkspaceConfig{
		RepositoryPath:   f.repo,
		RootRegistryPath: f.registryPath,
		WorkspacePath:    f.root,
		Project:          operationProject,
		StoreNamespace:   "ns",
		ThreadID:         "th-1",
	})
	requireOK(t, err)
	t.Cleanup(func() { _ = workspace.Close() })
	return workspace
}

// copyTree copies a directory tree, the marker file included.
func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	requireOK(t, err)
}

// replaceFile puts another file under a name that is already taken.
func replaceFile(t *testing.T, path string) {
	t.Helper()
	requireOK(t, os.Rename(path, path+".old"))
	fd, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	requireOK(t, err)
	requireOK(t, fd.Close())
}

// within runs an acquisition and waits for it with a bound. A refused
// acquisition answers at once; one that waits would block.
func within(t *testing.T, what string, fn func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("the acquisition of %s blocked instead of being refused", what)
		return nil
	}
}

// TestTwoRootsRegisterAndTakeASeat is the happy path: two roots that do
// not overlap are registered separately and each takes its own seat.
func TestTwoRootsRegisterAndTakeASeat(t *testing.T) {
	f := newWorkspaceFixture(t)
	secondRoot := filepath.Join(t.TempDir(), "other")
	if err := os.Mkdir(secondRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	registration, err := f.registry.RegisterRoot(t.Context(), secondRoot)
	requireOK(t, err)
	if registration.CanonicalPath != secondRoot {
		t.Fatalf("the registration names %q", registration.CanonicalPath)
	}
	if registration.MarkerID == f.workspace.Registration().MarkerID {
		t.Fatal("the two roots share one marker")
	}

	seat, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Mode: "write"})
	requireOK(t, err)
	if seat.CopyID() != "copy-1" {
		t.Fatalf("the seat holds the copy %q", seat.CopyID())
	}
	if seat.Identity() != f.workspace.rootID {
		t.Fatal("the seat is not bound to the physical root")
	}
	requireOK(t, seat.Release(t.Context()))
}

// TestOneWriterRunPerCopyAcrossHandles covers the single writer of a
// physical copy across two handles of the same repository: the second run
// is refused instead of waiting for the first one.
func TestOneWriterRunPerCopyAcrossHandles(t *testing.T) {
	f := newWorkspaceFixture(t)
	other := openSecondWorkspace(t, f)
	seat, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Mode: "write"})
	requireOK(t, err)
	defer func() { _ = seat.Release(t.Context()) }()
	second, err := other.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Mode: "write"})
	if err == nil {
		_ = second.Release(t.Context())
		t.Fatal("the second handle took the seat")
	}
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("the second handle failed with %v", err)
	}
}

// TestCopyLockOrderRefusesDescendingCopyIDs covers the order of the copy
// locks of one handle: a handle that holds a copy lock and asks for a lower
// one is refused, so two handles cannot wait for each other's copies.
func TestCopyLockOrderRefusesDescendingCopyIDs(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.registerCopy(t, "copy-2", 2)
	seat, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-2", Mode: "write"})
	requireOK(t, err)
	defer func() { _ = seat.Release(t.Context()) }()
	lower, err := f.workspace.acquireCopy(t.Context(), "copy-1")
	if err == nil {
		lower()
		t.Fatal("the handle took the copy lock of a lower copy ID")
	}
	if !errors.Is(err, ErrLockOrder) {
		t.Fatalf("the descending copy lock failed with %v", err)
	}
}

// TestLockFileIdentityRecheckedPerAcquire covers the identity of a lock
// file: after both handles are open, a replaced lock file must be refused
// at the next acquisition.
func TestLockFileIdentityRecheckedPerAcquire(t *testing.T) {
	f := newWorkspaceFixture(t)
	other := openSecondWorkspace(t, f)

	replaceFile(t, filepath.Join(f.repo, lockName))
	if _, err := other.store.lockExclusive(t.Context()); !errors.Is(err, ErrCorruptLog) {
		t.Fatalf("the replaced project lock was taken: %v", err)
	}
	replaceFile(t, filepath.Join(f.repo, copiesName, "copy-1.lock"))
	if _, err := f.workspace.acquireCopy(t.Context(), "copy-1"); !errors.Is(err, ErrCorruptLog) {
		t.Fatalf("the replaced copy lock was taken: %v", err)
	}
}

// TestOneWriterRunPerCopy covers the single writer of a physical copy: a
// second write run does not get the seat.
func TestOneWriterRunPerCopy(t *testing.T) {
	f := newWorkspaceFixture(t)
	seat, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Mode: "write"})
	requireOK(t, err)
	second, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Mode: "write"})
	if err == nil {
		_ = second.Release(t.Context())
		t.Fatal("the second write run took the seat")
	}
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("the second write run failed with %v", err)
	}
	requireOK(t, seat.Release(t.Context()))
	third, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Mode: "write"})
	requireOK(t, err)
	requireOK(t, third.Release(t.Context()))
}

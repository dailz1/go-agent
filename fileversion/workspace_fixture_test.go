package fileversion

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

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

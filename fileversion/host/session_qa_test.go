package host

// The manual quality assurance of the session.
//
// The walk is over the real surfaces: a real session store is owned
// through OwnStore, the session is opened over a real repository and a
// real managed directory, the control project is registered, a binding is
// transferred and the session is reopened after the transfer.

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"

	"github.com/dailz1/go-agent/agenttest"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/store"
)

// newQAStore opens the session store of the walk.
func newQAStore(root string) (DurableStore, error) {
	return store.NewJSONL(filepath.Join(root, "threads"))
}

// qaProvider returns the provider of the walk. The walk never calls the
// model.
func qaProvider() llm.Provider {
	return agenttest.NewScriptedProvider()
}

// qaBlobHash returns the content hash of a blob. The object store hashes
// the kind byte and the content, so the caller supplies the same digest.
func qaBlobHash(data []byte) fileversion.Hash {
	digest := sha256.New()
	digest.Write([]byte{0x01})
	digest.Write(data)
	var hash fileversion.Hash
	digest.Sum(hash[:0])
	return hash
}

// qaCommitNode commits one node with inline content and returns it.
func qaCommitNode(t *testing.T, ctx context.Context, store *fileversion.Store, op string,
	request fileversion.NodeRequest) fileversion.NodeResult {
	t.Helper()
	request.Changes = []fileversion.Change{{
		Path: request.Changes[0].Path,
		Src:  fileversion.Source{Data: []byte(request.Changes[0].Src.Data)},
		Hash: qaBlobHash(request.Changes[0].Src.Data),
		Mode: 0o644,
	}}
	result, err := store.CommitNode(ctx, op, request)
	if err != nil {
		t.Fatalf("CommitNode %s: %v", op, err)
	}
	return result
}

// TestQASessionOwnershipControlProjectAndBindingTransfer walks the real
// surface of the session and prints every step.
func TestQASessionOwnershipControlProjectAndBindingTransfer(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	registryPath := filepath.Join(root, "roots.json")
	work := filepath.Join(root, "work")
	storeRoot := filepath.Join(root, "store")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatalf("create the managed directory: %v", err)
	}
	repository, err := fileversion.Create(ctx, repo)
	if err != nil {
		t.Fatalf("fileversion.Create: %v", err)
	}
	if err := repository.Close(); err != nil {
		t.Fatalf("close the repository: %v", err)
	}

	// The session store is owned before it is opened.
	owned, err := OwnStore(ctx, StoreConfig{
		Namespace:     "ns-1",
		OwnershipRoot: storeRoot,
		Open: func(ctx context.Context) (DurableStore, error) {
			t.Log("QA: the ownership lease is held, the opener of the store runs")
			return newQAStore(storeRoot)
		},
	})
	if err != nil {
		t.Fatalf("OwnStore: %v", err)
	}
	t.Logf("QA: the session store %q is owned, the lease is %s", owned.Namespace, owned.OwnershipRoot)

	session, err := Open(ctx, Config{
		RepositoryPath:   repo,
		RootRegistryPath: registryPath,
		WorkspacePath:    work,
		Project:          "proj-1",
		CopyID:           "copy-1",
		ThreadID:         "th-1",
		Store:            owned,
		Provider:         qaProvider(),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Log("QA: the session is open, the startup recovery ran before the agent was built")

	registry, err := fileversion.OpenRootRegistry(registryPath)
	if err != nil {
		t.Fatalf("fileversion.OpenRootRegistry: %v", err)
	}
	project, ok := registry.CheckControlProject("ns-1", "th-1")
	if !ok {
		t.Fatal("the session store and the thread have no control project")
	}
	t.Logf("QA: the control project of the store %q and the thread %q is %q", "ns-1", "th-1", project)

	// The ledger of the project: a line, a copy of the managed directory
	// and the expectation of the thread.
	handle, err := fileversion.Open(ctx, repo)
	if err != nil {
		t.Fatalf("fileversion.Open: %v", err)
	}
	defer handle.Close()
	first := qaCommitNode(t, ctx, handle, "qa:node-1", fileversion.NodeRequest{
		NewLine: "main", Changes: []fileversion.Change{{Path: "a.txt", Src: fileversion.Source{Data: []byte("one")}}},
	})
	second := qaCommitNode(t, ctx, handle, "qa:node-2", fileversion.NodeRequest{
		Line: first.Line, Parent: first.ID,
		Changes: []fileversion.Change{{Path: "b.txt", Src: fileversion.Source{Data: []byte("two")}}},
	})
	registration, ok := registry.LookupRoot(work)
	if !ok {
		t.Fatal("the managed directory is not registered")
	}
	qaAppend(t, ctx, handle, "qa:project", &fileversion.ProjectOpenAsk{
		Project: "proj-1", MetaProjectID: "meta-1", ShortRadix: 36, ShortWidth: 6,
	}, &fileversion.ProjectOpenOut{AtUTCns: 1})
	qaAppend(t, ctx, handle, "qa:copy", &fileversion.CopyRegisterAsk{
		Project: "proj-1", CopyID: "copy-1", Registration: &registration,
		ScopeHash: "scope-1", Visibility: "online",
		InitialV:      fileversion.VersionRef{LineID: second.Line, NodeID: second.ID},
		BaselineImage: fileversion.NodeImage{Kind: "existing", NodeID: second.ID},
	}, &fileversion.CopyRegisterOut{
		AtUTCns: 2, NewCopyCodes: []uint64{1}, Generation: 1, CopyCode: 1,
		Node: second.ID, Line: second.Line,
	})
	qaAppend(t, ctx, handle, "qa:bind", &fileversion.BindAsk{
		Project: "proj-1",
		Effect: fileversion.BindEffect{
			Reason: "register", CopyID: "copy-1", NewR: registration, NewGeneration: 1,
			NewV:   fileversion.VersionRef{LineID: second.Line, NodeID: second.ID},
			Thread: fileversion.ThreadRef{StoreNamespace: "ns-1", ThreadID: "th-1"},
			ExpectedAfter: fileversion.Expectation{
				CopyID: "copy-1", ExpectedLine: second.Line,
				ExpectedGeneration: 1, AnchorNode: second.ID,
			},
		},
	}, &fileversion.BindOut{AtUTCns: 3, Generation: 1})

	// The binding is transferred to another line.
	workspace, err := fileversion.OpenWorkspace(ctx, fileversion.WorkspaceConfig{
		RepositoryPath:   repo,
		RootRegistryPath: registryPath,
		WorkspacePath:    work,
		Project:          "proj-1",
		StoreNamespace:   "ns-1",
		ThreadID:         "th-1",
	})
	if err != nil {
		t.Fatalf("fileversion.OpenWorkspace: %v", err)
	}
	defer workspace.Close()
	other := qaCommitNode(t, ctx, handle, "qa:node-3", fileversion.NodeRequest{
		NewLine: "other", Parent: second.ID,
		Changes: []fileversion.Change{{Path: "c.txt", Src: fileversion.Source{Data: []byte("three")}}},
	})
	result, err := workspace.TransferBinding(ctx, fileversion.BindingTransfer{
		Project: "proj-1", CopyID: "copy-1",
		Thread:       fileversion.ThreadRef{StoreNamespace: "ns-1", ThreadID: "th-1"},
		Cause:        fileversion.BindCauseLineSwitch,
		Expectation:  fileversion.Expectation{CopyID: "copy-1", ExpectedLine: second.Line, ExpectedGeneration: 1},
		Registration: registration,
		Version:      fileversion.VersionRef{LineID: other.Line, NodeID: other.ID},
		Operation:    "qa:bind:switch",
	})
	if err != nil {
		t.Fatalf("TransferBinding: %v", err)
	}
	t.Logf("QA: the binding of the copy %q moved to the line %v, the generation is %d",
		"copy-1", other.Line, result.Generation)

	// The session is closed and reopened after the transfer.
	if err := session.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := owned.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	again, err := OwnStore(ctx, StoreConfig{
		Namespace:     "ns-1",
		OwnershipRoot: storeRoot,
		Open: func(ctx context.Context) (DurableStore, error) {
			return newQAStore(storeRoot)
		},
	})
	if err != nil {
		t.Fatalf("OwnStore after the release: %v", err)
	}
	defer again.Release()
	reopened, err := Open(ctx, Config{
		RepositoryPath:   repo,
		RootRegistryPath: registryPath,
		WorkspacePath:    work,
		Project:          "proj-1",
		CopyID:           "copy-1",
		ThreadID:         "th-1",
		Store:            again,
		Provider:         qaProvider(),
	})
	if err != nil {
		t.Fatalf("Open after the transfer: %v", err)
	}
	defer reopened.Close(ctx)
	status, err := reopened.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	t.Logf("QA: the reopened session sees the copy %q at the generation %d on the line %v",
		status.Copy, status.Generation, status.Line)
	if status.Generation != 2 {
		t.Fatalf("the reopened session sees the generation %d, want 2", status.Generation)
	}
}

// qaAppend appends one typed record and fails the test on any error.
func qaAppend(t *testing.T, ctx context.Context, store *fileversion.Store, op string,
	ask fileversion.RecordAsk, out fileversion.RecordOut) {
	t.Helper()
	if _, _, err := store.AppendOperation(ctx, op, ask, out); err != nil {
		t.Fatalf("AppendOperation %s: %v", op, err)
	}
}

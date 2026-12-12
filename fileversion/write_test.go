package fileversion

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The fixture of the write service.
//
// The fixture is one managed directory with a registered copy, an open
// obligation, a preparation that admits the writes and a seat on the copy.
// The repository holds one committed file, so the writes have a committed
// old state to compare with.

// writeOperation is the operation that owns the writes of the fixture.
const writeOperation OperationID = "op:prepare"

// writeFixture is the managed directory the write service works on.
type writeFixture struct {
	store     *Store
	workspace *Workspace
	seat      *Seat
	events    *writeEvents
	root      string
	repo      string
	copyID    string
	operation OperationID
	grant     Grant
}

// newWriteFixture builds the fixture with the recording seams installed.
func newWriteFixture(t *testing.T) *writeFixture {
	t.Helper()
	if !platformSupported() {
		if os.Getenv("FILEVERSION_CERTIFY") == "1" {
			t.Fatal("the write service needs the file lock of Linux")
		}
		t.Skip("repository locking unavailable")
	}
	events := &writeEvents{events: map[string]bool{}}
	installWriteRecorder(t, events)
	disk := &recordingFS{fsys: osFS{}, events: events}
	s := createLogRepoAt(t, disk, filepath.Join(t.TempDir(), "repo"))
	first := commitNode(t, s, "op:node-1", NodeRequest{
		NewLine: "main", Changes: []Change{blobChange("a.txt", "one", 0o644)},
	})
	second := commitNode(t, s, "op:node-2", NodeRequest{
		Line: first.Line, Parent: first.ID, Changes: []Change{blobChange("a.txt", "two", 0o644)},
	})
	nodes := &operationFixture{
		store: s, root: s.root, first: first, second: second,
		treeFirst: nodeTreeHash(t, s, first.ID), treeSecond: nodeTreeHash(t, s, second.ID),
		copyID: "copy-1", obligation: "ob-1",
	}
	root := filepath.Join(t.TempDir(), "work")
	requireOK(t, os.Mkdir(root, 0o755))
	registryPath := filepath.Join(t.TempDir(), "roots.json")
	registry, err := OpenRootRegistry(registryPath)
	requireOK(t, err)
	registration, err := registry.RegisterRoot(t.Context(), root)
	requireOK(t, err)
	appendRecord(t, s, "op:project", &ProjectOpenAsk{
		Project: operationProject, MetaProjectID: "meta-1", ShortRadix: 36, ShortWidth: 6,
	}, &ProjectOpenOut{AtUTCns: 1})
	appendRecord(t, s, "op:copy", &CopyRegisterAsk{
		Project:       operationProject,
		CopyID:        "copy-1",
		Registration:  &registration,
		ScopeHash:     "scope-1",
		Visibility:    "online",
		InitialV:      VersionRef{LineID: second.Line, NodeID: second.ID},
		BaselineImage: NodeImage{Kind: "existing", NodeID: second.ID, Tree: nodes.treeSecond},
	}, &CopyRegisterOut{
		AtUTCns: 2, NewCopyCodes: []uint64{1}, Generation: 1, CopyCode: 1,
		Node: second.ID, Line: second.Line,
	})
	appendRecord(t, s, "op:bind", &BindAsk{
		Project: operationProject,
		Effect: BindEffect{
			Reason: "register", CopyID: "copy-1", NewR: registration, NewGeneration: 1,
			NewV:   VersionRef{LineID: second.Line, NodeID: second.ID},
			Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
			ExpectedAfter: Expectation{
				CopyID: "copy-1", ExpectedLine: second.Line,
				ExpectedGeneration: 1, AnchorNode: second.ID,
			},
		},
	}, &BindOut{AtUTCns: 3, Generation: 1})
	requireOK(t, registry.RegisterCopy(t.Context(), registration.RegistrationID, "copy-1"))
	nodes.openObligation(t)
	prepared := nodes.preparedAskWith(nodes.first.ID, nodes.treeFirst)
	prepared.Grant.ExpiryUTCns = time.Now().Add(time.Hour).UnixNano()
	appendRecord(t, s, string(writeOperation), prepared, &PreparedOut{
		AtUTCns: 4, SpareLine: 900, Node: nodes.first.ID,
	})
	workspace, err := OpenWorkspace(t.Context(), WorkspaceConfig{
		RepositoryPath:   s.root,
		Options:          []Option{withFS(disk)},
		RootRegistryPath: registryPath,
		WorkspacePath:    root,
		Project:          operationProject,
		StoreNamespace:   "ns",
		ThreadID:         "th-1",
	})
	requireOK(t, err)
	t.Cleanup(func() { _ = workspace.Close() })
	seat, err := workspace.Acquire(t.Context(), AdmissionRequest{
		CopyID: "copy-1", Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Mode: "write",
	})
	requireOK(t, err)
	t.Cleanup(func() { _ = seat.Release(t.Context()) })
	return &writeFixture{
		store: s, workspace: workspace, seat: seat, events: events,
		root: root, repo: s.root, copyID: "copy-1",
		operation: writeOperation, grant: prepared.Grant,
	}
}

// copyState returns the copy state of the fixture.
func (f *writeFixture) copyState() CopyState {
	return CopyState{CopyID: f.copyID, Generation: 1}
}

// put writes a file of the managed directory, so a test can set up the
// live state the write service compares with.
func (f *writeFixture) put(t *testing.T, name, content string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(f.root, filepath.FromSlash(name))
	requireOK(t, os.MkdirAll(filepath.Dir(path), 0o755))
	requireOK(t, os.WriteFile(path, []byte(content), mode))
}

// read reads a file of the managed directory.
func (f *writeFixture) read(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, filepath.FromSlash(name)))
	requireOK(t, err)
	return string(data)
}

// exists reports whether a path of the managed directory is there.
func (f *writeFixture) exists(t *testing.T, name string) bool {
	t.Helper()
	_, err := os.Lstat(filepath.Join(f.root, filepath.FromSlash(name)))
	return err == nil
}

// readForUpdate reads a path and returns the credential of the read.
func (f *writeFixture) readForUpdate(t *testing.T, name string) ReadCredential {
	t.Helper()
	read, err := f.workspace.ReadForUpdate(t.Context(), f.seat, UpdateRequest{
		Path: name, Copy: f.copyState(),
	})
	requireOK(t, err)
	return read.Credential
}

// absentCredential builds a credential that stands for a path that was
// not there.
func (f *writeFixture) absentCredential(path string) ReadCredential {
	return ReadCredential{
		ReadID: "read-absent", Copy: f.copyState(), Path: path,
		State: FileState{Type: fileTypeAbsent},
	}
}

// row returns an approved row for a path.
func (f *writeFixture) row(path string, actions []string, expected FileState, readID string) PlanRow {
	return PlanRow{
		Path: path, AllowedActions: actions, ExpectedF: expected,
		MaxNewBytes: 1 << 20, ReadID: readID,
	}
}

// request builds a write request from a credential and a row.
func (f *writeFixture) request(ordinal uint64, row PlanRow, read ReadCredential, data string, mode uint32) WriteRequest {
	return WriteRequest{
		Operation: f.operation, Ordinal: ordinal, Row: row, Read: read, Grant: f.grant,
		Limits: CaptureLimits{MaxPaths: 16, MaxWrites: 16, MaxFileBytes: 1 << 20},
		Data:   []byte(data), Mode: mode,
	}
}

// TestWriteServiceVerifiesCreateReplaceDelete writes a file, replaces a
// committed file and removes it. Every write is verified, and the receipt
// is fetched by the operation and the ordinal, also after the repository
// was reopened.
func TestWriteServiceVerifiesCreateReplaceDelete(t *testing.T) {
	f := newWriteFixture(t)
	read := f.readForUpdate(t, "new.txt")
	row := f.row("new.txt", []string{"create"}, read.State, read.ReadID)
	receipt, err := f.workspace.Create(t.Context(), f.seat, f.request(1, row, read, "hello", 0o644))
	requireOK(t, err)
	if !receipt.Verified() {
		t.Fatalf("the create was not verified: %+v", receipt)
	}
	if got := f.read(t, "new.txt"); got != "hello" {
		t.Fatalf("the live file holds %q, want the written bytes", got)
	}
	f.put(t, "a.txt", "two", 0o644)
	live := f.readForUpdate(t, "a.txt")
	replaceRow := f.row("a.txt", []string{"replace"}, live.State, live.ReadID)
	receipt, err = f.workspace.Replace(t.Context(), f.seat, f.request(2, replaceRow, live, "three", 0o644))
	requireOK(t, err)
	if !receipt.Verified() {
		t.Fatalf("the replace was not verified: %+v", receipt)
	}
	if got := f.read(t, "a.txt"); got != "three" {
		t.Fatalf("the live file holds %q, want the written bytes", got)
	}
	after := f.readForUpdate(t, "new.txt")
	deleteRow := f.row("new.txt", []string{"delete"}, after.State, after.ReadID)
	receipt, err = f.workspace.Delete(t.Context(), f.seat, f.request(3, deleteRow, after, "", 0))
	requireOK(t, err)
	if !receipt.Verified() {
		t.Fatalf("the delete was not verified: %+v", receipt)
	}
	if receipt.New == nil || receipt.New.Type != fileTypeAbsent {
		t.Fatalf("the receipt of the delete holds %+v, want an absent state", receipt.New)
	}
	if f.exists(t, "new.txt") {
		t.Fatal("the file is still there")
	}
	written := map[uint64]string{1: "new.txt", 2: "a.txt", 3: "new.txt"}
	for _, ordinal := range []uint64{1, 2, 3} {
		stored, found, err := f.workspace.WriteReceiptAt(t.Context(), f.operation, ordinal)
		requireOK(t, err)
		if !found {
			t.Fatalf("the receipt of the write %d is missing", ordinal)
		}
		if !stored.Verified() {
			t.Fatalf("the receipt of the write %d says %q", ordinal, stored.Status)
		}
		if stored.Path != written[ordinal] {
			t.Fatalf("the receipt of the write %d names %q, want %q", ordinal, stored.Path, written[ordinal])
		}
	}
	// The receipt survives a reopen: the log holds it.
	second := reopen(t, &operationFixture{store: f.store, root: f.repo})
	var ask *ActualWriteAsk
	requireOK(t, second.withReadIndex(t.Context(), func(idx *index) error {
		got, ok := receiptOf(idx, f.operation, 2)
		if ok {
			ask = got
		}
		return nil
	}))
	if ask == nil {
		t.Fatal("the receipt of the write is not in the reopened log")
	}
	if ask.Status != writeStatusVerified {
		t.Fatalf("the reopened receipt says %q", ask.Status)
	}
	var intent *intentState
	requireOK(t, second.withReadIndex(t.Context(), func(idx *index) error {
		intent = idx.ext.intents[intentKey(string(f.operation), 2)]
		return nil
	}))
	if intent == nil {
		t.Fatal("the intent of the write is not in the reopened log")
	}
}

package fileversion

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The fixture of the capture lane.
//
// The fixture is one managed directory with a registered copy, an open
// obligation, a seat on the copy and a committed file the live tree
// holds. The grant is bound to one request attempt and one set of
// copied arguments, and the plan carries the digest the grant covers.

// captureOperation is the operation that owns the capture of the fixture.
const captureOperation OperationID = "op:capture"

// captureFixture is the managed directory the capture lane works on.
type captureFixture struct {
	store      *Store
	workspace  *Workspace
	seat       *Seat
	root       string
	repo       string
	copyID     string
	registID   string
	operation  OperationID
	obligation ObligationID
	line       LineID
	node       NodeID
	tree       string
	grant      Grant
	call       ToolCall
	plan       PlanSeal
	rows       []PlanRow
}

// newCaptureFixture builds the fixture.
func newCaptureFixture(t *testing.T) *captureFixture {
	t.Helper()
	if !platformSupported() {
		if os.Getenv("FILEVERSION_CERTIFY") == "1" {
			t.Fatal("the capture lane needs the file lock of Linux")
		}
		t.Skip("repository locking unavailable")
	}
	s := logRepo(t, osFS{})
	first := commitNode(t, s, "op:node-1", NodeRequest{
		NewLine: "main", Changes: []Change{blobChange("a.txt", "one", 0o644)},
	})
	second := commitNode(t, s, "op:node-2", NodeRequest{
		Line: first.Line, Parent: first.ID, Changes: []Change{blobChange("a.txt", "two", 0o644)},
	})
	root := filepath.Join(t.TempDir(), "work")
	requireOK(t, os.Mkdir(root, 0o755))
	requireOK(t, os.WriteFile(filepath.Join(root, "a.txt"), []byte("two"), 0o644))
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
		BaselineImage: NodeImage{Kind: "existing", NodeID: second.ID, Tree: nodeTreeHash(t, s, second.ID)},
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
	appendRecord(t, s, "op:obligation", &ObligationOpenAsk{
		Project:          operationProject,
		Obligation:       "ob-1",
		Thread:           ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
		Copy:             CopyState{CopyID: "copy-1", Generation: 1},
		Version:          VersionRef{LineID: second.Line, NodeID: second.ID},
		Owner:            Owner{HolderID: "holder-1", ClaimEpoch: 1},
		Mode:             "managed",
		ThreadHeadBefore: VersionRef{LineID: second.Line, NodeID: second.ID},
		PrepareOp:        "op:prepare",
		SaveOp:           "op:save",
		InputPrefix:      "hello",
	}, &ObligationOpenOut{AtUTCns: 4, NewRunNos: []uint64{1}, HostRunNo: 1, Node: second.ID})
	workspace, err := OpenWorkspace(t.Context(), WorkspaceConfig{
		RepositoryPath:   s.root,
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
	f := &captureFixture{
		store: s, workspace: workspace, seat: seat, root: root, repo: s.root,
		copyID: "copy-1", registID: registration.RegistrationID,
		operation: captureOperation, obligation: "ob-1",
		line: second.Line, node: second.ID, tree: nodeTreeHash(t, s, second.ID),
	}
	f.rows = []PlanRow{{
		Path: "a.txt", AllowedActions: []string{"replace"},
		ExpectedF:   FileState{Type: fileTypeRegular, Blob: blobPtr(contentHash([]byte("two")).String()), Size: 3, Mode: 0o644},
		MaxNewBytes: 1 << 20,
	}}
	f.plan = PlanSeal{
		PlanID: "plan-1", PartCount: 1, RowCount: uint64(len(f.rows)),
		Digest: planPartDigest(f.rows),
	}
	f.call = ToolCall{
		Request:         RequestAttempt{HostRunNo: 1, Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Round: 1, Attempt: 1},
		DispatchOrdinal: 1, CallID: "call-1", RegistrationID: "reg-1",
		ToolName: "edit", ArgsByteLength: 3, ArgsSHA256: "args-1",
	}
	f.grant = Grant{
		GrantID: "grant-1", Request: f.call.Request, RegistrationID: "reg-1",
		ArgsByteLength: f.call.ArgsByteLength, ArgsSHA256: f.call.ArgsSHA256,
		SourceC: f.copyState(), SourceV: VersionRef{LineID: f.line, NodeID: f.node},
		PlanOrScopeDigest: f.plan.Digest, ExpiryUTCns: time.Now().Add(time.Hour).UnixNano(),
	}
	return f
}

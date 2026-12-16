package fileversion

// The tests of the savepoint frame of a managed run.
//
// The frame closes a duty: it installs the pair of the round, advances the
// ordinary binding, clears the dirty versions that match and closes the
// duty. A stale completion releases nothing, a moved head is retained for
// an explicit decision, and the retry of a matched savepoint returns the
// original receipt.

import (
	"fmt"
	"slices"
	"testing"
)

// savepointFixture is a workspace with an open duty whose run entered the
// session and exited.
type savepointFixture struct {
	*workspaceFixture
	obligation ObligationID
	owner      Owner
	state      CopyState
	base       VersionRef
	runNo      uint64
}

// newSavepointFixture builds the fixture.
func newSavepointFixture(t *testing.T) *savepointFixture {
	t.Helper()
	f := newWorkspaceFixture(t)
	state := CopyState{
		CopyID:         "copy-1",
		RegistrationID: f.workspace.Registration().RegistrationID,
		Generation:     1,
	}
	thread := ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}
	seat, err := f.workspace.Acquire(t.Context(), AdmissionRequest{
		CopyID: "copy-1", Thread: thread, Mode: "write",
	})
	requireOK(t, err)
	base := VersionRef{LineID: f.line, NodeID: f.node}
	owner := Owner{HolderID: "holder-1", ClaimEpoch: 1}
	duty, err := f.workspace.BeginRun(t.Context(), RunObligationRequest{
		Operation: "op:ob-save", Seat: seat, Obligation: "ob-save",
		Thread: thread, Copy: state, Version: base, Owner: owner, Mode: "managed",
		ThreadHead: base, PrepareOp: OpeningOperation("ob-save"), SaveOp: SaveOperation("ob-save"),
	})
	requireOK(t, err)
	_, err = f.workspace.RecordExecution(t.Context(), ExecutionRecord{
		Operation: "op:ob-save:established", Obligation: duty.Obligation, Kind: "established",
		Owner: owner, Start: duty.Start, Witness: "directRequest", KernelRunID: "run-1",
	})
	requireOK(t, err)
	_, err = f.workspace.RecordExecution(t.Context(), ExecutionRecord{
		Operation: "op:ob-save:exit", Obligation: duty.Obligation, Kind: "exit",
		Owner: owner, ExitClass: "completed", LastC: state,
	})
	requireOK(t, err)
	return &savepointFixture{
		workspaceFixture: f, obligation: duty.Obligation, owner: owner,
		state: state, base: base, runNo: duty.HostRunNo,
	}
}

// request is the savepoint of the fixture's round.
func (f *savepointFixture) request() Savepoint {
	return Savepoint{
		Operation:   "op:ob-save:finish",
		Obligation:  f.obligation,
		Owner:       f.owner,
		LastC:       f.state,
		SaveOp:      SaveOperation(f.obligation),
		OpeningNode: f.base.NodeID,
		BaseNode:    f.base.NodeID,
		Node:        f.base.NodeID,
		Line:        f.base.LineID,
		Window:      ScanWindow{Attempt: 2, StartUTCns: 20, EndUTCns: 21, ElapsedNS: 1},
		Binding: &BindEffect{
			Reason:        "savepoint",
			CopyID:        f.state.CopyID,
			NewR:          f.workspace.Registration(),
			NewGeneration: f.state.Generation,
			NewV:          f.base,
			Thread:        ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
			ExpectedAfter: Expectation{
				CopyID: f.state.CopyID, ExpectedLine: f.base.LineID,
				ExpectedGeneration: f.state.Generation, AnchorNode: f.base.NodeID,
			},
		},
		Generation: f.state.Generation,
	}
}

// attachProgram attaches a resident program to a boundary duty of the
// round.
func (f *savepointFixture) attachProgram(t *testing.T) {
	t.Helper()
	thread := ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}
	appendRecord(t, f.store, "op:boundary", &BoundaryOpenAsk{
		Project: operationProject, Obligation: "ob-boundary", ParentO: &f.obligation,
		Purpose: "manualSave", Copy: f.state, Version: f.base,
		Thread: &thread, Owner: f.owner, SaveOp: "op:save", LoadOp: "op:load",
	}, &BoundaryOpenOut{AtUTCns: 10, HostRunNo: f.runNo})
	appendRecord(t, f.store, "op:attach", &ProgramAttachAsk{
		Project: operationProject, Obligation: "ob-boundary", Copy: f.state,
		Program: Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
		State:   programStateClean, PairedNode: &f.base.NodeID, PairedTree: f.tree,
	}, &ProgramAttachOut{AtUTCns: 11})
}

// bumpDirty marks one version of the duty dirty.
func (f *savepointFixture) bumpDirty(t *testing.T, version uint64) {
	t.Helper()
	appendRecord(t, f.store, "op:dirty:"+fmt.Sprint(version), &DirtyBumpAsk{
		Project: operationProject, Obligation: f.obligation, CausingOp: "op:cause", Copy: f.state,
		Program:         Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
		PreviousVersion: version - 1, NewVersion: version,
	}, &DirtyBumpOut{AtUTCns: 12})
}

// receipt builds the receipt of a verified save of one dirty version.
//
// The receipt names the program of the duty and the tree of its complete
// export: the paired commit checks the cleared versions against it.
func (f *savepointFixture) receipt(version uint64) ProgramReceipt {
	return ProgramReceipt{
		Credential: ProgramCredential{
			CredentialID: "cred-1", Project: operationProject, Copy: f.state,
			HostRunNo: f.runNo, OperationID: "op:attempt",
			Program:      Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
			DirtyVersion: version,
		},
		Action:                     "export",
		ActualInstanceID:           "prog-1",
		ActualEngineeringProjectID: "eng-1",
		ActualDirtyVersion:         version,
		Outcome:                    "complete",
		FilesTree:                  f.tree,
		ActualHash:                 f.tree,
	}
}

// openDuties lists the duties the ledger holds.
func (f *savepointFixture) openDuties(t *testing.T) []ObligationSummary {
	t.Helper()
	ledger, err := f.workspace.ReadLedger(t.Context())
	requireOK(t, err)
	return ledger.Obligations
}

// copyNode returns the node the copy of the fixture shows.
func (f *savepointFixture) copyNode(t *testing.T) NodeID {
	t.Helper()
	ledger, err := f.workspace.ReadLedger(t.Context())
	requireOK(t, err)
	for _, copy := range ledger.Copies {
		if copy.CopyID == f.state.CopyID {
			return copy.Node
		}
	}
	t.Fatal("the copy of the fixture is not registered")
	return 0
}

// programDirty returns the dirty state of the attached program.
func (f *savepointFixture) programDirty(t *testing.T) ProgramDirtyState {
	t.Helper()
	ledger, err := f.workspace.ReadLedger(t.Context())
	requireOK(t, err)
	for _, program := range ledger.Programs {
		if program.InstanceID == "prog-1" {
			return program.Dirty
		}
	}
	t.Fatal("the program of the fixture is not attached")
	return ProgramDirtyState{}
}

// TestStaleCompletionReleasesNothing checks that a stale completion
// releases nothing.
//
// The completion of a holder that does not own the duty any more is
// stale: it closes no duty, it clears no dirty version and it moves no
// binding.
func TestStaleCompletionReleasesNothing(t *testing.T) {
	f := newSavepointFixture(t)
	f.attachProgram(t)
	f.bumpDirty(t, 2)
	// The duty is taken over: the completion of the previous holder is
	// stale from now on.
	requireOK(t, f.workspace.ClaimObligation(t.Context(), ClaimObligationRequest{
		Operation: "op:claim", Obligation: f.obligation, Copy: f.state,
		PreviousOwner: f.owner, NewOwner: Owner{HolderID: "holder-2", ClaimEpoch: 2},
	}))
	outcome, err := f.workspace.Savepoint(t.Context(), f.request())
	if err == nil {
		t.Fatalf("the stale completion saved the duty: %v", outcome)
	}
	if !slices.ContainsFunc(f.openDuties(t), func(duty ObligationSummary) bool {
		return duty.Obligation == f.obligation
	}) {
		t.Fatal("the stale completion closed the duty")
	}
	if state := f.programDirty(t); !slices.Contains(state.Outstanding, 2) {
		t.Fatalf("the stale completion cleared the dirty version: %v", state)
	}
	if node := f.copyNode(t); node != f.base.NodeID {
		t.Fatalf("the copy shows the node %v, want %v", node, f.base.NodeID)
	}
}

// TestMovedHeadAtSaveBoundaryRetained checks that a moved line head is
// retained for an explicit decision.
//
// The head of the line moved past the node the round produced: the
// savepoint installs nothing and the copy keeps the node it shows.
func TestMovedHeadAtSaveBoundaryRetained(t *testing.T) {
	f := newSavepointFixture(t)
	// Another holder advances the head of the line.
	other := commitNode(t, f.store, "op:other", NodeRequest{
		Line: f.line, Parent: f.node, Changes: []Change{blobChange("b.txt", "other", 0o644)},
	})
	request := f.request()
	outcome, err := f.workspace.Savepoint(t.Context(), request)
	if err == nil {
		t.Fatalf("the savepoint overwrote the moved head %v: %v", other.ID, outcome)
	}
	if !slices.ContainsFunc(f.openDuties(t), func(duty ObligationSummary) bool {
		return duty.Obligation == f.obligation
	}) {
		t.Fatal("the savepoint closed the duty of the moved head")
	}
	if node := f.copyNode(t); node != f.base.NodeID {
		t.Fatalf("the copy shows the node %v, want %v", node, f.base.NodeID)
	}
}

// TestMatchedSavepointRetryReturnsOriginalReceipt checks the retry of a
// matched savepoint.
//
// The retry returns the original receipt: it installs nothing and it
// clears no newer dirty version.
func TestMatchedSavepointRetryReturnsOriginalReceipt(t *testing.T) {
	f := newSavepointFixture(t)
	f.attachProgram(t)
	f.bumpDirty(t, 2)
	request := f.request()
	request.Program = []ProgramReceipt{f.receipt(2)}
	request.Cleared = []uint64{2}
	first, err := f.workspace.Savepoint(t.Context(), request)
	requireOK(t, err)
	if !first.Saved {
		t.Fatal("the savepoint was not saved")
	}
	// A newer dirty version appears after the savepoint, and the head of
	// the line moves on: the completion of the round is stale, but the
	// retry of the matched savepoint still answers with its receipt.
	f.bumpDirty(t, 3)
	commitNode(t, f.store, "op:later", NodeRequest{
		Line: f.line, Parent: f.base.NodeID, Changes: []Change{blobChange("b.txt", "later", 0o644)},
	})
	second, err := f.workspace.Savepoint(t.Context(), request)
	requireOK(t, err)
	if second.Node != first.Node || second.Line != first.Line || second.Generation != first.Generation {
		t.Fatalf("the retry returned %v, want %v", second, first)
	}
	state := f.programDirty(t)
	if !slices.Contains(state.Outstanding, 3) {
		t.Fatalf("the retry cleared the newer dirty version: %v", state)
	}
	if slices.Contains(state.Outstanding, 2) {
		t.Fatalf("the retry left the cleared version dirty: %v", state)
	}
}

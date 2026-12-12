package fileversion

// The tests of the binding transfer. The transfer is checked against the
// ledger of a real workspace: the copy, the thread expectation and the
// root registrations all come from the records of the repository.

import (
	"errors"
	"testing"
)

// transferOf builds a transfer of the fixture's copy.
func transferOf(t *testing.T, f *workspaceFixture, cause string, version VersionRef, expectation Expectation) BindingTransfer {
	t.Helper()
	return BindingTransfer{
		Project:      operationProject,
		CopyID:       "copy-1",
		Thread:       ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
		Cause:        cause,
		Expectation:  expectation,
		Registration: f.workspace.Registration(),
		Version:      version,
		Operation:    OperationID("op:bind:" + cause),
	}
}

// copyOf returns the state of a copy in the ledger of a workspace.
func copyOf(t *testing.T, f *workspaceFixture, copyID string) CopySummary {
	t.Helper()
	ledger, err := f.workspace.ReadLedger(t.Context())
	requireOK(t, err)
	for _, copy := range ledger.Copies {
		if copy.CopyID == copyID {
			return copy
		}
	}
	t.Fatalf("the copy %q is not in the ledger", copyID)
	return CopySummary{}
}

// threadOf returns the expectation of a thread in the ledger.
func threadOf(t *testing.T, f *workspaceFixture, threadID string) Expectation {
	t.Helper()
	ledger, err := f.workspace.ReadLedger(t.Context())
	requireOK(t, err)
	for _, thread := range ledger.Threads {
		if thread.ThreadID == threadID {
			return thread.Expectation
		}
	}
	t.Fatalf("the thread %q has no expectation", threadID)
	return Expectation{}
}

// TestBindGenerationBumpsOnce checks the generation rule: a line switch
// grows the generation exactly once, and adopting the generation the copy
// is already at keeps it.
func TestBindGenerationBumpsOnce(t *testing.T) {
	f := newWorkspaceFixture(t)
	other := commitNode(t, f.store, "op:node-3", NodeRequest{
		NewLine: "other", Parent: f.node, Changes: []Change{blobChange("b.txt", "three", 0o644)},
	})
	result, err := f.workspace.TransferBinding(t.Context(), transferOf(t, f, BindCauseLineSwitch,
		VersionRef{LineID: other.Line, NodeID: other.ID},
		Expectation{CopyID: "copy-1", ExpectedLine: f.line, ExpectedGeneration: 1, AnchorNode: f.node}))
	requireOK(t, err)
	if result.Generation != 2 {
		t.Fatalf("the line switch installed the generation %d, want 2", result.Generation)
	}
	if copy := copyOf(t, f, "copy-1"); copy.Generation != 2 {
		t.Fatalf("the copy is at the generation %d, want 2", copy.Generation)
	}
	if copy := copyOf(t, f, "copy-1"); copy.Line != other.Line {
		t.Fatalf("the copy is on the line %v, want %v", copy.Line, other.Line)
	}

	adopt, err := f.workspace.TransferBinding(t.Context(), transferOf(t, f, BindCauseAdopt,
		VersionRef{LineID: other.Line, NodeID: other.ID},
		Expectation{CopyID: "copy-1", ExpectedLine: other.Line, ExpectedGeneration: 2, AnchorNode: other.ID}))
	requireOK(t, err)
	if adopt.Generation != 2 {
		t.Fatalf("the adopt installed the generation %d, want 2", adopt.Generation)
	}
	if copy := copyOf(t, f, "copy-1"); copy.Generation != 2 {
		t.Fatalf("the adopt left the copy at the generation %d, want 2", copy.Generation)
	}
}

// TestBindSurvivesAReopen checks that the transfer is durable: the
// reopened repository holds the new generation and the new expectation.
func TestBindSurvivesAReopen(t *testing.T) {
	f := newWorkspaceFixture(t)
	other := commitNode(t, f.store, "op:node-3", NodeRequest{
		NewLine: "other", Parent: f.node, Changes: []Change{blobChange("b.txt", "three", 0o644)},
	})
	_, err := f.workspace.TransferBinding(t.Context(), transferOf(t, f, BindCauseLineSwitch,
		VersionRef{LineID: other.Line, NodeID: other.ID},
		Expectation{CopyID: "copy-1", ExpectedLine: f.line, ExpectedGeneration: 1, AnchorNode: f.node}))
	requireOK(t, err)

	reopened, err := Open(t.Context(), f.repo)
	requireOK(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	requireOK(t, reopened.refresh())
	state, ok := reopened.idx.ext.copies["copy-1"]
	if !ok {
		t.Fatal("the reopened repository has no copy \"copy-1\"")
	}
	if state.Generation != 2 {
		t.Fatalf("the reopened copy is at the generation %d, want 2", state.Generation)
	}
	if state.Line != other.Line {
		t.Fatalf("the reopened copy is on the line %v, want %v", state.Line, other.Line)
	}
	expectation, ok := reopened.idx.ext.threads[threadKey(ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"})]
	if !ok {
		t.Fatal("the reopened repository has no expectation for the thread \"th-1\"")
	}
	if expectation.ExpectedGeneration != 2 || expectation.ExpectedLine != other.Line {
		t.Fatalf("the reopened expectation is generation %d on line %v, want 2 on %v",
			expectation.ExpectedGeneration, expectation.ExpectedLine, other.Line)
	}
}

// TestBindChecksThreadExpectation checks that a transfer whose expectation
// does not hold installs nothing.
func TestBindChecksThreadExpectation(t *testing.T) {
	f := newWorkspaceFixture(t)
	_, err := f.workspace.TransferBinding(t.Context(), transferOf(t, f, BindCauseLineSwitch,
		VersionRef{LineID: f.line, NodeID: f.node},
		Expectation{CopyID: "copy-1", ExpectedLine: f.line, ExpectedGeneration: 7}))
	if !errors.Is(err, ErrGenerationChanged) {
		t.Fatalf("the stale expectation returned %v, want ErrGenerationChanged", err)
	}
	_, err = f.workspace.TransferBinding(t.Context(), BindingTransfer{
		Project:      operationProject,
		CopyID:       "copy-1",
		Thread:       ThreadRef{StoreNamespace: "ns", ThreadID: "th-9"},
		Cause:        BindCauseLineSwitch,
		Expectation:  Expectation{CopyID: "copy-1", ExpectedLine: f.line, ExpectedGeneration: 1},
		Registration: f.workspace.Registration(),
		Version:      VersionRef{LineID: f.line, NodeID: f.node},
		Operation:    "op:bind:unknown-thread",
	})
	if !errors.Is(err, ErrBindingConfirmationRequired) {
		t.Fatalf("the thread without an expectation returned %v, want ErrBindingConfirmationRequired", err)
	}
	if copy := copyOf(t, f, "copy-1"); copy.Generation != 1 {
		t.Fatalf("the refused transfer left the copy at the generation %d, want 1", copy.Generation)
	}
}

// TestBindDoesNotRewriteAnotherThread checks that the progress of one
// thread leaves the stale expectation of another thread alone.
func TestBindDoesNotRewriteAnotherThread(t *testing.T) {
	f := newWorkspaceFixture(t)
	appendRecord(t, f.store, "op:bind:second-thread", &BindAsk{
		Project: operationProject,
		Effect: BindEffect{
			Reason: "register", CopyID: "copy-1", NewR: f.workspace.Registration(),
			NewGeneration: 1, NewV: VersionRef{LineID: f.line, NodeID: f.node},
			Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-2"},
			ExpectedAfter: Expectation{
				CopyID: "copy-1", ExpectedLine: f.line,
				ExpectedGeneration: 1, AnchorNode: f.node,
			},
		},
	}, &BindOut{AtUTCns: 4, Generation: 1})

	other := commitNode(t, f.store, "op:node-3", NodeRequest{
		NewLine: "other", Parent: f.node, Changes: []Change{blobChange("b.txt", "three", 0o644)},
	})
	_, err := f.workspace.TransferBinding(t.Context(), transferOf(t, f, BindCauseLineSwitch,
		VersionRef{LineID: other.Line, NodeID: other.ID},
		Expectation{CopyID: "copy-1", ExpectedLine: f.line, ExpectedGeneration: 1, AnchorNode: f.node}))
	requireOK(t, err)

	expectation := threadOf(t, f, "th-2")
	if expectation.ExpectedGeneration != 1 || expectation.ExpectedLine != f.line {
		t.Fatalf("the expectation of the second thread is generation %d on line %v, want 1 on %v",
			expectation.ExpectedGeneration, expectation.ExpectedLine, f.line)
	}
	if moved := threadOf(t, f, "th-1"); moved.ExpectedGeneration != 2 {
		t.Fatalf("the expectation of the initiating thread is the generation %d, want 2",
			moved.ExpectedGeneration)
	}
}

// TestBindRefusesAnUnauthorizedCause checks that a cause outside the
// authorized set installs nothing.
func TestBindRefusesAnUnauthorizedCause(t *testing.T) {
	f := newWorkspaceFixture(t)
	_, err := f.workspace.TransferBinding(t.Context(), transferOf(t, f, "because",
		VersionRef{LineID: f.line, NodeID: f.node},
		Expectation{CopyID: "copy-1", ExpectedLine: f.line, ExpectedGeneration: 1}))
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("the unauthorized cause returned %v, want ErrInvalid", err)
	}
	if copy := copyOf(t, f, "copy-1"); copy.Generation != 1 {
		t.Fatalf("the refused transfer left the copy at the generation %d, want 1", copy.Generation)
	}
}

// TestBindVerifiesBothRootRegistrations checks that a transfer to a root
// the registry does not know is refused.
func TestBindVerifiesBothRootRegistrations(t *testing.T) {
	f := newWorkspaceFixture(t)
	other := commitNode(t, f.store, "op:node-3", NodeRequest{
		NewLine: "other", Parent: f.node, Changes: []Change{blobChange("b.txt", "three", 0o644)},
	})
	request := transferOf(t, f, BindCauseLineSwitch,
		VersionRef{LineID: other.Line, NodeID: other.ID},
		Expectation{CopyID: "copy-1", ExpectedLine: f.line, ExpectedGeneration: 1, AnchorNode: f.node})
	request.Registration = Registration{RegistrationID: "reg-unknown", CanonicalPath: "/nowhere"}
	_, err := f.workspace.TransferBinding(t.Context(), request)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("the unknown root returned %v, want ErrNotFound", err)
	}
	if copy := copyOf(t, f, "copy-1"); copy.Generation != 1 {
		t.Fatalf("the refused transfer left the copy at the generation %d, want 1", copy.Generation)
	}
}

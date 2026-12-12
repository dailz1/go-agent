package fileversion

// The tests of the run lane.
//
// The duty of a managed run is opened, established and closed through the
// ledger: the records are the truth about what the run did.

import (
	"errors"
	"testing"
)

// runSeat takes the seat of the copy of the fixture.
func runSeat(t *testing.T, f *workspaceFixture) *Seat {
	t.Helper()
	seat, err := f.workspace.Acquire(t.Context(), AdmissionRequest{
		CopyID: "copy-1",
		Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
	})
	requireOK(t, err)
	t.Cleanup(func() { _ = seat.Release(t.Context()) })
	return seat
}

// runCopyState returns the state of the copy of the fixture.
func runCopyState(f *workspaceFixture) CopyState {
	return CopyState{
		CopyID:         "copy-1",
		RegistrationID: f.workspace.Registration().RegistrationID,
		Generation:     1,
	}
}

// runAdmission returns the admission of one duty of the fixture.
func runAdmission(f *workspaceFixture, seat *Seat, name string) RunObligationRequest {
	return RunObligationRequest{
		Operation:   OperationID(name),
		Seat:        seat,
		Obligation:  ObligationID(name),
		Thread:      ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
		Copy:        runCopyState(f),
		Version:     VersionRef{LineID: f.line, NodeID: f.node},
		Owner:       Owner{HolderID: "holder-1", ClaimEpoch: 1},
		Mode:        "managed",
		ThreadHead:  VersionRef{LineID: f.line, NodeID: f.node},
		PrepareOp:   OperationID(name + ":opening"),
		SaveOp:      OperationID(name + ":save"),
		InputPrefix: "hello",
	}
}

// TestBeginRunOpensTheDuty checks that the admission allocates the host
// run number and that its retry returns the same duty.
func TestBeginRunOpensTheDuty(t *testing.T) {
	f := newWorkspaceFixture(t)
	seat := runSeat(t, f)
	duty, err := f.workspace.BeginRun(t.Context(), runAdmission(f, seat, "ob:one"))
	requireOK(t, err)
	if duty.HostRunNo != 1 {
		t.Fatalf("the duty holds the run number %d, want 1", duty.HostRunNo)
	}
	if duty.Start.Op != "ob:one" || duty.Start.Step != "obligation_open" {
		t.Fatalf("the duty holds the record reference %+v", duty.Start)
	}
	again, err := f.workspace.BeginRun(t.Context(), runAdmission(f, seat, "ob:one"))
	requireOK(t, err)
	if again.HostRunNo != duty.HostRunNo {
		t.Fatalf("the retry allocated the run number %d, want %d", again.HostRunNo, duty.HostRunNo)
	}
	other, err := f.workspace.BeginRun(t.Context(), runAdmission(f, seat, "ob:two"))
	requireOK(t, err)
	if other.HostRunNo != 2 {
		t.Fatalf("the second duty holds the run number %d, want 2", other.HostRunNo)
	}
}

// TestBeginRunRefusesABrokenAdmission checks the refusals of the
// admission.
func TestBeginRunRefusesABrokenAdmission(t *testing.T) {
	f := newWorkspaceFixture(t)
	seat := runSeat(t, f)
	broken := runAdmission(f, seat, "ob:one")
	broken.PrepareOp = broken.SaveOp
	if _, err := f.workspace.BeginRun(t.Context(), broken); !errors.Is(err, ErrInvalid) {
		t.Fatalf("the admission with one operation returned %v, want ErrInvalid", err)
	}
	broken = runAdmission(f, seat, "ob:one")
	broken.Seat = nil
	if _, err := f.workspace.BeginRun(t.Context(), broken); !errors.Is(err, ErrInvalid) {
		t.Fatalf("the admission without a seat returned %v, want ErrInvalid", err)
	}
	broken = runAdmission(f, seat, "ob:one")
	broken.Copy.Generation = 2
	if _, err := f.workspace.BeginRun(t.Context(), broken); !errors.Is(err, ErrGenerationChanged) {
		t.Fatalf("the admission with a stale generation returned %v, want ErrGenerationChanged", err)
	}
}

// TestRecordExecutionNeedsAWitness checks that the establishment needs one
// of the three witnesses and that the exit needs the establishment.
func TestRecordExecutionNeedsAWitness(t *testing.T) {
	f := newWorkspaceFixture(t)
	seat := runSeat(t, f)
	duty, err := f.workspace.BeginRun(t.Context(), runAdmission(f, seat, "ob:one"))
	requireOK(t, err)
	_, err = f.workspace.RecordExecution(t.Context(), ExecutionRecord{
		Operation: "ob:one:established", Obligation: duty.Obligation,
		Kind: "established", Owner: duty.Owner, Start: duty.Start,
		Witness: "guess", KernelRunID: "run-1",
	})
	if err == nil {
		t.Fatal("the establishment with an unknown witness was accepted")
	}
	_, err = f.workspace.RecordExecution(t.Context(), ExecutionRecord{
		Operation: "ob:one:exit", Obligation: duty.Obligation,
		Kind: "exit", Owner: duty.Owner, ExitClass: "completed", LastC: runCopyState(f),
	})
	if err == nil {
		t.Fatal("the exit of a duty without a run was accepted")
	}
	result, err := f.workspace.RecordExecution(t.Context(), ExecutionRecord{
		Operation: "ob:one:established", Obligation: duty.Obligation,
		Kind: "established", Owner: duty.Owner, Start: duty.Start,
		Witness: "directRequest", KernelRunID: "run-1",
	})
	requireOK(t, err)
	if !result.Established {
		t.Fatal("the establishment committed nothing")
	}
	result, err = f.workspace.RecordExecution(t.Context(), ExecutionRecord{
		Operation: "ob:one:exit", Obligation: duty.Obligation,
		Kind: "exit", Owner: duty.Owner, ExitClass: "completed", LastC: runCopyState(f),
	})
	requireOK(t, err)
	if !result.Exited {
		t.Fatal("the exit committed nothing")
	}
}

// TestTheHolderFenceKeepsTheOldHolderOut checks that the holder that lost
// the duty cannot finish it.
func TestTheHolderFenceKeepsTheOldHolderOut(t *testing.T) {
	f := newWorkspaceFixture(t)
	seat := runSeat(t, f)
	duty, err := f.workspace.BeginRun(t.Context(), runAdmission(f, seat, "ob:one"))
	requireOK(t, err)
	_, err = f.workspace.RecordExecution(t.Context(), ExecutionRecord{
		Operation: "ob:one:established", Obligation: duty.Obligation,
		Kind: "established", Owner: duty.Owner, Start: duty.Start,
		Witness: "directRequest", KernelRunID: "run-1",
	})
	requireOK(t, err)
	requireOK(t, f.workspace.ClaimObligation(t.Context(), ClaimObligationRequest{
		Operation: "ob:one:claim", Obligation: duty.Obligation,
		Copy:          runCopyState(f),
		PreviousOwner: duty.Owner,
		NewOwner:      Owner{HolderID: "holder-2", ClaimEpoch: 2},
	}))
	_, err = f.workspace.RecordExecution(t.Context(), ExecutionRecord{
		Operation: "ob:one:exit", Obligation: duty.Obligation,
		Kind: "exit", Owner: duty.Owner, ExitClass: "completed", LastC: runCopyState(f),
	})
	if err == nil {
		t.Fatal("the old holder finished the duty of its successor")
	}
	_, err = f.workspace.RecordExecution(t.Context(), ExecutionRecord{
		Operation: "ob:one:exit", Obligation: duty.Obligation,
		Kind: "exit", Owner: Owner{HolderID: "holder-2", ClaimEpoch: 2},
		ExitClass: "completed", LastC: runCopyState(f),
	})
	requireOK(t, err)
}

// TestCloseObligationClosesTheDutyOfNoRun checks that a duty without a run
// is closed without a node.
func TestCloseObligationClosesTheDutyOfNoRun(t *testing.T) {
	f := newWorkspaceFixture(t)
	seat := runSeat(t, f)
	duty, err := f.workspace.BeginRun(t.Context(), runAdmission(f, seat, "ob:one"))
	requireOK(t, err)
	err = f.workspace.CloseObligation(t.Context(), CloseObligationRequest{
		Operation: "ob:one:finish", Obligation: duty.Obligation, Owner: duty.Owner,
		LastC: runCopyState(f), SaveOp: SaveOperation(duty.Obligation),
		Reason: "saved",
	})
	if err == nil {
		t.Fatal("the closing of a saved duty was accepted")
	}
	requireOK(t, f.workspace.CloseObligation(t.Context(), CloseObligationRequest{
		Operation: "ob:one:finish", Obligation: duty.Obligation, Owner: duty.Owner,
		LastC: runCopyState(f), SaveOp: SaveOperation(duty.Obligation),
		Reason: "setupNotEstablished",
	}))
	state, err := f.workspace.ReadLedger(t.Context())
	requireOK(t, err)
	if len(state.Obligations) != 0 {
		t.Fatalf("the ledger holds %d duties, want none", len(state.Obligations))
	}
}

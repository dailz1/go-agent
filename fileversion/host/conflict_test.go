package host

// The tests of the recorded start conflict of the thread.

import (
	"errors"
	"testing"

	"github.com/dailz1/go-agent/fileversion"
)

// openRunConflict records a start conflict on the copy of the fixture: a
// competing head, a duty held by the session under a run that was
// established and exited cancelled, and the conflict of its opening. The
// holder names who holds the duty.
func (f *runFixture) openRunConflict(t *testing.T, holder string) (fileversion.NodeID, fileversion.CopyState) {
	t.Helper()
	ctx := t.Context()
	handle, err := fileversion.Open(ctx, f.repo)
	if err != nil {
		t.Fatalf("fileversion.Open: %v", err)
	}
	defer handle.Close()
	competitor := qaCommitNode(t, ctx, handle, "conflict:competitor", fileversion.NodeRequest{
		Line: f.line, Parent: f.node,
		Changes: []fileversion.Change{{Path: "b.txt", Src: fileversion.Source{Data: []byte("winner")}}},
	})
	ledger, err := f.session.ledger.ReadLedger(ctx)
	if err != nil {
		t.Fatalf("ReadLedger: %v", err)
	}
	var copy fileversion.CopyState
	for _, summary := range ledger.Copies {
		if summary.CopyID == "copy-1" {
			copy = fileversion.CopyState{
				CopyID: summary.CopyID, RegistrationID: summary.Registration.RegistrationID, Generation: summary.Generation,
			}
		}
	}
	original := fileversion.VersionRef{LineID: f.line, NodeID: f.node}
	duty := fileversion.ObligationID("conflict-duty")
	thread := f.session.threadRef()
	qaAppend(t, ctx, handle, "conflict:duty", &fileversion.BoundaryOpenAsk{
		Project: "proj-1", Obligation: duty, Purpose: "switchSource", Copy: copy, Version: original,
		Thread: &thread, Owner: fileversion.Owner{HolderID: holder, ClaimEpoch: 1},
		SaveOp: "conflict:save", LoadOp: "conflict:load",
	}, &fileversion.BoundaryOpenOut{AtUTCns: 10, NewRunNos: []uint64{1}, HostRunNo: 1})
	qaAppend(t, ctx, handle, "conflict:established", &fileversion.RunEstablishedAsk{
		Project: "proj-1", Obligation: duty,
		StartRef: fileversion.RecordRef{Op: "conflict:duty", Step: "boundary_open"},
		Witness:  "directRequest", KernelRunID: "conflict-run",
	}, &fileversion.RunEstablishedOut{AtUTCns: 11})
	qaAppend(t, ctx, handle, "conflict:record", &fileversion.HeadConflictAsk{
		Project: "proj-1", Obligation: duty, ConflictID: "conflict-1", Copy: copy,
		OriginalV: original, ObservedHead: competitor.ID, ScanOp: "conflict:scan",
		RetainedImage: &fileversion.NodeImage{Kind: "existing", NodeID: f.node},
	}, &fileversion.HeadConflictOut{AtUTCns: 12})
	qaAppend(t, ctx, handle, "conflict:exit", &fileversion.RunExitAsk{
		Project: "proj-1", Obligation: duty, Owner: fileversion.Owner{HolderID: holder, ClaimEpoch: 1},
		LastC: copy, ExitToken: "exit", ExitClass: "cancelled",
	}, &fileversion.RunExitOut{AtUTCns: 13})
	return competitor.ID, copy
}

// decision returns the adoptObserved decision of the fixture's conflict.
func (f *runFixture) decision(observed fileversion.NodeID, copy fileversion.CopyState) ConflictDecision {
	return ConflictDecision{
		Thread:       "th-1",
		ConflictID:   "conflict-1",
		Choice:       "adoptObserved",
		Operation:    "conflict:decision",
		DecisionID:   "decision-1",
		Copy:         copy,
		OriginalV:    fileversion.VersionRef{LineID: f.line, NodeID: f.node},
		ObservedHead: observed,
		Selection: fileversion.Selection{
			Action: "whole", Route: "lineHead", TargetV: fileversion.VersionRef{LineID: f.line, NodeID: observed},
		},
	}
}

// TestResolveStartConflictRecordsTheHoldersDecision checks that the entry
// records the decision of the holder through the version layer and nothing
// else: the thread history of the session grows by no record, a repeated
// decision is a status query, and the decision of a holder that does not
// hold the duty is refused before anything is written.
func TestResolveStartConflictRecordsTheHoldersDecision(t *testing.T) {
	f := newRunFixture(t)
	observed, copy := f.openRunConflict(t, f.session.holderID)
	ctx := t.Context()
	before, err := f.owned.Store.History(ctx, "th-1", 0)
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	status, err := f.session.ResolveStartConflict(ctx, f.decision(observed, copy))
	if err != nil {
		t.Fatalf("ResolveStartConflict: %v", err)
	}
	if status.Done || status.Kind != "conflict_decision" || status.ID != "conflict:decision" {
		t.Fatalf("the decision reported %+v", status)
	}
	ledger := f.ledger(t)
	if len(ledger.Conflicts) != 1 || ledger.Conflicts[0].Decision != "decision-1" ||
		ledger.Conflicts[0].ObservedHead != observed {
		t.Fatalf("the ledger holds the conflicts %+v", ledger.Conflicts)
	}
	after, err := f.owned.Store.History(ctx, "th-1", 0)
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("the decision queued %d records into the thread", len(after)-len(before))
	}
	if _, err := f.session.ResolveStartConflict(ctx, f.decision(observed, copy)); err != nil {
		t.Fatalf("the repeated decision returned %v", err)
	}
	if ledger = f.ledger(t); len(ledger.Conflicts) != 1 || ledger.Conflicts[0].Decision != "decision-1" {
		t.Fatalf("the repeated decision changed the conflicts %+v", ledger.Conflicts)
	}
	seat, err := f.session.workspace.Acquire(ctx, fileversion.AdmissionRequest{
		CopyID: "copy-1", Thread: f.session.threadRef(), Mode: "write",
	})
	if err != nil {
		t.Fatalf("the entry kept the seat of the copy: %v", err)
	}
	if err := seat.Release(ctx); err != nil {
		t.Fatalf("release the seat: %v", err)
	}
}

// TestResolveStartConflictRefusesAnotherHolder checks that a session whose
// holder does not hold the duty of the conflict records nothing.
func TestResolveStartConflictRefusesAnotherHolder(t *testing.T) {
	f := newRunFixture(t)
	observed, copy := f.openRunConflict(t, "host-someone-else")
	_, err := f.session.ResolveStartConflict(t.Context(), f.decision(observed, copy))
	if !errors.Is(err, fileversion.ErrInvalid) {
		t.Fatalf("the decision of another holder returned %v, want ErrInvalid", err)
	}
	if ledger := f.ledger(t); len(ledger.Conflicts) != 1 || ledger.Conflicts[0].Decision != "" {
		t.Fatalf("the refused decision changed the conflicts %+v", ledger.Conflicts)
	}
}

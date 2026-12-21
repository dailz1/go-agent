package fileversion

import "testing"

// TestCloseObligationRefusesAStaleHolder checks that only the holder of a
// duty closes it: once a claim moved the duty to a new epoch, the closing
// of the previous holder is refused and the ledger keeps the duty; the
// holder's closing lands, and its retry answers from the receipt.
func TestCloseObligationRefusesAStaleHolder(t *testing.T) {
	f := newWorkspaceFixture(t)
	seat := runSeat(t, f)
	duty, err := f.workspace.BeginRun(t.Context(), runAdmission(f, seat, "ob:stale"))
	requireOK(t, err)
	successor := Owner{HolderID: "holder-2", ClaimEpoch: duty.Owner.ClaimEpoch + 1}
	requireOK(t, f.workspace.ClaimObligation(t.Context(), ClaimObligationRequest{
		Operation: "ob:stale:claim", Obligation: duty.Obligation,
		Copy: runCopyState(f), PreviousOwner: duty.Owner, NewOwner: successor,
	}))
	stale := CloseObligationRequest{
		Operation: "ob:stale:finish", Obligation: duty.Obligation, Owner: duty.Owner,
		LastC: runCopyState(f), SaveOp: SaveOperation(duty.Obligation), Reason: FinishSetupNotEstablished,
	}
	err = f.workspace.CloseObligation(t.Context(), stale)
	requireError(t, err, ErrInvalid)
	state, err := f.workspace.ReadLedger(t.Context())
	requireOK(t, err)
	if len(state.Obligations) != 1 {
		t.Fatalf("the ledger holds %d duties after the stale closing, want the one still open", len(state.Obligations))
	}
	current := stale
	current.Owner = successor
	requireOK(t, f.workspace.CloseObligation(t.Context(), current))
	requireOK(t, f.workspace.CloseObligation(t.Context(), current))
	state, err = f.workspace.ReadLedger(t.Context())
	requireOK(t, err)
	if len(state.Obligations) != 0 {
		t.Fatalf("the ledger holds %d duties after the holder closed twice, want none", len(state.Obligations))
	}
}

// TestRestoreDirectionRetryNamesItsDirection checks that a recorded
// direction answers a retry of the same identifier only for the same
// direction of the same preparation: the identifier reused for the other
// direction is refused, because that decision was never made.
func TestRestoreDirectionRetryNamesItsDirection(t *testing.T) {
	ctx := t.Context()
	f := newDirectionFixture(t)
	f.applyMixed(t, "op:direction-retry")
	p := preparedRefOf(t, f, "op:direction-retry")
	d := RestoreDirectionRequest{PreparedRef: p, Owner: f.owner, DecisionID: "one", Direction: RestoreDirectionForward}
	first, err := f.workspace.RecordRestoreDirection(ctx, d)
	requireOK(t, err)
	again, err := f.workspace.RecordRestoreDirection(ctx, d)
	requireOK(t, err)
	if again != first {
		t.Fatalf("the retry answered %+v, want the recorded %+v", again, first)
	}
	other := d
	other.Direction = RestoreDirectionReverse
	if _, err := f.workspace.RecordRestoreDirection(ctx, other); err == nil {
		t.Fatal("the identifier reused for the other direction was accepted")
	} else {
		requireError(t, err, ErrDirectionStale)
	}
}

// TestBranchRetryAfterLineCutCompletes checks that a completion cut right
// after the line commit is retried to its end: the retry finds its own
// line installed, is not refused as a taken name, and records the
// completion; a second retry answers with the same completion.
func TestBranchRetryAfterLineCutCompletes(t *testing.T) {
	f := newBranchFixture(t)
	intent := f.plan(t, "op:retry-line")
	f.handoff(t, intent)
	original := branchCut
	armCut(t, branchCutAfterLine, nil, true)
	_, err := f.materialize(t, intent)
	requireError(t, err, ErrRecoveryRequired)
	f.requireNoRecord(t, "op:retry-line:complete", "dir_complete")
	branchCut = original
	outcome, err := f.materialize(t, intent)
	requireOK(t, err)
	if !outcome.Completed || outcome.CompleteRef != f.refOf(t, "op:retry-line:complete", "dir_complete") {
		t.Fatalf("the retry completed %+v, want the completion record of the operation", outcome)
	}
	again, err := f.materialize(t, intent)
	requireOK(t, err)
	if !again.Completed || again.CompleteRef != outcome.CompleteRef || again.Copy != outcome.Copy {
		t.Fatalf("a second retry answered %+v, want the first completion %+v", again, outcome)
	}
}

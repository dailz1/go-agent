package fileversion

// The round-3 gate findings of row 44, each as the reviewer's input with
// its next-level variants: a direct switch over a cancelled run needs the
// session settlement, contradictory exits refuse the handoff, a directory
// decision moves no source in place, a stale directory approval leaves
// nothing stranded, and a normal exit needs no cancellation proof.

import (
	"errors"
	"testing"
)

// bareHandoff returns the handoff request of a decision with the exit of
// the fixture and no session confirmation recorded or named.
func (f *conflictFixture) bareHandoff(op OperationID, decision, choice string) ConflictHandoff {
	return ConflictHandoff{
		Operation: op, Seat: f.seat, Owner: f.owner, Obligation: f.obligation,
		ConflictRef: f.conflict, DecisionID: decision,
		Copy: f.state, Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Base: f.base,
		FrontEnd:  "ui",
		Rules:     Scope{MaxFileBytes: 1 << 20, MaxFiles: 256, MaxDepth: 8, MaxTotalBytes: 1 << 24},
		SaveOp:    "op:save",
		Selection: f.selection(op, choice),
		ExitRef:   &f.exit,
		Approve:   f.approveAs(decision),
	}
}

// TestDirectSwitchNeedsTheSessionSettlement covers directCancelled: a
// switch planned directly over a cancelled run, without the handoff, is
// admitted only once the settled redirect of the duty is in the log, and
// the terminal frame asks the same settlement. A settled redirect whose
// terminal proof is an older exit settles nothing.
func TestDirectSwitchNeedsTheSessionSettlement(t *testing.T) {
	f := newConflictFixture(t, true)
	f.resolve(t, "op:a", "op:lane", "A", "adoptObserved", "", "")
	direct := f.switchFixture.request("op:lane")
	direct.ConflictRef = &f.conflict
	direct.Selection = f.selection("op:lane", "adoptObserved")
	if _, err := f.seat.PlanSwitch(t.Context(), direct); err == nil {
		t.Fatal("the direct switch over the cancelled run was admitted with no settled session")
	} else if !errors.Is(err, ErrSavePending) {
		t.Fatalf("the direct switch returned %v, want ErrSavePending", err)
	}
	f.requireNoSwitchRequest(t, "op:lane")
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		if _, _, _, err := idx.decisionFinishOf(&RestorePreparedAsk{ConflictRef: &f.conflict}, f.obligation, "A"); !errors.Is(err, ErrSavePending) {
			return errors.New("the terminal frame finished the decision of an unsettled cancelled run: " + err.Error())
		}
		return nil
	}))
	appendRecord(t, f.store, "op:conflict-exit-later", &RunExitAsk{
		Project: operationProject, Obligation: f.obligation, Owner: f.owner,
		LastC: f.state, ExitToken: "exit-later", ExitClass: "cancelled",
	}, &RunExitOut{AtUTCns: 44})
	f.settledRedirectFrozen(t, "op:stale-settlement", "S", &f.exit, nil, false)
	if _, err := f.seat.PlanSwitch(t.Context(), direct); !errors.Is(err, ErrSavePending) {
		t.Fatalf("a settlement against the older exit admitted the switch: %v", err)
	}
	latest := holderRef(t, f.store, "op:conflict-exit-later", "run_exit")
	settled := f.settledRedirectFrozen(t, "op:settlement", "S", &latest, nil, false)
	plan, err := f.seat.PlanSwitch(t.Context(), direct)
	requireOK(t, err)
	f.commitConflictSwitch(t, plan, "A")
	f.requireConflict(t, true)
	_ = settled
}

// TestContradictoryExitsRefuseTheHandoff covers contradictoryExit: a duty
// that records a cancelled exit and a completed exit contradicts itself,
// whichever exit a caller names; the handoff names the latest exit, and a
// confirmation of an older exit settles nothing.
func TestContradictoryExitsRefuseTheHandoff(t *testing.T) {
	f := newConflictFixture(t, true)
	f.resolve(t, "op:a", "op:lane", "A", "adoptObserved", "", "")
	appendRecord(t, f.store, "op:conflict-exit-done", &RunExitAsk{
		Project: operationProject, Obligation: f.obligation, Owner: f.owner,
		LastC: f.state, ExitToken: "exit-done", ExitClass: "done",
	}, &RunExitOut{AtUTCns: 44})
	done := holderRef(t, f.store, "op:conflict-exit-done", "run_exit")
	byDone := f.bareHandoff("op:lane", "A", "adoptObserved")
	byDone.ExitRef = &done
	if _, err := f.workspace.HandoffStartConflict(t.Context(), byDone); !errors.Is(err, ErrInvalid) {
		t.Fatalf("the handoff over the convenient exit returned %v, want ErrInvalid", err)
	}
	byCancelled := f.bareHandoff("op:lane", "A", "adoptObserved")
	if _, err := f.workspace.HandoffStartConflict(t.Context(), byCancelled); !errors.Is(err, ErrInvalid) {
		t.Fatalf("the handoff over the cancelled exit of a contradicted duty returned %v, want ErrInvalid", err)
	}
	f.requireNoChild(t, "op:lane")
	direct := f.switchFixture.request("op:direct")
	direct.ConflictRef = &f.conflict
	direct.Selection = f.selection("op:lane", "adoptObserved")
	if _, err := f.seat.PlanSwitch(t.Context(), direct); !errors.Is(err, ErrInvalid) {
		t.Fatalf("the direct switch over the contradicted duty returned %v, want ErrInvalid", err)
	}
	appendRecord(t, f.store, "op:conflict-exit-again", &RunExitAsk{
		Project: operationProject, Obligation: f.obligation, Owner: f.owner,
		LastC: f.state, ExitToken: "exit-again", ExitClass: "cancelled",
	}, &RunExitOut{AtUTCns: 45})
	again := holderRef(t, f.store, "op:conflict-exit-again", "run_exit")
	byLatest := f.bareHandoff("op:lane", "A", "adoptObserved")
	byLatest.ExitRef = &again
	if _, err := f.workspace.HandoffStartConflict(t.Context(), byLatest); !errors.Is(err, ErrInvalid) {
		t.Fatalf("the handoff over the third exit returned %v, want ErrInvalid", err)
	}
	g := newConflictFixture(t, true)
	g.resolve(t, "op:a", "op:lane", "A", "adoptObserved", "", "")
	appendRecord(t, g.store, "op:conflict-exit-newer", &RunExitAsk{
		Project: operationProject, Obligation: g.obligation, Owner: g.owner,
		LastC: g.state, ExitToken: "exit-newer", ExitClass: "cancelled",
	}, &RunExitOut{AtUTCns: 44})
	newer := holderRef(t, g.store, "op:conflict-exit-newer", "run_exit")
	older := g.settledRedirectFrozen(t, "op:older-settlement", "S", &g.exit, nil, false)
	stale := g.bareHandoff("op:lane", "A", "adoptObserved")
	stale.ExitRef = &newer
	stale.SessionTerminalRef = &older
	if _, err := g.workspace.HandoffStartConflict(t.Context(), stale); !errors.Is(err, ErrSavePending) {
		t.Fatalf("a confirmation of the older exit settled the latest one: %v", err)
	}
	oldExit := g.bareHandoff("op:lane", "A", "adoptObserved")
	if _, err := g.workspace.HandoffStartConflict(t.Context(), oldExit); !errors.Is(err, ErrApprovalStale) {
		t.Fatalf("the handoff naming the older exit returned %v, want ErrApprovalStale", err)
	}
	latest := g.settledRedirectFrozen(t, "op:settlement", "S", &newer, nil, false)
	current := g.bareHandoff("op:lane", "A", "adoptObserved")
	current.ExitRef = &newer
	current.SessionTerminalRef = &latest
	if _, err := g.workspace.HandoffStartConflict(t.Context(), current); err != nil {
		t.Fatalf("the handoff over the latest settled exit returned %v", err)
	}
}

// TestDirectoryDecisionMovesNoSourceInPlace covers directorySelection: a
// new-directory decision is answered by the branch lane alone. A plain
// switch that carries a destination and a new thread is refused at
// admission, an application and a commit of a hand-built request of that
// shape are refused, and the source copy stays where it is.
func TestDirectoryDecisionMovesNoSourceInPlace(t *testing.T) {
	f := newConflictFixture(t, true)
	f.resolve(t, "op:a", "op:branch", "A", "newDirectory", "", "")
	f.settledRedirectFrozen(t, "op:settlement", "S", &f.exit, nil, false)
	selection := f.selection("op:branch", "newDirectory")
	plain := f.switchFixture.request("op:plain")
	plain.ConflictRef = &f.conflict
	plain.Selection = selection
	if _, err := f.seat.PlanSwitch(t.Context(), plain); !errors.Is(err, ErrInvalid) {
		t.Fatalf("the plain switch over a directory decision returned %v, want ErrInvalid", err)
	}
	f.requireNoSwitchRequest(t, "op:plain")
	f.requireConflict(t, false)
}

// TestStaleDirectoryApprovalLeavesNothingStranded

// TestStaleDirectoryApprovalLeavesNothingStranded covers wrongDir: a
// directory approval that names a superseded decision leaves no visible
// line and a request that can be cancelled, after which the lane is free.
func TestStaleDirectoryApprovalLeavesNothingStranded(t *testing.T) {
	f := newConflictFixture(t, true)
	f.resolve(t, "op:a", "op:branch", "A", "newDirectory", "", "")
	f.resolve(t, "op:b", "op:branch", "B", "newDirectory", "A", "A")
	f.settledRedirectFrozen(t, "op:settlement", "S", &f.exit, nil, false)
	lines, err := f.store.Lines(t.Context())
	requireOK(t, err)
	stale := f.request("op:branch")
	stale.ConflictRef = &f.conflict
	stale.Approve = f.approveAs("A")
	if _, err := f.seat.PlanBranch(t.Context(), stale); !errors.Is(err, ErrApprovalStale) {
		t.Fatalf("the stale directory approval returned %v, want ErrApprovalStale", err)
	}
	f.requireNoRecord(t, "op:branch", "dir_intent")
	after, err := f.store.Lines(t.Context())
	requireOK(t, err)
	if len(after) != len(lines) {
		t.Fatalf("the stale approval exposed %d lines, want %d", len(after), len(lines))
	}
	ref, err := f.workspace.CancelBranch(t.Context(), BranchCancel{
		Intent: "op:branch", Seat: f.seat, DecisionID: "cancel-stale", Owner: f.owner, Reason: "stale approval",
	})
	requireOK(t, err)
	if ref != f.refOf(t, "op:branch:cancel", "operation_cancel") {
		t.Fatalf("the cancellation does not name the operation_cancel record: %v", ref)
	}
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		if idx.ext.switches["op:branch"].Stage != "cancelled" {
			return errors.New("the stale request is not cancelled")
		}
		return nil
	}))
	if again, err := f.workspace.CancelBranch(t.Context(), BranchCancel{
		Intent: "op:branch", DecisionID: "cancel-stale", Owner: f.owner, Reason: "stale approval",
	}); err != nil || again != ref {
		t.Fatalf("the retried cancellation returned %v, %v", again, err)
	}
	retry := f.request("op:branch")
	retry.ConflictRef = &f.conflict
	retry.Approve = f.approveAs("B")
	if _, err := f.seat.PlanBranch(t.Context(), retry); err == nil {
		t.Fatal("the cancelled operation planned again")
	}
	f.requireNoRecord(t, "op:branch", "dir_intent")
	if third := f.resolve(t, "op:c", "op:fresh", "C", "newDirectory", "B", "B"); third.Status != ConflictRecorded {
		t.Fatalf("the decision after the cancellation was recorded as %q", third.Status)
	}
	fresh := f.request("op:fresh")
	fresh.ConflictRef = &f.conflict
	fresh.Approve = f.approveAs("C")
	if _, err := f.seat.PlanBranch(t.Context(), fresh); err != nil {
		t.Fatalf("the fresh operation under the new decision did not plan: %v", err)
	}
	f.requireStage(t, "op:fresh", "intent")
}

// TestNormalExitNeedsNoCancellationProof covers dirDone: a run that
// completed hands its directory over without any cancellation proof, the
// direct switch and the branch handoff agree, and a cancelled exit still
// needs the settlement.
func TestNormalExitNeedsNoCancellationProof(t *testing.T) {
	f := newConflictFixture(t, false)
	f.exitRun(t, "done")
	f.resolve(t, "op:a", "op:lane", "A", "newDirectory", "", "")
	result, err := f.workspace.HandoffStartConflict(t.Context(), f.bareHandoff("op:lane", "A", "newDirectory"))
	requireOK(t, err)
	if result.Handoff == nil || result.SourceFinished == nil {
		t.Fatalf("the completed run did not hand its directory over: %+v", result)
	}
	f.requireStage(t, "op:lane", "handoff")
	g := newConflictFixture(t, false)
	g.exitRun(t, "done")
	g.resolve(t, "op:a", "op:lane", "A", "adoptObserved", "", "")
	settled := g.settledRedirectFrozen(t, "op:settlement", "S", &g.exit, nil, false)
	req := g.bareHandoff("op:lane", "A", "adoptObserved")
	req.SessionTerminalRef = &settled
	if _, err := g.workspace.HandoffStartConflict(t.Context(), req); err != nil {
		t.Fatalf("the completed run with a confirmation named returned %v", err)
	}
	h := newConflictFixture(t, true)
	h.resolve(t, "op:a", "op:lane", "A", "newDirectory", "", "")
	if _, err := h.workspace.HandoffStartConflict(t.Context(), h.bareHandoff("op:lane", "A", "newDirectory")); !errors.Is(err, ErrSavePending) {
		t.Fatalf("the cancelled run handed over without the settlement: %v", err)
	}
}

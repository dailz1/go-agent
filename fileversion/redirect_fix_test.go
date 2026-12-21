package fileversion

// The fix-round tests of the redirect lane at the version layer: the
// gate's inputs of row 47 (attempt 2) that live in the planners and the
// fold, each reproduced first, and the variants the fix constructed.

import (
	"errors"
	"strings"
	"testing"
)

// freezeRequest is the freeze of the chain as a request.
func (c *redirectChain) freezeRequest() RedirectFreezeRequest {
	return RedirectFreezeRequest{
		Operation: "rd-1:freeze", RedirectID: "rd-1", Seat: c.seat, Obligation: c.duty.Obligation, HostRunNo: c.duty.HostRunNo,
		Thread: c.thread(), Owner: c.duty.Owner, SourceC: c.copy(), SourceV: c.duty.Version,
		OpeningOp: OpeningOperation(c.duty.Obligation), SaveOp: SaveOperation(c.duty.Obligation), KernelRunID: "run-1",
	}
}

// recordToken records the token of the chain and returns the state.
func (c *redirectChain) recordToken(t *testing.T) RedirectState {
	t.Helper()
	state, err := c.f.workspace.RecordRedirectToken(t.Context(), RedirectTokenRequest{
		Operation: "rd-1:token", RedirectID: "rd-1", Obligation: c.duty.Obligation, Thread: c.thread(),
		HostRunNo: c.duty.HostRunNo, StartRef: c.start, LastC: c.copy(), Owner: c.duty.Owner,
		Token: c.token, ExitRef: c.exit,
	})
	requireOK(t, err)
	return state
}

// confirmOriginal confirms the chain with the original cancellation and
// returns the state.
func (c *redirectChain) confirmOriginal(t *testing.T) RedirectState {
	t.Helper()
	state, err := c.f.workspace.ConfirmRedirect(t.Context(), RedirectConfirmRequest{
		Operation: "rd-1:confirmed", RedirectID: "rd-1", Obligation: c.duty.Obligation, Thread: c.thread(),
		HostRunNo: c.duty.HostRunNo, Owner: c.duty.Owner, LastC: c.copy(), Origin: RedirectOriginalCancel,
		StartRef: &c.start, TerminalRef: &c.exit, ExitRef: &c.exit,
	})
	requireOK(t, err)
	return state
}

// TestFixReleasedSeatCannotFreeze reproduces 47b,e: a seat that was
// released freezes nothing.
func TestFixReleasedSeatCannotFreeze(t *testing.T) {
	c := newRedirectChain(t, true)
	requireOK(t, c.seat.Release(t.Context()))
	if _, err := c.f.workspace.FreezeRedirect(t.Context(), c.freezeRequest()); err == nil {
		t.Fatal("a released seat froze the duty")
	}
	if _, frozen, _ := c.f.workspace.RedirectOfDuty(t.Context(), c.duty.Obligation); frozen {
		t.Fatal("the duty is frozen behind a released seat")
	}
}

// TestFixSettlementConfirmationDoesNotUnfreeze reproduces 47b,e: a
// confirmation another lane records without a proof never lifts the
// freeze; only the matching finish frame with a completion does, and the
// completion must name a confirmation that carries its proof.
func TestFixSettlementConfirmationDoesNotUnfreeze(t *testing.T) {
	c := newRedirectChain(t, true)
	c.freeze(t)
	appendRecord(t, c.f.store, "rd-1:settled", &RedirectConfirmedAsk{
		Project: operationProject, RedirectID: "rd-1", Obligation: c.duty.Obligation, Thread: c.thread(),
		HostRunNo: c.duty.HostRunNo, Owner: c.duty.Owner, LastC: c.copy(), Origin: RedirectSettlement,
		Stage: RedirectStageS, Frozen: true,
	}, &RedirectConfirmedOut{AtUTCns: 91})
	if _, frozen, _ := c.f.workspace.RedirectOfDuty(t.Context(), c.duty.Obligation); !frozen {
		t.Fatal("a proof-less settlement unfroze the duty")
	}
	if !threadFrozen(t, c.f, c.thread()) {
		t.Fatal("a proof-less settlement unfroze the thread")
	}
	settled := holderRef(t, c.f.store, "rd-1:settled", "redirect_confirmed")
	// A completion of a confirmation without proof authorizes no finish.
	ask := &ObligationFinishAsk{
		Project: operationProject, Obligation: c.duty.Obligation, Owner: c.duty.Owner, LastC: c.copy(),
		SaveOp: SaveOperation(c.duty.Obligation), Reason: FinishSaved, RedirectComplete: &settled,
		OpeningRef: &c.duty.Start, SessionProof: &SessionRef{Thread: c.thread(), Seq: 7, RecordID: "run-1-cancel", Kind: "run_cancelled", Schema: 2, PayloadSHA256: "x"},
		EndObservation: &Observation{BaseTree: c.f.tree, ResultTree: c.f.tree, ClassificationTree: c.f.tree, Window: ScanWindow{Attempt: 1, StartUTCns: 1, EndUTCns: 2, ElapsedNS: 1}},
	}
	if _, _, err := c.f.store.AppendOperation(t.Context(), "ob-run:finish:proofless", ask, &ObligationFinishOut{AtUTCns: 92, Node: c.f.node, Line: c.f.line, Generation: 1}); err == nil {
		t.Fatal("a completion of a proof-less confirmation closed the duty")
	}
	if !threadFrozen(t, c.f, c.thread()) {
		t.Fatal("the refused finish lifted the freeze")
	}
}

// TestFixConflictLaneIsAdmittedOnlyAtSettledS reproduces 47b,e and the
// freeze ruling: a conflict-naming lane of the frozen duty is refused at
// W and at P, and is admitted exactly when the duty's redirect reached S
// with its proof, under the retained seat and the recorded decision.
func TestFixConflictLaneIsAdmittedOnlyAtSettledS(t *testing.T) {
	c := newConflictFixture(t, true)
	token := SessionToken{ThreadID: "th-1", RunID: "run-1", ExpectedHead: 5}
	appendRecord(t, c.store, "op:lane-exit", &RunExitAsk{
		Project: operationProject, Obligation: c.obligation, Owner: c.owner, LastC: c.state,
		ExitToken: token.Encode(), ExitClass: "cancelled",
	}, &RunExitOut{AtUTCns: 83})
	exit := holderRef(t, c.store, "op:lane-exit", "run_exit")
	start := holderRef(t, c.store, "op:conflict-run", "run_established")
	c.resolve(t, "op:decide", "op:lane", "d1", "adoptObserved", "", "")
	appendRecord(t, c.store, "op:lane-freeze", &RedirectFreezeAsk{
		Project: operationProject, RedirectID: "rd:op:lane", Obligation: c.obligation, HostRunNo: 1,
		Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Owner: c.owner,
		SourceC: c.state, SourceV: c.base, SaveOp: "op:save", Stage: RedirectStageW, Frozen: true,
	}, &RedirectFreezeOut{AtUTCns: 84})
	handoff := ConflictHandoff{
		Operation: "op:lane", Seat: c.seat, Owner: c.owner, Obligation: c.obligation,
		ConflictRef: c.conflict, DecisionID: "d1", Copy: c.state, Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
		Base: c.base, FrontEnd: "ui", Rules: Scope{MaxFileBytes: 1 << 20, MaxFiles: 256, MaxDepth: 8, MaxTotalBytes: 1 << 24},
		SaveOp: "op:save", Selection: c.selection("op:lane", "adoptObserved"), ExitRef: &exit, Approve: c.approveAs("d1"),
	}
	// W: no confirmation names the session; the lane is refused.
	if _, err := c.workspace.HandoffStartConflict(t.Context(), handoff); err == nil {
		t.Fatal("the lane was admitted at W")
	}
	appendRecord(t, c.store, "op:lane-token", &RedirectTokenAsk{
		Project: operationProject, RedirectID: "rd:op:lane", Obligation: c.obligation, Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
		HostRunNo: 1, StartRef: start, LastC: c.state, Owner: c.owner, OriginalToken: token, ExitRef: exit, Stage: RedirectStageP, Frozen: true,
	}, &RedirectTokenOut{AtUTCns: 85})
	// P: still refused.
	if _, err := c.workspace.HandoffStartConflict(t.Context(), handoff); err == nil {
		t.Fatal("the lane was admitted at P")
	}
	appendRecord(t, c.store, "op:lane-settled", &RedirectConfirmedAsk{
		Project: operationProject, RedirectID: "rd:op:lane", Obligation: c.obligation, Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
		HostRunNo: 1, Owner: c.owner, LastC: c.state, Origin: RedirectOriginalCancel, StartRef: &start, TerminalRef: &exit, ExitRef: &exit,
		Stage: RedirectStageS, Frozen: true,
	}, &RedirectConfirmedOut{AtUTCns: 86})
	settled := holderRef(t, c.store, "op:lane-settled", "redirect_confirmed")
	handoff.SessionTerminalRef = &settled
	// S with the proof: admitted under the retained seat, and the thread
	// stays frozen for everything else.
	if _, err := c.workspace.HandoffStartConflict(t.Context(), handoff); err != nil {
		t.Fatalf("the proven conflict lane was refused at S: %v", err)
	}
	if !threadFrozen(t, c.branchFixture.workspaceFixture, ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}) {
		t.Fatal("the admitted lane lifted the freeze of the thread")
	}
	// A lane that names no conflict stays closed at S.
	plain := handoff
	plain.ConflictRef = RecordRef{}
	plain.SessionTerminalRef = nil
	if _, err := c.seat.PlanSwitch(t.Context(), SwitchRequest{
		Operation: "op:plain", Seat: c.seat, Obligation: c.obligation, Owner: c.owner, Copy: c.state,
		Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Base: c.base, Selection: c.selection("op:plain", "returnOriginal"),
		FrontEnd: "ui", SaveOp: "op:save",
	}); err == nil || !strings.Contains(err.Error(), "frozen") {
		t.Fatalf("an ordinary switch of the frozen thread was admitted: %v", err)
	}
	_ = plain
}

// TestFixConflictLaneFinishesUnderFrozenS reproduces E/frozen of the row
// 44 review under the reading the contract names: a frozen S hands its
// files to the conflict-naming lane of its duty and to nothing else. A
// new-directory choice plans, finishes the source and hands over while
// the thread stays frozen, and its directory completion finishes the
// duty and completes the redirect in the same frame. An in-place choice
// commits under the freeze and leaves the duty open and the thread
// frozen. The commit and the adoption of a switch that names no conflict
// stay closed, and so does a lane of another duty and a new run.
func TestFixConflictLaneFinishesUnderFrozenS(t *testing.T) {
	thread := ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}
	frozenHandoff := func(t *testing.T, f *conflictFixture, op OperationID, decision, choice string) ConflictHandoff {
		t.Helper()
		settled := f.settledRedirectFrozen(t, "op:settlement", "S", &f.exit, nil, true)
		f.resolve(t, "op:decide", op, decision, choice, "", "")
		return ConflictHandoff{
			Operation: op, Seat: f.seat, Owner: f.owner, Obligation: f.obligation,
			ConflictRef: f.conflict, DecisionID: decision,
			Copy: f.state, Thread: thread, Base: f.base,
			FrontEnd: "ui", Rules: Scope{MaxFileBytes: 1 << 20, MaxFiles: 256, MaxDepth: 8, MaxTotalBytes: 1 << 24},
			SaveOp:    "op:save",
			Selection: f.selection(op, choice),
			ExitRef:   &f.exit, SessionTerminalRef: &settled,
			Approve: f.approveAs(decision),
		}
	}
	requireFrozenAtS := func(t *testing.T, f *conflictFixture) {
		t.Helper()
		if !threadFrozen(t, f.branchFixture.workspaceFixture, thread) {
			t.Fatal("the thread is not frozen")
		}
		state, err := f.workspace.Redirect(t.Context(), "rd:op:settlement")
		requireOK(t, err)
		if state.Stage != RedirectStageS || !state.Frozen {
			t.Fatalf("the redirect is at %s frozen %v, want S frozen", state.Stage, state.Frozen)
		}
	}

	t.Run("newDirectory", func(t *testing.T) {
		f := newConflictFixture(t, true)
		h := frozenHandoff(t, f, "op:lane", "decision-dir", "newDirectory")
		result, err := f.workspace.HandoffStartConflict(t.Context(), h)
		requireOK(t, err)
		if result.SourceFinished == nil || result.Handoff == nil || result.SourceFinished.Seq >= result.Handoff.Seq {
			t.Fatalf("the handoff under the freeze did not finish the source first: %+v", result)
		}
		requireFrozenAtS(t, f)
		f.requireConflict(t, false)
		f.requireDuty(t, true, false)
		// The directory completion closes the duty and completes the
		// redirect in the same frame.
		outcome, err := f.materialize(t, *result.Branch)
		requireOK(t, err)
		if !outcome.Completed {
			t.Fatal("the new directory did not complete")
		}
		f.requireConflict(t, true)
		f.requireDuty(t, true, true)
		if threadFrozen(t, f.branchFixture.workspaceFixture, thread) {
			t.Fatal("the directory completion left the thread frozen")
		}
		state, err := f.workspace.Redirect(t.Context(), "rd:op:settlement")
		requireOK(t, err)
		if state.Stage != RedirectStageD || state.Frozen || state.Completion == (RecordRef{}) {
			t.Fatalf("the redirect is at %s frozen %v completed by %+v, want D by the directory completion",
				state.Stage, state.Frozen, state.Completion)
		}
		// A second handle folds the same log: the directory completion
		// record alone derives D and the lifted freeze.
		again := openSecondWorkspace(t, f.branchFixture.workspaceFixture)
		replayed, err := again.Redirect(t.Context(), "rd:op:settlement")
		requireOK(t, err)
		if replayed.Stage != RedirectStageD || replayed.Frozen || replayed.Completion != state.Completion {
			t.Fatalf("a fresh fold reads the redirect at %s frozen %v completed by %+v, want D by %+v",
				replayed.Stage, replayed.Frozen, replayed.Completion, state.Completion)
		}
	})
	t.Run("inPlace", func(t *testing.T) {
		f := newConflictFixture(t, true)
		h := frozenHandoff(t, f, "op:lane", "decision-in", "adoptObserved")
		result, err := f.workspace.HandoffStartConflict(t.Context(), h)
		requireOK(t, err)
		if result.Switch == nil {
			t.Fatalf("the in-place choice planned no switch: %+v", result)
		}
		f.commitConflictSwitch(t, *result.Switch, "decision-in")
		f.requireConflict(t, true)
		requireFrozenAtS(t, f)
		requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
			if duty := idx.ext.obligations[string(f.obligation)]; duty == nil || duty.Finished {
				return errors.New("the switch commit finished the duty of the frozen thread")
			}
			return nil
		}))
	})
	t.Run("closedToEverythingElse", func(t *testing.T) {
		f := newConflictFixture(t, true)
		frozenHandoff(t, f, "op:lane", "decision-in", "adoptObserved")
		plan := SwitchPlan{Thread: thread, Owner: f.owner, Obligation: f.obligation}
		requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
			err := checkSwitchCommitFrozen(idx, plan, nil)
			if err == nil {
				return errors.New("the commit of a switch that names no conflict was admitted under the freeze")
			}
			if !errors.Is(err, ErrPendingWork) {
				return errors.New("the commit of a switch that names no conflict was refused for another reason: " + err.Error())
			}
			if err := checkSwitchCommitFrozen(idx, plan, &f.conflict); err != nil {
				return errors.New("the commit of the conflict switch was refused under the freeze: " + err.Error())
			}
			other := plan
			other.Obligation = "ob-other"
			if err := checkSwitchCommitFrozen(idx, other, &f.conflict); err == nil {
				return errors.New("the commit of a lane of another duty was admitted under the freeze")
			}
			return nil
		}))
		_, err := f.workspace.BeginRun(t.Context(), runAdmission(f.branchFixture.workspaceFixture, f.seat, "ob:new"))
		if err == nil || !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "frozen") {
			t.Fatalf("a new run was admitted on the frozen thread: %v", err)
		}
	})
}

// TestFixSavedCompletionNeedsItsProofs reproduces 47e: a saved finish of
// a frozen duty carries the opening, the end observation and the session
// proof, and the proof matches the confirmation's evidence.
func TestFixSavedCompletionNeedsItsProofs(t *testing.T) {
	c := newRedirectChain(t, true)
	c.freeze(t)
	c.recordToken(t)
	state := c.confirmOriginal(t)
	finish := func(name string, ask *ObligationFinishAsk) error {
		_, _, err := c.f.store.AppendOperation(t.Context(), "ob-run:finish:"+name, ask,
			&ObligationFinishOut{AtUTCns: 95, Node: c.f.node, Line: c.f.line, Generation: 1})
		return err
	}
	full := func() *ObligationFinishAsk {
		return &ObligationFinishAsk{
			Project: operationProject, Obligation: c.duty.Obligation, Owner: c.duty.Owner, LastC: c.copy(),
			SaveOp: SaveOperation(c.duty.Obligation), Reason: FinishSaved, RedirectComplete: &state.ConfirmedRef,
			OpeningRef:     &c.duty.Start,
			EndObservation: &Observation{BaseTree: c.f.tree, ResultTree: c.f.tree, ClassificationTree: c.f.tree, Window: ScanWindow{Attempt: 1, StartUTCns: 1, EndUTCns: 2, ElapsedNS: 1}},
			SessionProof:   &SessionRef{Thread: c.thread(), Seq: 7, RecordID: "run-1-cancel", Kind: "run_cancelled", Schema: 2, PayloadSHA256: "cancel-digest"},
		}
	}
	if ask := full(); ask.OpeningRef == nil {
		t.Fatal("fixture")
	} else {
		ask.OpeningRef = nil
		if err := finish("no-opening", ask); err == nil {
			t.Fatal("a saved completion without the opening closed the duty")
		}
	}
	if ask := full(); func() bool { ask.EndObservation = nil; return true }() {
		if err := finish("no-end", ask); err == nil {
			t.Fatal("a saved completion without the end observation closed the duty")
		}
	}
	if ask := full(); func() bool { ask.SessionProof = nil; return true }() {
		if err := finish("no-proof", ask); err == nil {
			t.Fatal("a saved completion without the session proof closed the duty")
		}
	}
	// The proof must be the confirmed evidence: for an original
	// cancellation the run_cancelled row of the token's run, not a record
	// of another run or another kind.
	for name, mutate := range map[string]func(*ObligationFinishAsk){
		"another run": func(a *ObligationFinishAsk) { a.SessionProof.RecordID = "run-9-cancel" },
		"another kind": func(a *ObligationFinishAsk) {
			a.SessionProof.Kind = "agent_event"
			a.SessionProof.RecordID = "run-1-done"
		},
	} {
		ask := full()
		mutate(ask)
		if err := finish("proof-"+strings.ReplaceAll(name, " ", "-"), ask); err == nil {
			t.Fatalf("a completion whose session proof is %s closed the duty", name)
		}
	}
	requireOK(t, finish("full", full()))
	if threadFrozen(t, c.f, c.thread()) {
		t.Fatal("the matching finish did not lift the freeze")
	}
}

// TestFixResumedDutyIsNeverProvenNeverStarted reproduces 47b,d: a duty
// that continues an active resume has an original start, so the
// never-established origin cannot be proved from the absence of a new
// start; a cancelled read-only resume names the previously confirmed
// cancellation.
func TestFixResumedDutyIsNeverProvenNeverStarted(t *testing.T) {
	c := newRedirectChain(t, false)
	c.freeze(t)
	baseline := c.duty.Start
	if _, err := c.f.workspace.ConfirmRedirect(t.Context(), RedirectConfirmRequest{
		Operation: "rd-1:confirmed", RedirectID: "rd-1", Obligation: c.duty.Obligation, Thread: c.thread(),
		HostRunNo: c.duty.HostRunNo, Owner: c.duty.Owner, LastC: c.copy(), Origin: RedirectNeverEstablished,
		NoStartProof: &baseline,
	}); err != nil {
		t.Fatalf("a fresh duty with no start is never established: %v", err)
	}
	// A read-only cancellation needs its confirmed cancellation.
	c2 := newRedirectChain(t, false)
	c2.freeze(t)
	baseline2 := c2.duty.Start
	if _, err := c2.f.workspace.ConfirmRedirect(t.Context(), RedirectConfirmRequest{
		Operation: "rd-1:confirmed", RedirectID: "rd-1", Obligation: c2.duty.Obligation, Thread: c2.thread(),
		HostRunNo: c2.duty.HostRunNo, Owner: c2.duty.Owner, LastC: c2.copy(), Origin: RedirectCancelledReadOnly,
		NoStartProof: &baseline2,
	}); err == nil {
		t.Fatal("a read-only cancellation was confirmed without the previously confirmed cancellation")
	}
}

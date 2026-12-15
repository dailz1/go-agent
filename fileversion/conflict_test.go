package fileversion

// The tests of the recorded start conflict: the decision entry, the
// handoff of the current seat and the four fixes the row carries from the
// directory branch.
//
// The fixture is a run that was established, met a competing head at its
// opening and was cancelled before any end save: the duty is exited, its
// files are unfinished and the thread of the run keeps the expectation it
// had, which is what a queued prompt admits against later.

import (
	"errors"
	"testing"
)

// conflictFixture is a branch fixture over a cancelled run whose opening
// met a competing head.
type conflictFixture struct {
	*branchFixture
	conflict RecordRef
	observed NodeResult
	exit     RecordRef
}

// newConflictFixture builds the fixture. The run exits when exited is
// set; otherwise the handoff has to wait for it.
func newConflictFixture(t *testing.T, exited bool) *conflictFixture {
	t.Helper()
	f := newBranchFixture(t)
	next := commitNode(t, f.store, "op:conflict-competitor", NodeRequest{
		Line: f.line, Parent: f.node, Changes: []Change{blobChange("b.txt", "winner", 0o644)},
	})
	appendRecord(t, f.store, "op:conflict-run", &RunEstablishedAsk{
		Project: operationProject, Obligation: f.obligation,
		StartRef: holderRef(t, f.store, "op:switch-duty", "boundary_open"),
		Witness:  "directRequest", KernelRunID: "run-1",
	}, &RunEstablishedOut{AtUTCns: 40})
	appendRecord(t, f.store, "op:conflict", &HeadConflictAsk{
		Project: operationProject, Obligation: f.obligation, ConflictID: "conflict-1",
		Copy: f.state, OriginalV: f.base, ObservedHead: next.ID, ScanOp: "op:conflict-scan",
		RetainedImage: &NodeImage{Kind: "existing", NodeID: f.node, Tree: f.tree},
		Observation: &Observation{
			BaseTree: f.tree, ResultTree: f.tree, ClassificationTree: f.tree,
			Window: ScanWindow{Attempt: 1, StartUTCns: 41, EndUTCns: 42, ElapsedNS: 1},
		},
	}, &HeadConflictOut{AtUTCns: 42})
	c := &conflictFixture{
		branchFixture: f,
		conflict:      holderRef(t, f.store, "op:conflict", "head_conflict"),
		observed:      next,
	}
	if exited {
		c.exitRun(t, "cancelled")
	}
	return c
}

// exitRun records the exit of the run of the fixture under a class.
func (f *conflictFixture) exitRun(t *testing.T, class string) {
	t.Helper()
	appendRecord(t, f.store, "op:conflict-exit", &RunExitAsk{
		Project: operationProject, Obligation: f.obligation, Owner: f.owner,
		LastC: f.state, ExitToken: "exit", ExitClass: class,
	}, &RunExitOut{AtUTCns: 43})
	f.exit = holderRef(t, f.store, "op:conflict-exit", "run_exit")
}

// selection returns the exact selection a choice authorizes for an
// operation.
func (f *conflictFixture) selection(op OperationID, choice string) Selection {
	switch choice {
	case "adoptObserved":
		return Selection{Action: switchActionWhole, Route: switchRouteHead, TargetV: VersionRef{LineID: f.line, NodeID: f.observed.ID}}
	case "newDirectory":
		leaf := defaultLeaf(op)
		return Selection{
			Action: switchActionWhole, Route: switchRouteNewLine, TargetV: f.target,
			NewLineName: leaf, Destination: leaf, NewT: &f.newThread,
		}
	default:
		return Selection{Action: switchActionWhole, Route: switchRouteHistory, TargetV: f.base}
	}
}

// resolve records one decision about the conflict of the fixture. The
// selection is the one the lane under laneOp will execute.
func (f *conflictFixture) resolve(t *testing.T, op, laneOp OperationID, decision, choice, supersedes, expected string) ConflictResolutionResult {
	t.Helper()
	result, err := f.seat.ResolveStartConflict(t.Context(), ConflictResolution{
		Operation: op, Seat: f.seat, Owner: f.owner, Obligation: f.obligation,
		ConflictRef: f.conflict, ConflictID: "conflict-1", Copy: f.state,
		OriginalV: f.base, ObservedHead: f.observed.ID,
		DecisionID: decision, Choice: choice, Selection: f.selection(laneOp, choice),
		SupersedesDecisionID: supersedes, ExpectedDecision: expected,
	})
	requireOK(t, err)
	return result
}

// approveAs returns the approval of a new directory whose consent names
// the conflict decision it answers.
func (f *conflictFixture) approveAs(decision string) func(BranchPlan) (Consent, error) {
	return func(plan BranchPlan) (Consent, error) {
		consent, err := f.branchFixture.approve(plan)
		consent.DecisionID = decision
		return consent, err
	}
}

// handoff returns the request that carries a recorded decision into its
// lane once the cancelled run and its writers exited.
func (f *conflictFixture) handoff(t *testing.T, op OperationID, decision, choice string) ConflictHandoff {
	t.Helper()
	// The cancelled session is confirmed by the settled redirect of the
	// duty, never by the exit record alone. This lane plans under the
	// thread of the duty after the cancellation, and the switch facts of
	// row 40 close a frozen thread to every switch, so the redirect of
	// the fixture is recorded unfrozen; whether a new-directory choice
	// plans under a frozen thread is a question for rows 40, 44 and 47.
	settled := f.settledRedirectFrozen(t, string(op), "S", &f.exit, nil, false)
	return ConflictHandoff{
		Operation: op, Seat: f.seat, Owner: f.owner, Obligation: f.obligation,
		ConflictRef: f.conflict, DecisionID: decision,
		Copy: f.state, Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Base: f.base,
		FrontEnd:  "ui",
		Rules:     Scope{MaxFileBytes: 1 << 20, MaxFiles: 256, MaxDepth: 8, MaxTotalBytes: 1 << 24},
		SaveOp:    "op:save",
		Selection: f.selection(op, choice),
		ExitRef:   &f.exit, SessionTerminalRef: &settled,
		Approve: f.approveAs(decision),
	}
}

// commitConflictSwitch applies and commits the switch of a decision. The
// consent of the application names the conflict decision.
func (f *conflictFixture) commitConflictSwitch(t *testing.T, plan SwitchPlan, decision string) SwitchCommitResult {
	t.Helper()
	consent, grant := f.approval(plan)
	consent.DecisionID = decision
	outcome, err := f.seat.ApplySwitch(t.Context(), SwitchApplyRequest{
		Seat: f.seat, Plan: plan, Grant: grant, Consent: consent, Capacity: f.capacity, Limits: f.limits,
	})
	requireOK(t, err)
	result, err := f.seat.CommitSwitch(t.Context(), SwitchCommitRequest{
		Seat: f.seat, Plan: plan, Apply: outcome, Consent: consent, Writes: outcome.Writes,
	})
	requireOK(t, err)
	return result
}

// snapshot is the state a queued prompt of the source thread admits
// against: the expectation of the thread and the binding of the copy.
type snapshot struct {
	thread     Expectation
	line       LineID
	node       NodeID
	generation uint64
}

// snapshot reads the state of the source thread and the source copy.
func (f *conflictFixture) snapshot(t *testing.T) snapshot {
	t.Helper()
	var s snapshot
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		s.thread = idx.ext.threads[threadKey(ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"})]
		copy := idx.ext.copies["copy-1"]
		s.line, s.node, s.generation = copy.Line, copy.Node, copy.Generation
		return nil
	}))
	return s
}

// requireConflict fails the test when the conflict of the fixture is
// recorded in the ledger and closed is false, or the other way round.
func (f *conflictFixture) requireConflict(t *testing.T, closed bool) {
	t.Helper()
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		_, open := idx.ext.conflicts["conflict-1"]
		if open == closed {
			return errors.New("the conflict is recorded and open other than than the test expects")
		}
		duty := idx.ext.obligations[string(f.obligation)]
		if duty == nil {
			return errors.New("the duty of the conflict is gone")
		}
		return nil
	}))
}

// requireDuty fails the test when the duty of the conflict is not in the
// state the test names.
func (f *conflictFixture) requireDuty(t *testing.T, sourceDone, finished bool) {
	t.Helper()
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		duty := idx.ext.obligations[string(f.obligation)]
		if duty == nil {
			return errors.New("the duty of the conflict is gone")
		}
		if !duty.Exited {
			return errors.New("the run of the duty did not exit")
		}
		if duty.SourceDone != sourceDone || duty.Finished != finished {
			return errors.New("the duty is not in the source-finished state the test expects")
		}
		return nil
	}))
}

// requireNoChild fails the test when a switch request or a directory
// intent of the operation is in the log.
func (f *conflictFixture) requireNoChild(t *testing.T, op OperationID) {
	t.Helper()
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		for _, step := range []string{"switch_request", "dir_intent"} {
			if _, ok := idx.receipts[receiptKey{string(op), step}]; ok {
				return errors.New("the refused handoff left a " + step + " record")
			}
		}
		return nil
	}))
}

// TestOpeningConflictThreeDecisionsCancelledAndQueued walks each of the
// three decisions once through the real entries over a cancelled run whose
// thread keeps a queued prompt, and pins the refusals the contract names:
// nothing executes before the decision is recorded or before the run
// exits, a superseded selection is not replayed, the finalization of a
// cancelled session is not bypassed, and a decision of another holder is
// refused.
func TestOpeningConflictThreeDecisionsCancelledAndQueued(t *testing.T) {
	for _, choice := range []string{"adoptObserved", "returnOriginal", "newDirectory"} {
		t.Run(choice, func(t *testing.T) {
			f := newConflictFixture(t, true)
			before := f.snapshot(t)
			decision := "decision-" + choice
			recorded := f.resolve(t, "op:decide", "op:lane", decision, choice, "", "")
			if recorded.Status != ConflictRecorded || recorded.Ref.Step != "conflict_decision" {
				t.Fatalf("the decision was recorded as %q under %v", recorded.Status, recorded.Ref)
			}
			// The decision alone executes nothing: the thread, the copy
			// and the conflict are where they were.
			if after := f.snapshot(t); after != before {
				t.Fatalf("recording the decision moved the thread %v or the copy", after)
			}
			f.requireConflict(t, false)
			f.requireNoChild(t, "op:lane")

			result, err := f.workspace.HandoffStartConflict(t.Context(), f.handoff(t, "op:lane", decision, choice))
			requireOK(t, err)
			if result.Choice != choice || result.DecisionID != decision {
				t.Fatalf("the handoff carried %q/%q", result.Choice, result.DecisionID)
			}
			switch choice {
			case "newDirectory":
				if result.Switch != nil || result.Branch == nil || result.Handoff == nil || result.SourceFinished == nil {
					t.Fatalf("the new directory handed over %+v", result)
				}
				f.requireStage(t, "op:lane", "handoff")
				// The physical handoff happened; the logical freeze stays
				// until the directory completes.
				f.requireConflict(t, false)
				f.requireDuty(t, true, false)
				outcome, err := f.materialize(t, *result.Branch)
				requireOK(t, err)
				if !outcome.Completed {
					t.Fatal("the new directory did not complete")
				}
				f.requireConflict(t, true)
				f.requireDuty(t, true, true)
			default:
				if result.Switch == nil || result.Branch != nil || result.Handoff != nil || result.SourceFinished != nil {
					t.Fatalf("the switch handed over %+v", result)
				}
				plan := *result.Switch
				if plan.Route != switchSaveHeld || plan.Selection.Route != f.selection("op:lane", choice).Route {
					t.Fatalf("the switch planned route %q selection %v", plan.Route, plan.Selection)
				}
				if head, err := f.workspace.LineHead(t.Context(), f.line); err != nil || head != f.observed.ID {
					t.Fatalf("the plan moved the competing head to %v: %v", head, err)
				}
				f.commitConflictSwitch(t, plan, decision)
				f.requireConflict(t, true)
			}
			// A repeated decision ID is a status query: it reports the
			// completed decision and writes nothing.
			again := f.resolve(t, "op:decide", "op:lane", decision, choice, "", "")
			if again.Status != ConflictCompleted {
				t.Fatalf("the repeated decision reported %q, want completed", again.Status)
			}
		})
	}

	t.Run("nothingExecutesBeforeTheDecision", func(t *testing.T) {
		f := newConflictFixture(t, true)
		_, err := f.workspace.HandoffStartConflict(t.Context(), f.handoff(t, "op:lane", "decision-none", "adoptObserved"))
		requireError(t, err, ErrPendingWork)
		f.requireNoChild(t, "op:lane")
	})

	t.Run("nothingExecutesBeforeTheExit", func(t *testing.T) {
		f := newConflictFixture(t, false)
		f.resolve(t, "op:decide", "op:lane", "decision-adopt", "adoptObserved", "", "")
		_, err := f.workspace.HandoffStartConflict(t.Context(), f.handoff(t, "op:lane", "decision-adopt", "adoptObserved"))
		requireError(t, err, ErrPendingWork)
		f.requireNoChild(t, "op:lane")
	})

	t.Run("supersededSelectionIsNotReplayed", func(t *testing.T) {
		f := newConflictFixture(t, true)
		f.resolve(t, "op:decide", "op:lane", "decision-first", "adoptObserved", "", "")
		second := f.resolve(t, "op:decide-2", "op:lane", "decision-second", "returnOriginal", "decision-first", "decision-first")
		if second.Status != ConflictRecorded {
			t.Fatalf("the superseding decision was recorded as %q", second.Status)
		}
		_, err := f.workspace.HandoffStartConflict(t.Context(), f.handoff(t, "op:lane", "decision-first", "adoptObserved"))
		requireError(t, err, ErrApprovalStale)
		f.requireNoChild(t, "op:lane")
		if first := f.resolve(t, "op:decide", "op:lane", "decision-first", "adoptObserved", "", ""); first.Status != ConflictSuperseded {
			t.Fatalf("the superseded decision reported %q", first.Status)
		}
		result, err := f.workspace.HandoffStartConflict(t.Context(), f.handoff(t, "op:lane", "decision-second", "returnOriginal"))
		requireOK(t, err)
		if result.Switch == nil || result.Switch.Selection.Route != switchRouteHistory {
			t.Fatalf("the superseding decision handed over %+v", result)
		}
	})

	t.Run("cancelledFinalizationIsNotBypassed", func(t *testing.T) {
		f := newConflictFixture(t, true)
		f.resolve(t, "op:decide", "op:lane", "decision-dir", "newDirectory", "", "")
		req := f.bareHandoff("op:lane", "decision-dir", "newDirectory")
		_, err := f.workspace.HandoffStartConflict(t.Context(), req)
		requireError(t, err, ErrSavePending)
		f.requireNoChild(t, "op:lane")
	})

	t.Run("anotherHolderCannotDecide", func(t *testing.T) {
		f := newConflictFixture(t, true)
		stranger := f.owner
		stranger.ClaimEpoch++
		_, err := f.seat.ResolveStartConflict(t.Context(), ConflictResolution{
			Operation: "op:decide", Seat: f.seat, Owner: stranger, Obligation: f.obligation,
			ConflictRef: f.conflict, ConflictID: "conflict-1", Copy: f.state,
			OriginalV: f.base, ObservedHead: f.observed.ID,
			DecisionID: "decision-stranger", Choice: "adoptObserved", Selection: f.selection("op:decide", "adoptObserved"),
		})
		requireError(t, err, ErrInvalid)
		f.requireNoRecord(t, "op:decide", "conflict_decision")
	})
}

// TestQueuedPromptNotReroutedToNewDirectory checks that a separate-directory
// choice leaves the original conversation where it is: after the decision,
// the handoff and the completion of the directory, the source thread keeps
// the expectation and the copy the binding it had, and only the thread of
// the new copy is bound to the new copy.
func TestQueuedPromptNotReroutedToNewDirectory(t *testing.T) {
	f := newConflictFixture(t, true)
	before := f.snapshot(t)
	f.resolve(t, "op:decide", "op:lane", "decision-dir", "newDirectory", "", "")
	result, err := f.workspace.HandoffStartConflict(t.Context(), f.handoff(t, "op:lane", "decision-dir", "newDirectory"))
	requireOK(t, err)
	if after := f.snapshot(t); after != before {
		t.Fatalf("the handoff moved the source thread %v or the copy %v", after.thread, after)
	}
	outcome, err := f.materialize(t, *result.Branch)
	requireOK(t, err)
	if !outcome.Completed {
		t.Fatal("the new directory did not complete")
	}
	if after := f.snapshot(t); after != before {
		t.Fatalf("the completion moved the source thread to %v or the copy to line %v node %v generation %d",
			after.thread, after.line, after.node, after.generation)
	}
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		bound := idx.ext.threads[threadKey(f.newThread)]
		if bound.CopyID != outcome.Copy.CopyID || bound.AnchorNode != outcome.Node {
			return errors.New("the new thread is not bound to the new copy")
		}
		if idx.ext.copies["copy-1"].Registration.RegistrationID != f.state.RegistrationID {
			return errors.New("the source copy moved to the root of the new copy")
		}
		return nil
	}))
}

// TestCancelledRunDirectoryChoiceHandoff covers the R16 rule: a cancelled
// run that chose a new directory hands over only through the record that
// says the files of the source are finished while the directory decision
// waits. Without it the handoff is stuck; with it the physical handoff
// happens and the logical freeze stays until the directory completes.
func TestCancelledRunDirectoryChoiceHandoff(t *testing.T) {
	f := newConflictFixture(t, true)
	f.settledRedirectFrozen(t, "op:settlement", "S", &f.exit, nil, false)
	f.resolve(t, "op:decide", "op:lane", "decision-dir", "newDirectory", "", "")
	// The branch of the decision planned alone leaves the handoff stuck:
	// the files of the cancelled source are not finished.
	req := f.request("op:lane")
	req.ConflictRef = &f.conflict
	req.Approve = f.approveAs("decision-dir")
	intent, err := f.seat.PlanBranch(t.Context(), req)
	requireOK(t, err)
	_, err = f.workspace.HandoffBranch(t.Context(), BranchHandoff{
		Intent: "op:lane", Owner: f.owner, SessionTerminalRef: &f.exit,
	})
	requireError(t, err, ErrSavePending)
	f.requireStage(t, "op:lane", "intent")
	f.requireDuty(t, false, false)

	// The record breaks the cycle; the physical handoff happens and the
	// freeze stays. The handoff continues the lane the operation started.
	result, err := f.workspace.HandoffStartConflict(t.Context(), f.handoff(t, "op:lane", "decision-dir", "newDirectory"))
	requireOK(t, err)
	if result.SourceFinished == nil || result.SourceFinished.Step != "source_finished_directory_pending" {
		t.Fatalf("the handoff wrote no finished-source record: %+v", result.SourceFinished)
	}
	if result.Handoff == nil || *result.Handoff != f.refOf(t, "op:lane:handoff", "dir_handoff") {
		t.Fatalf("the handoff reference does not name the dir_handoff record: %+v", result.Handoff)
	}
	f.requireStage(t, "op:lane", "handoff")
	f.requireConflict(t, false)
	f.requireDuty(t, true, false)

	// The directory completes: the decision finishes, the conflict closes
	// and the duty of the cancelled run finishes with it.
	outcome, err := f.materialize(t, intent)
	requireOK(t, err)
	if !outcome.Completed {
		t.Fatal("the new directory did not complete")
	}
	f.requireConflict(t, true)
	f.requireDuty(t, true, true)
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		for _, op := range []string{"op:decide", "op:lane:source-finished", "op:lane"} {
			if _, pending := idx.ext.holders[op]; pending {
				return errors.New("the completion left the holder of " + op + " pending")
			}
		}
		return nil
	}))
}

// TestStaleDecisionAuthorizesNothing covers R42: every decision carries an
// immutable identifier and the state the caller expects. A request whose
// expected state no longer holds, a repeated identifier with another
// content and a retry of an operation with another content are refused
// and write nothing; a completed conflict only reports its completion.
func TestStaleDecisionAuthorizesNothing(t *testing.T) {
	f := newConflictFixture(t, true)
	f.resolve(t, "op:decide", "op:lane", "decision-first", "adoptObserved", "", "")
	// The caller believes the conflict is undecided: the state moved on.
	_, err := f.seat.ResolveStartConflict(t.Context(), ConflictResolution{
		Operation: "op:stale", Seat: f.seat, Owner: f.owner, Obligation: f.obligation,
		ConflictRef: f.conflict, ConflictID: "conflict-1", Copy: f.state,
		OriginalV: f.base, ObservedHead: f.observed.ID,
		DecisionID: "decision-second", Choice: "returnOriginal",
		Selection: f.selection("op:stale", "returnOriginal"), ExpectedDecision: "",
	})
	requireError(t, err, ErrApprovalStale)
	f.requireNoRecord(t, "op:stale", "conflict_decision")
	// A changed selection without the supersession is refused.
	_, err = f.seat.ResolveStartConflict(t.Context(), ConflictResolution{
		Operation: "op:stale", Seat: f.seat, Owner: f.owner, Obligation: f.obligation,
		ConflictRef: f.conflict, ConflictID: "conflict-1", Copy: f.state,
		OriginalV: f.base, ObservedHead: f.observed.ID,
		DecisionID: "decision-second", Choice: "returnOriginal",
		Selection: f.selection("op:stale", "returnOriginal"), ExpectedDecision: "decision-first",
	})
	requireError(t, err, ErrApprovalStale)
	f.requireNoRecord(t, "op:stale", "conflict_decision")
	// A valid supersession named by a caller whose expected state is
	// stale records nothing: the request's view of the conflict is old.
	_, err = f.seat.ResolveStartConflict(t.Context(), ConflictResolution{
		Operation: "op:stale-view", Seat: f.seat, Owner: f.owner, Obligation: f.obligation,
		ConflictRef: f.conflict, ConflictID: "conflict-1", Copy: f.state,
		OriginalV: f.base, ObservedHead: f.observed.ID,
		DecisionID: "decision-second", Choice: "returnOriginal",
		Selection: f.selection("op:stale-view", "returnOriginal"), ExpectedDecision: "decision-wrong",
		SupersedesDecisionID: "decision-first",
	})
	requireError(t, err, ErrApprovalStale)
	f.requireNoRecord(t, "op:stale-view", "conflict_decision")
	// A repeated identifier with another content is a mismatch.
	_, err = f.seat.ResolveStartConflict(t.Context(), ConflictResolution{
		Operation: "op:again", Seat: f.seat, Owner: f.owner, Obligation: f.obligation,
		ConflictRef: f.conflict, ConflictID: "conflict-1", Copy: f.state,
		OriginalV: f.base, ObservedHead: f.observed.ID,
		DecisionID: "decision-first", Choice: "adoptObserved",
		Selection: f.selection("op:again", "returnOriginal"), ExpectedDecision: "decision-first",
	})
	requireError(t, err, ErrOperationMismatch)
	f.requireNoRecord(t, "op:again", "conflict_decision")
	// A retry of the operation with another content is a mismatch too.
	_, err = f.seat.ResolveStartConflict(t.Context(), ConflictResolution{
		Operation: "op:decide", Seat: f.seat, Owner: f.owner, Obligation: f.obligation,
		ConflictRef: f.conflict, ConflictID: "conflict-1", Copy: f.state,
		OriginalV: f.base, ObservedHead: f.observed.ID,
		DecisionID: "decision-first", Choice: "adoptObserved",
		Selection: f.selection("op:decide", "returnOriginal"), ExpectedDecision: "decision-first",
	})
	requireError(t, err, ErrOperationMismatch)
	// A conflict about another state than the caller saw is refused.
	other := f.selection("op:other", "adoptObserved")
	_, err = f.seat.ResolveStartConflict(t.Context(), ConflictResolution{
		Operation: "op:other", Seat: f.seat, Owner: f.owner, Obligation: f.obligation,
		ConflictRef: f.conflict, ConflictID: "conflict-1", Copy: f.state,
		OriginalV: VersionRef{LineID: f.line, NodeID: f.observed.ID}, ObservedHead: f.observed.ID,
		DecisionID: "decision-other", Choice: "adoptObserved", Selection: other, ExpectedDecision: "decision-first",
		SupersedesDecisionID: "decision-first",
	})
	requireError(t, err, ErrApprovalStale)
	f.requireNoRecord(t, "op:other", "conflict_decision")

	// Once the lane finished the decision, the conflict only reports it.
	result, err := f.workspace.HandoffStartConflict(t.Context(), f.handoff(t, "op:lane", "decision-first", "adoptObserved"))
	requireOK(t, err)
	// A second lane over the same conflict is refused while the first one
	// is live: its filesystem work is reconciled before anything replaces
	// it.
	_, err = f.workspace.HandoffStartConflict(t.Context(), f.handoff(t, "op:lane-2", "decision-first", "adoptObserved"))
	requireError(t, err, ErrPendingWork)
	f.requireNoChild(t, "op:lane-2")
	f.commitConflictSwitch(t, *result.Switch, "decision-first")
	done := f.resolve(t, "op:done", "op:lane", "decision-first", "adoptObserved", "", "decision-first")
	if done.Status != ConflictCompleted {
		t.Fatalf("the completed decision reported %q", done.Status)
	}
	// A stale handoff names a decision the closed conflict no longer holds.
	_, err = f.workspace.HandoffStartConflict(t.Context(), f.handoff(t, "op:lane-2", "decision-first", "adoptObserved"))
	requireError(t, err, ErrNotFound)
	f.requireNoChild(t, "op:lane-2")
}

// TestOperationCancelRecognisesDirectoryBranch covers the carried fix: a
// cancelled directory branch is recognised by the cancel planner under the
// stage of its intent, and the branch is marked cancelled under both of
// its stages.
func TestOperationCancelRecognisesDirectoryBranch(t *testing.T) {
	f := newBranchFixture(t)
	intent := f.plan(t, "op:branch")
	f.handoff(t, intent)
	ref, err := f.workspace.CancelBranch(t.Context(), BranchCancel{
		Intent: "op:branch", DecisionID: "cancel-1", Owner: f.owner, Reason: "user",
	})
	requireOK(t, err)
	if ref != f.refOf(t, "op:branch:cancel", "operation_cancel") {
		t.Fatal("the cancellation reference does not name the operation_cancel record")
	}
	f.requireStage(t, "op:branch", "cancelled")
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		if idx.ext.switches["op:branch"].Stage != "cancelled" {
			return errors.New("the request of the cancelled branch is not cancelled")
		}
		return nil
	}))
	// The materialization of the cancelled branch refuses.
	_, err = f.materialize(t, intent)
	requireError(t, err, ErrBranchCancelled)
	// A cancellation that expects a stage the branch is not in is refused.
	_, _, err = f.store.AppendOperation(t.Context(), "op:branch:cancel-2", &OperationCancelAsk{
		Project:    operationProject,
		OwnerRef:   RecordRef{Op: "op:branch", Step: "switch_request"},
		DecisionID: "cancel-2", Owner: f.owner, ExpectedStage: "intent",
	}, &OperationCancelOut{AtUTCns: 90})
	if err == nil {
		t.Fatal("the cancellation expected the stage intent of a cancelled branch")
	}
}

// TestPlanBranchAnswersNewDirectoryDecision covers the carried fix: the
// newDirectory decision reaches the directory branch through the real
// switch entry the branch plans under, while an ordinary switch without a
// destination answers nothing of that decision.
func TestPlanBranchAnswersNewDirectoryDecision(t *testing.T) {
	f := newConflictFixture(t, true)
	f.settledRedirectFrozen(t, "op:settlement", "S", &f.exit, nil, false)
	f.resolve(t, "op:decide", "op:branch", "decision-dir", "newDirectory", "", "")
	// An ordinary switch names no destination: it answers nothing.
	plain := f.switchFixture.request("op:plain")
	plain.ConflictRef = &f.conflict
	plain.Selection = Selection{Action: switchActionWhole, Route: switchRouteNewLine, TargetV: f.target, NewLineName: "plain"}
	_, err := f.seat.PlanSwitch(t.Context(), plain)
	requireError(t, err, ErrInvalid)
	f.requireNoSwitchRequest(t, "op:plain")
	// The branch answers the decision.
	req := f.request("op:branch")
	req.ConflictRef = &f.conflict
	req.Approve = f.approveAs("decision-dir")
	intent, err := f.seat.PlanBranch(t.Context(), req)
	requireOK(t, err)
	if intent.IntentID != "op:branch" || intent.Plan.ConflictRef == nil {
		t.Fatalf("the branch did not register the intent of the decision: %+v", intent)
	}
	f.requireStage(t, "op:branch", "intent")
	// A second new-directory lane under another operation names another
	// destination, so it is another selection than the one the decision
	// authorized: it starts nothing.
	_, err = f.workspace.HandoffStartConflict(t.Context(), f.handoff(t, "op:second", "decision-dir", "newDirectory"))
	requireError(t, err, ErrApprovalStale)
	f.requireNoChild(t, "op:second")
}

// TestCancelAndCompleteReleaseOnlyTheirOwnHolders covers the carried fix:
// a cancellation and a completion release the holders of their own
// operation alone, and another branch of the project keeps what it holds.
func TestCancelAndCompleteReleaseOnlyTheirOwnHolders(t *testing.T) {
	f := newBranchFixture(t)
	kept := f.plan(t, "op:kept")
	second := f.request("op:cancelled")
	second.NewThread = ThreadRef{StoreNamespace: "ns", ThreadID: "th-cancelled"}
	second.Approve = f.approve
	if _, err := f.seat.PlanBranch(t.Context(), second); err != nil {
		t.Fatalf("the second branch did not plan: %v", err)
	}
	// A bystander stays in its intent stage through both the cancellation
	// and the completion: whatever either releases, its holder survives.
	bystander := f.request("op:bystander")
	bystander.NewThread = ThreadRef{StoreNamespace: "ns", ThreadID: "th-bystander"}
	bystander.Approve = f.approve
	if _, err := f.seat.PlanBranch(t.Context(), bystander); err != nil {
		t.Fatalf("the bystander branch did not plan: %v", err)
	}
	_, err := f.workspace.CancelBranch(t.Context(), BranchCancel{
		Intent: "op:cancelled", DecisionID: "cancel-1", Owner: f.owner, Reason: "user",
	})
	requireOK(t, err)
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		if _, pending := idx.ext.holders["op:cancelled"]; pending {
			return errors.New("the cancellation left the holder of the cancelled branch pending")
		}
		if _, pending := idx.ext.holders["op:kept"]; !pending {
			return errors.New("the cancellation released the holder of the other branch")
		}
		if _, pending := idx.ext.holders["op:bystander"]; !pending {
			return errors.New("the cancellation released the holder of the bystander")
		}
		return nil
	}))
	// The other branch completes: its completion releases its own holder
	// and nothing else.
	f.handoff(t, kept)
	f.recordPreparation(t, "op:kept")
	outcome, err := f.materialize(t, kept)
	requireOK(t, err)
	if !outcome.Completed {
		t.Fatal("the kept branch did not complete")
	}
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		if _, pending := idx.ext.holders["op:kept"]; pending {
			return errors.New("the completion left the holder of the completed branch pending")
		}
		if _, pending := idx.ext.holders["op:bystander"]; !pending {
			return errors.New("the completion released the holder of the bystander")
		}
		if idx.ext.copies[kept.Plan.NewCopyID].Visibility != copyVisibilityOnline {
			return errors.New("the completed branch is not public")
		}
		return nil
	}))
}

// TestBranchHandoffRefusesPendingWriter covers the carried gap: the handoff
// of a branch refuses while a writer of the source copy still holds a
// credential, and goes through once the attempt is retired.
func TestBranchHandoffRefusesPendingWriter(t *testing.T) {
	f := newConflictFixture(t, true)
	f.settledRedirectFrozen(t, "op:settlement", "S", &f.exit, nil, false)
	f.resolve(t, "op:decide", "op:lane", "decision-dir", "newDirectory", "", "")
	req := f.request("op:lane")
	req.ConflictRef = &f.conflict
	req.Approve = f.approveAs("decision-dir")
	intent, err := f.seat.PlanBranch(t.Context(), req)
	requireOK(t, err)
	f.startPendingWriter(t, "op:lane")
	_, err = f.workspace.HandoffBranch(t.Context(), BranchHandoff{
		Intent: "op:lane", Owner: f.owner, SessionTerminalRef: &f.exit,
	})
	requireError(t, err, ErrStopPending)
	f.requireStage(t, "op:lane", "intent")
	// The seat of the refused handoff still holds the copy.
	if _, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Mode: "write"}); !errors.Is(err, ErrBusy) {
		t.Fatalf("the refused handoff released the source seat: %v", err)
	}
	// The writers stop and the credential retires: with the finished
	// source and the confirmed session the handoff goes through.
	stopped := holderRef(t, f.store, "op:conflict-stopped", "stopped")
	appendRecord(t, f.store, "op:conflict-retire", &ProgramRetireAsk{
		Project: operationProject, Obligation: f.obligation, AttemptOp: "op:conflict-start",
		CredentialID: "cred-conflict", Copy: f.state, Owner: f.owner,
		Reason: programRetireFailedStopped, ProofRef: &stopped,
	}, &ProgramRetireOut{AtUTCns: 81})
	appendRecord(t, f.store, "op:lane-finished", &SourceFinishedAsk{
		Project: operationProject, Obligation: f.obligation, Copy: f.state, Owner: f.owner,
		SourceV: intent.Plan.SourceV, DecisionRef: holderRef(t, f.store, "op:decide", "conflict_decision"),
	}, &SourceFinishedOut{AtUTCns: 82})
	// The confirmed session is the settled redirect of the duty: a
	// run_exit alone is no confirmation of the cancelled session.
	_, err = f.workspace.HandoffBranch(t.Context(), BranchHandoff{
		Intent: "op:lane", Owner: f.owner, SessionTerminalRef: &f.exit,
	})
	requireError(t, err, ErrInvalid)
	appendRecord(t, f.store, "op:lane-freeze", &RedirectFreezeAsk{
		Project: operationProject, RedirectID: "rd:op:lane", Obligation: f.obligation, HostRunNo: 1,
		Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Owner: f.owner,
		SourceC: f.state, SourceV: f.base, SaveOp: "op:save", Stage: "W", Frozen: true,
	}, &RedirectFreezeOut{AtUTCns: 83})
	appendRecord(t, f.store, "op:lane-settled", &RedirectConfirmedAsk{
		Project: operationProject, RedirectID: "rd:op:lane", Obligation: f.obligation, HostRunNo: 1,
		Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Owner: f.owner, LastC: f.state,
		Origin: "settlement", TerminalRef: &f.exit, Stage: "S", Frozen: true,
	}, &RedirectConfirmedOut{AtUTCns: 84})
	settled := holderRef(t, f.store, "op:lane-settled", "redirect_confirmed")
	_, err = f.workspace.HandoffBranch(t.Context(), BranchHandoff{
		Intent: "op:lane", Owner: f.owner, SessionTerminalRef: &settled,
	})
	requireOK(t, err)
	f.requireStage(t, "op:lane", "handoff")
}

// startPendingWriter attaches a resident program to a duty of the source
// copy and starts an export attempt of it: the attempt holds a credential
// no stop proof has redeemed.
func (f *conflictFixture) startPendingWriter(t *testing.T, owner OperationID) {
	t.Helper()
	appendRecord(t, f.store, "op:conflict-reserve", &ReserveAsk{
		Project: operationProject, OwnerOp: owner, Obligation: &f.obligation, Copy: f.state,
		Limits: CaptureLimits{MaxPaths: 10, MaxWrites: 10, MaxFileBytes: 1024},
		Allocations: []Allocation{{
			ReservationID: "res-conflict", FsID: "fs-1", Class: "stage",
			ArenaID: "arena-1", AllocatedBytes: 4096, AllocatedInodes: 8,
		}},
	}, &ReserveOut{AtUTCns: 70, ReservationIDs: []string{"res-conflict"}})
	appendRecord(t, f.store, "op:conflict-program-duty", &BoundaryOpenAsk{
		Project: operationProject, Obligation: "ob-conflict-program", ParentO: &f.obligation, Purpose: "manualSave",
		Copy: f.state, Version: f.base,
		Thread: &ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Owner: f.owner,
		SaveOp: "op:save", LoadOp: "op:load",
	}, &BoundaryOpenOut{AtUTCns: 70, HostRunNo: 1})
	appendRecord(t, f.store, "op:conflict-attach", &ProgramAttachAsk{
		Project: operationProject, Obligation: "ob-conflict-program", Copy: f.state,
		Program: Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"}, State: programStateUnpaired,
	}, &ProgramAttachOut{AtUTCns: 71})
	appendRecord(t, f.store, "op:conflict-dirty", &DirtyBumpAsk{
		Project: operationProject, Obligation: f.obligation, CausingOp: "op:conflict-cause", Copy: f.state,
		Program: Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"}, PreviousVersion: 1, NewVersion: 2,
	}, &DirtyBumpOut{AtUTCns: 72})
	appendRecord(t, f.store, "op:attempt", &SaveIntentAsk{
		Project: operationProject, Obligation: f.obligation, SaveOp: "op:save", AttemptOp: "op:attempt",
		Owner: f.owner, Copy: f.state, SourceV: f.base,
		Program: Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"}, SavedThrough: 1, High: 2,
		Credential: ProgramCredential{
			CredentialID: "cred-conflict", Project: operationProject, Copy: f.state, HostRunNo: 1,
			OperationID: "op:attempt", Program: Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
			DirtyVersion: 2, ExportDirID: "stage-conflict",
		},
		Mode: "export",
		Stage: ProgramStage{
			StageID: "stage-conflict", ParentRegistration: f.state.RegistrationID, RelativeEntry: "out",
			FsID: "fs-1", HandleType: "dir", ReservationID: "res-conflict",
		},
	}, &SaveIntentOut{AtUTCns: 73})
	appendRecord(t, f.store, "op:conflict-start", &ProgramStartAsk{
		Project: operationProject, Obligation: f.obligation, AttemptOp: "op:attempt",
		CredentialID: "cred-conflict", IssuedOwner: f.owner, Copy: f.state, Action: "export", ArmID: "arm-1",
	}, &ProgramStartOut{AtUTCns: 74})
	appendRecord(t, f.store, "op:conflict-stopped", &StoppedAsk{
		Project: operationProject, OwnerOp: "op:attempt", Copy: f.state,
		Proof: StopProof{
			Stop: StopEvidence{
				Method: "cgroup", IssuerID: "host", InstanceID: "prog-1",
				ExecutionDomain: "domain-1", ArmID: "arm-1", OperationID: "op:attempt",
				Copy: f.state,
			},
			Disposition: "joined", SealID: "seal-conflict", LastWriteOrdinal: 1,
		},
	}, &StoppedOut{AtUTCns: 75})
}

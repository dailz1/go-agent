package fileversion

// The gate findings of row 44, each as the reviewer's input: an immutable
// decision identifier, a verified exit and cancellation, the opening kept
// as the saved source, one lane per conflict, an approval that names the
// current decision before any effect, and a decision that completes only
// in a terminal frame.

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// TestConflictDecisionIdentifierIsImmutable covers finding 44a: a decision
// identifier the conflict recorded before is a status query under any
// operation, an identifier that was superseded never becomes live again,
// and the fold refuses a record that reuses an identifier.
func TestConflictDecisionIdentifierIsImmutable(t *testing.T) {
	f := newConflictFixture(t, true)
	f.resolve(t, "op:a", "op:lane", "A", "adoptObserved", "", "")
	if second := f.resolve(t, "op:b", "op:lane", "B", "returnOriginal", "A", "A"); second.Status != ConflictRecorded {
		t.Fatalf("the superseding decision was recorded as %q", second.Status)
	}
	// A again under a fresh operation, naming B as the state it saw and
	// the decision it supersedes.
	again := f.resolve(t, "op:c", "op:lane", "A", "adoptObserved", "B", "B")
	if again.Status != ConflictSuperseded {
		t.Fatalf("the reused identifier was reported as %q, want superseded", again.Status)
	}
	f.requireNoRecord(t, "op:c", "conflict_decision")
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		if held := idx.ext.conflicts["conflict-1"].Decision; held != "B" {
			return errors.New("the conflict holds " + held + ", want B")
		}
		return nil
	}))
	// The old identifier authorizes nothing.
	_, err := f.workspace.HandoffStartConflict(t.Context(), f.handoff(t, "op:lane", "A", "adoptObserved"))
	requireError(t, err, ErrApprovalStale)
	f.requireNoChild(t, "op:lane")
	// A same-identifier retry under a new operation with the expected
	// state of its own time reports the status, not a stale state.
	retry := f.resolve(t, "op:a-again", "op:lane", "A", "adoptObserved", "", "")
	if retry.Status != ConflictSuperseded {
		t.Fatalf("the retry of the superseded identifier was reported as %q", retry.Status)
	}
	f.requireNoRecord(t, "op:a-again", "conflict_decision")
	// The fold refuses a record that reuses the identifier.
	digest, err := switchSelectionDigest(f.selection("op:lane", "adoptObserved"))
	requireOK(t, err)
	_, _, err = f.store.AppendOperation(t.Context(), "op:d", &ConflictDecisionAsk{
		Project: operationProject, Obligation: f.obligation, ConflictID: "conflict-1",
		DecisionID: "A", Copy: f.state, Choice: "adoptObserved", TargetV: f.selection("op:lane", "adoptObserved").TargetV,
		ObservedHead: f.observed.ID, SupersedesDecisionID: "B",
		Extension: ConflictDecisionExt{Holder: f.owner, SelectionDigest: digest},
	}, &ConflictDecisionOut{AtUTCns: 90})
	requireError(t, err, ErrCorruptLog)
}

// TestConflictHandoffVerifiesTheExitAndTheCancellation covers finding 44c:
// the handoff requires the exit of its own run at the copy it names, and a
// cancelled run is confirmed only by the settled redirect of its duty whose
// terminal proof is that exit. A missing exit, a foreign record, a proof of
// another terminal state and a no-start proof all refuse the handoff before
// any lane starts; a completed run needs no confirmation.
func TestConflictHandoffVerifiesTheExitAndTheCancellation(t *testing.T) {
	newFixture := func(t *testing.T) (*conflictFixture, ConflictHandoff) {
		f := newConflictFixture(t, true)
		f.resolve(t, "op:a", "op:lane", "A", "adoptObserved", "", "")
		return f, f.handoff(t, "op:lane", "A", "adoptObserved")
	}
	t.Run("missing exit and confirmation", func(t *testing.T) {
		f, req := newFixture(t)
		req.ExitRef, req.SessionTerminalRef = nil, nil
		_, err := f.workspace.HandoffStartConflict(t.Context(), req)
		requireError(t, err, ErrSavePending)
		f.requireNoChild(t, "op:lane")
	})
	t.Run("foreign record as the confirmation", func(t *testing.T) {
		f, req := newFixture(t)
		req.SessionTerminalRef = &f.conflict
		_, err := f.workspace.HandoffStartConflict(t.Context(), req)
		requireError(t, err, ErrInvalid)
		f.requireNoChild(t, "op:lane")
	})
	t.Run("confirmation of another terminal state", func(t *testing.T) {
		f, req := newFixture(t)
		// A second exit of the same duty is a legitimate terminal proof of
		// the fold, but not of the exit the handoff names.
		appendRecord(t, f.store, "op:conflict-exit-other", &RunExitAsk{
			Project: operationProject, Obligation: f.obligation, Owner: f.owner,
			LastC: f.state, ExitToken: "exit-other", ExitClass: "cancelled",
		}, &RunExitOut{AtUTCns: 44})
		other := holderRef(t, f.store, "op:conflict-exit-other", "run_exit")
		stale := f.settledRedirectFrozen(t, "op:stale", "S", &f.exit, nil, false)
		req.ExitRef = &other
		req.SessionTerminalRef = &stale
		_, err := f.workspace.HandoffStartConflict(t.Context(), req)
		requireError(t, err, ErrSavePending)
		f.requireNoChild(t, "op:lane")
	})
	t.Run("no-start proof contradicts the recorded run", func(t *testing.T) {
		f, _ := newFixture(t)
		// The run of the duty was established: a confirmation that proves no
		// run started is refused when it is recorded, and no record of the
		// kind can stand in for the exit of that run.
		baseline := holderRef(t, f.store, "op:switch-duty", "boundary_open")
		_, _, err := f.store.AppendOperation(t.Context(), "op:nostart:freeze", &RedirectFreezeAsk{
			Project: operationProject, RedirectID: "rd:op:nostart", Obligation: f.obligation, HostRunNo: 1,
			Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Owner: f.owner,
			SourceC: f.state, SourceV: f.base, SaveOp: "op:save", Stage: "W", Frozen: false,
		}, &RedirectFreezeOut{AtUTCns: 70})
		requireOK(t, err)
		_, _, err = f.store.AppendOperation(t.Context(), "op:nostart:confirmed", &RedirectConfirmedAsk{
			Project: operationProject, RedirectID: "rd:op:nostart", Obligation: f.obligation, HostRunNo: 1,
			Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Owner: f.owner, LastC: f.state,
			Origin: RedirectSettlement, NoStartProof: &baseline, Stage: "S", Frozen: false,
		}, &RedirectConfirmedOut{AtUTCns: 71})
		requireError(t, err, ErrCorruptLog)
		f.requireNoRecord(t, "op:nostart:confirmed", "redirect_confirmed")
	})
	t.Run("exit at another copy state", func(t *testing.T) {
		f, req := newFixture(t)
		req.Copy.Generation++
		_, err := f.workspace.HandoffStartConflict(t.Context(), req)
		requireError(t, err, ErrGenerationChanged)
		f.requireNoChild(t, "op:lane")
	})
	t.Run("a completed run needs no confirmation", func(t *testing.T) {
		f := newConflictFixture(t, false)
		f.exitRun(t, "done")
		f.resolve(t, "op:a", "op:lane", "A", "adoptObserved", "", "")
		req := f.handoff(t, "op:lane", "A", "adoptObserved")
		req.SessionTerminalRef = nil
		result, err := f.workspace.HandoffStartConflict(t.Context(), req)
		requireOK(t, err)
		if result.Switch == nil {
			t.Fatal("the handoff planned no switch")
		}
	})
}

// TestConflictSwitchSavesTheOpeningNotTheCompetitor covers finding 44b: the
// saved source of a conflict switch is the opening the copy showed when the
// conflict was recorded, with the edits made since, and never the competing
// head. The competitor stays the confirmed destination of the switch.
func TestConflictSwitchSavesTheOpeningNotTheCompetitor(t *testing.T) {
	for _, shape := range []string{"clean", "dirty"} {
		t.Run(shape, func(t *testing.T) {
			f := newConflictFixture(t, true)
			if shape == "dirty" {
				requireOK(t, os.WriteFile(filepath.Join(f.root, "a.txt"), []byte("mine"), 0o644))
			}
			f.resolve(t, "op:a", "op:lane", "A", "adoptObserved", "", "")
			result, err := f.workspace.HandoffStartConflict(t.Context(), f.handoff(t, "op:lane", "A", "adoptObserved"))
			requireOK(t, err)
			plan := *result.Switch
			entries, err := f.store.Manifest(t.Context(), plan.Source)
			requireOK(t, err)
			for _, entry := range entries {
				if entry.Path == "b.txt" {
					t.Fatalf("the saved source %v holds the competitor's %s", plan.Source, entry.Path)
				}
			}
			if shape == "clean" && (plan.Source != f.base.NodeID || !plan.Reused) {
				t.Fatalf("the unchanged source saved %v (reused %t), want the opening %v", plan.Source, plan.Reused, f.base.NodeID)
			}
			if shape == "dirty" {
				if plan.Source == f.base.NodeID {
					t.Fatal("the edits of the source were not saved")
				}
				requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
					node := idx.nodes[plan.Source]
					if node == nil || node.Parent != f.base.NodeID {
						return errors.New("the saved source is not a child of the opening")
					}
					return nil
				}))
				if content := manifestContent(t, f, entries, "a.txt"); content != "mine" {
					t.Fatalf("the saved source holds a.txt=%q, want the edit", content)
				}
			}
			if head, err := f.workspace.LineHead(t.Context(), f.line); err != nil || head != f.observed.ID {
				t.Fatalf("the plan moved the competing head to %v: %v", head, err)
			}
			// The competitor is the destination: the commit lands its file.
			f.commitConflictSwitch(t, plan, "A")
			if f.siteContent(t, "a.txt") != "two" || f.siteContent(t, "b.txt") != "winner" {
				t.Fatalf("the commit landed a.txt=%q b.txt=%q", f.siteContent(t, "a.txt"), f.siteContent(t, "b.txt"))
			}
			f.requireConflict(t, true)
		})
	}
}

func manifestContent(t *testing.T, f *conflictFixture, entries []ManifestEntry, path string) string {
	t.Helper()
	for _, entry := range entries {
		if entry.Path == path {
			object, err := f.store.openObject(entry.Entry.Hash, blobKind)
			requireOK(t, err)
			defer object.Close()
			data, err := io.ReadAll(object)
			requireOK(t, err)
			return string(data)
		}
	}
	return ""
}

// TestConflictAdmitsOneLanePerConflict covers finding 44b: one conflict has
// one live lane. A second request over the same conflict under another
// operation is refused at the shared admission, a superseding decision
// recorded under the live lane's own operation skips nothing, and the live
// lane is the one that continues.
func TestConflictAdmitsOneLanePerConflict(t *testing.T) {
	f := newConflictFixture(t, true)
	f.resolve(t, "op:a", "op:lane", "A", "adoptObserved", "", "")
	result, err := f.workspace.HandoffStartConflict(t.Context(), f.handoff(t, "op:lane", "A", "adoptObserved"))
	requireOK(t, err)
	second := f.switchFixture.request("op:second")
	second.ConflictRef = &f.conflict
	second.Selection = f.selection("op:lane", "adoptObserved")
	_, err = f.seat.PlanSwitch(t.Context(), second)
	requireError(t, err, ErrPendingWork)
	f.requireNoSwitchRequest(t, "op:second")
	_, err = f.seat.ResolveStartConflict(t.Context(), ConflictResolution{
		Operation: "op:lane", Seat: f.seat, Owner: f.owner, Obligation: f.obligation,
		ConflictRef: f.conflict, ConflictID: "conflict-1", Copy: f.state,
		OriginalV: f.base, ObservedHead: f.observed.ID,
		DecisionID: "B", Choice: "returnOriginal", Selection: f.selection("op:lane", "returnOriginal"),
		SupersedesDecisionID: "A", ExpectedDecision: "A",
	})
	requireError(t, err, ErrPendingWork)
	f.requireNoRecord(t, "op:lane", "conflict_decision")
	again, err := f.workspace.HandoffStartConflict(t.Context(), f.handoff(t, "op:lane", "A", "adoptObserved"))
	requireOK(t, err)
	if again.Switch == nil || again.Switch.Source != result.Switch.Source {
		t.Fatalf("the retry of the live lane planned %+v, want the source %v", again.Switch, result.Switch.Source)
	}
}

// TestStaleApprovalAuthorizesNoEffect covers finding 44b: an approval that
// names a superseded decision authorizes no effect. The application of a
// switch writes and prepares nothing, a branch registers no intent, and a
// decision superseded after the intent stops the materialization before it
// creates anything.
func TestStaleApprovalAuthorizesNoEffect(t *testing.T) {
	t.Run("switch", func(t *testing.T) {
		f := newConflictFixture(t, true)
		f.resolve(t, "op:a", "op:lane", "A", "adoptObserved", "", "")
		f.resolve(t, "op:b", "op:lane", "B", "adoptObserved", "A", "A")
		result, err := f.workspace.HandoffStartConflict(t.Context(), f.handoff(t, "op:lane", "B", "adoptObserved"))
		requireOK(t, err)
		plan := *result.Switch
		consent, grant := f.approval(plan)
		consent.DecisionID = "A"
		_, err = f.seat.ApplySwitch(t.Context(), SwitchApplyRequest{
			Seat: f.seat, Plan: plan, Grant: grant, Consent: consent, Capacity: f.capacity, Limits: f.limits,
		})
		requireError(t, err, ErrApprovalStale)
		f.requireNoRecord(t, "op:lane:prepare", "restore_prepared")
		if f.siteContent(t, "a.txt") != "two" {
			t.Fatal("the stale approval changed the site")
		}
		f.requireConflict(t, false)
		f.commitConflictSwitch(t, plan, "B")
		f.requireConflict(t, true)
	})
	t.Run("directory", func(t *testing.T) {
		f := newConflictFixture(t, true)
		f.resolve(t, "op:a", "op:branch", "A", "newDirectory", "", "")
		f.resolve(t, "op:b", "op:branch", "B", "newDirectory", "A", "A")
		f.settledRedirectFrozen(t, "op:settlement", "S", &f.exit, nil, false)
		stale := f.request("op:branch")
		stale.ConflictRef = &f.conflict
		stale.Approve = f.approveAs("A")
		_, err := f.seat.PlanBranch(t.Context(), stale)
		requireError(t, err, ErrApprovalStale)
		f.requireNoRecord(t, "op:branch", "dir_intent")
		f.requireNoRecord(t, "op:branch:plan", "plan_part")
		// The current decision registers the intent; a decision superseding
		// it afterwards stops the materialization before any effect.
		current := f.request("op:branch")
		current.ConflictRef = &f.conflict
		current.Approve = f.approveAs("B")
		intent, err := f.seat.PlanBranch(t.Context(), current)
		requireOK(t, err)
		appendRecord(t, f.store, "op:c", &ConflictDecisionAsk{
			Project: operationProject, Obligation: f.obligation, ConflictID: "conflict-1",
			DecisionID: "C", Copy: f.state, Choice: "newDirectory", TargetV: f.selection("op:branch", "newDirectory").TargetV,
			ObservedHead: f.observed.ID, SupersedesDecisionID: "B",
			Extension: ConflictDecisionExt{Holder: f.owner, SelectionDigest: "digest-c"},
		}, &ConflictDecisionOut{AtUTCns: 90})
		appendRecord(t, f.store, "op:branch:finished", &SourceFinishedAsk{
			Project: operationProject, Obligation: f.obligation, Copy: f.state, Owner: f.owner,
			SourceV: intent.Plan.SourceV, DecisionRef: holderRef(t, f.store, "op:b", "conflict_decision"),
		}, &SourceFinishedOut{AtUTCns: 91})
		settled := f.settledRedirectFrozen(t, "op:branch", "S", &f.exit, nil, false)
		_, err = f.workspace.HandoffBranch(t.Context(), BranchHandoff{
			Intent: "op:branch", Seat: f.seat, Owner: f.owner, SessionTerminalRef: &settled,
		})
		requireOK(t, err)
		_, err = f.materialize(t, intent)
		requireError(t, err, ErrApprovalStale)
		f.requireNoRecord(t, "op:branch:prepare", "dir_prepare")
		requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
			if copy := idx.ext.copies[intent.Plan.NewCopyID]; copy != nil {
				return errors.New("the refused materialization registered the copy")
			}
			return nil
		}))
		if _, err := os.Lstat(intent.Plan.Destination.CanonicalPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the refused materialization left a destination: %v", err)
		}
	})
}

// TestConflictDecisionCompletesOnlyInTerminalFrames covers finding 44c: a
// conflict decision completes in switch_commit or dir_complete alone. An
// adoption through the ordinary bind over a conflict is refused and leaves
// the conflict open, and a generic binding before the exit settles nothing.
func TestConflictDecisionCompletesOnlyInTerminalFrames(t *testing.T) {
	t.Run("unprepared adoption over a conflict", func(t *testing.T) {
		f := newConflictFixture(t, true)
		f.resolve(t, "op:a", "op:lane", "A", "returnOriginal", "", "")
		result, err := f.workspace.HandoffStartConflict(t.Context(), f.handoff(t, "op:lane", "A", "returnOriginal"))
		requireOK(t, err)
		consent, _ := f.approval(*result.Switch)
		consent.DecisionID = "A"
		_, err = f.seat.CommitSwitch(t.Context(), SwitchCommitRequest{Seat: f.seat, Plan: *result.Switch, Consent: consent})
		requireError(t, err, ErrInvalid)
		f.requireNoRecord(t, "op:lane:adopt", "bind")
		f.requireConflict(t, false)
		f.commitConflictSwitch(t, *result.Switch, "A")
		f.requireConflict(t, true)
	})
	t.Run("generic binding before the exit", func(t *testing.T) {
		f := newConflictFixture(t, false)
		f.resolve(t, "op:a", "op:lane", "A", "adoptObserved", "", "")
		_, err := f.workspace.TransferBinding(t.Context(), BindingTransfer{
			Project: operationProject, CopyID: "copy-1", Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
			Cause: BindCauseAdopt, Operation: "op:early",
			Expectation:  Expectation{CopyID: "copy-1", ExpectedLine: f.base.LineID, ExpectedGeneration: 1, AnchorNode: f.base.NodeID},
			Registration: f.workspace.Registration(), Version: f.base, DecisionID: "A",
		})
		requireOK(t, err)
		f.requireConflict(t, false)
		_, err = f.workspace.HandoffStartConflict(t.Context(), f.handoff(t, "op:lane", "A", "adoptObserved"))
		requireError(t, err, ErrPendingWork)
		f.requireNoChild(t, "op:lane")
	})
}

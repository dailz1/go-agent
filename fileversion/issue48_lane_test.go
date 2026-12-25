package fileversion

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestIssue48CancelledAdoption(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	q := f.requestTo("op:idle", f.base)
	q.Selection.Route = switchRouteHead
	plan, err := f.seat.PlanSwitch(ctx, q)
	requireOK(t, err)
	consent, _ := f.approval(plan)
	_, err = f.workspace.CancelBranch(ctx, BranchCancel{Seat: f.seat, Owner: f.owner, Intent: q.Operation, DecisionID: "withdraw"})
	requireOK(t, err)
	_, err = f.seat.CommitSwitch(ctx, SwitchCommitRequest{Seat: f.seat, Plan: plan, Consent: consent})
	requireError(t, err, ErrBranchCancelled)
	if _, ok := f.workspace.recordRef(ctx, "op:idle:adopt", "bind"); ok {
		t.Fatal("the cancelled request adopted its target")
	}
}

func TestIssue48AdoptionReplay(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	q := f.requestTo("op:idle", f.base)
	q.Selection.Route = switchRouteHead
	plan, err := f.seat.PlanSwitch(ctx, q)
	requireOK(t, err)
	consent, _ := f.approval(plan)
	req := SwitchCommitRequest{Seat: f.seat, Plan: plan, Consent: consent}
	first, err := f.seat.CommitSwitch(ctx, req)
	requireOK(t, err)
	if !first.Adopted {
		t.Fatal("the first commit was not an adoption")
	}
	commitNode(t, f.store, "op:other", NodeRequest{Line: f.line, Parent: f.node, Changes: []Change{blobChange("late.txt", "late", 0o644)}})
	again, err := f.seat.CommitSwitch(ctx, req)
	requireOK(t, err)
	if again != first {
		t.Fatalf("the retry answered %+v, the first commit answered %+v", again, first)
	}
}

func TestIssue48CancelAfterLanding(t *testing.T) {
	t.Run("committed", func(t *testing.T) {
		ctx := t.Context()
		f := newSwitchFixture(t)
		plan, err := f.seat.PlanSwitch(ctx, f.request("op:landed"))
		requireOK(t, err)
		ap := f.applyRequest(plan)
		out, err := f.seat.ApplySwitch(ctx, ap)
		requireOK(t, err)
		_, err = f.seat.CommitSwitch(ctx, commitRequest(f, plan, out, ap))
		requireOK(t, err)
		_, err = f.workspace.CancelBranch(ctx, BranchCancel{Seat: f.seat, Owner: f.owner, Intent: "op:landed", DecisionID: "withdraw"})
		requireError(t, err, ErrInvalid)
		if _, ok := f.workspace.recordRef(ctx, "op:landed:cancel", "operation_cancel"); ok {
			t.Fatal("the landed switch was cancelled")
		}
	})
	t.Run("armed", func(t *testing.T) {
		ctx := t.Context()
		f := newSwitchFixture(t)
		plan, err := f.seat.PlanSwitch(ctx, f.request("op:armed"))
		requireOK(t, err)
		ap := f.applyRequest(plan)
		out, err := f.seat.ApplySwitch(ctx, ap)
		requireOK(t, err)
		if !out.Prepared || len(out.Writes) == 0 {
			t.Fatal("the application did not arm the switch")
		}
		_, err = f.workspace.CancelBranch(ctx, BranchCancel{Seat: f.seat, Owner: f.owner, Intent: "op:armed", DecisionID: "withdraw"})
		requireError(t, err, ErrRecoveryRequired)
		if _, ok := f.workspace.recordRef(ctx, "op:armed:cancel", "operation_cancel"); ok {
			t.Fatal("the armed switch was cancelled")
		}
	})
}

func TestIssue48CancelledName(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	first := f.request("op:first")
	first.Selection.Route = switchRouteNewLine
	first.Selection.NewLineName = "back"
	_, err := f.seat.PlanSwitch(ctx, first)
	requireOK(t, err)
	_, err = f.workspace.CancelBranch(ctx, BranchCancel{Seat: f.seat, Owner: f.owner, Intent: "op:first", DecisionID: "withdraw"})
	requireOK(t, err)
	second := f.request("op:second")
	second.Selection.Route = switchRouteNewLine
	second.Selection.NewLineName = "back"
	plan, err := f.seat.PlanSwitch(ctx, second)
	requireOK(t, err)
	ap := f.applyRequest(plan)
	out, err := f.seat.ApplySwitch(ctx, ap)
	requireOK(t, err)
	_, err = f.seat.CommitSwitch(ctx, commitRequest(f, plan, out, ap))
	requireOK(t, err)
	requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
		if idx.names["back"] == 0 {
			return errors.New("the line of the superseding operation was not opened")
		}
		return nil
	}))
}

type issue48DuringAllocate struct {
	fsys
	during func()
}

func (d *issue48DuringAllocate) Fallocate(f file, off, length int64) error {
	if d.during != nil {
		callback := d.during
		d.during = nil
		callback()
	}
	return d.fsys.Fallocate(f, off, length)
}

func TestIssue48ReserveRace(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	q := f.request("op:delta")
	plan, err := f.seat.PlanSwitch(ctx, q)
	requireOK(t, err)
	original := f.workspace.store.fs
	defer func() { f.workspace.store.fs = original }()
	f.workspace.store.fs = &issue48DuringAllocate{fsys: original, during: func() {
		_, err := f.workspace.CancelBranch(ctx, BranchCancel{Intent: q.Operation, DecisionID: "withdraw", Owner: f.owner, Seat: f.seat})
		requireOK(t, err)
	}}
	out, err := f.seat.ApplySwitch(ctx, f.applyRequest(plan))
	requireError(t, err, ErrBranchCancelled)
	if out.Prepared || len(out.Writes) != 0 {
		t.Fatal("the cancelled operation armed or wrote")
	}
	for _, record := range [][2]string{{"op:delta:reserve", "reserve"}, {"op:delta:prepare", "restore_prepared"}} {
		if _, ok := f.workspace.recordRef(ctx, record[0], record[1]); ok {
			t.Fatalf("the cancelled operation recorded %s", record[1])
		}
	}
}

func TestIssue48ExitDuringAllocate(t *testing.T) {
	ctx := t.Context()
	f := newConflictFixture(t, false)
	f.exitRun(t, "cancelled")
	f.resolve(t, "op:a", "op:lane", "A", "adoptObserved", "", "")
	r, err := f.workspace.HandoffStartConflict(ctx, f.handoff(t, "op:lane", "A", "adoptObserved"))
	requireOK(t, err)
	ap := f.applyRequest(*r.Switch)
	ap.Consent.DecisionID = "A"
	original := f.workspace.store.fs
	defer func() { f.workspace.store.fs = original }()
	f.workspace.store.fs = &issue48DuringAllocate{fsys: original, during: func() {
		_, err := f.workspace.RecordExecution(ctx, ExecutionRecord{Kind: "exit", Operation: "op:later", Owner: f.owner, Obligation: f.obligation, LastC: f.state, ExitClass: "cancelled"})
		requireOK(t, err)
	}}
	out, err := f.seat.ApplySwitch(ctx, ap)
	requireError(t, err, ErrSavePending)
	if out.Prepared || len(out.Writes) != 0 {
		t.Fatal("the application armed or wrote after the exits of the duty changed")
	}
	f.requireNoRecord(t, "op:lane:prepare", "restore_prepared")
	f.requireNoRecord(t, "op:lane:reserve", "reserve")
	f.requireConflict(t, false)
}

func TestIssue48WriteGuardAtIntent(t *testing.T) {
	f := newWriteFixture(t)
	read := f.readForUpdate(t, "new.txt")
	row := f.row("new.txt", []string{"create"}, read.State, read.ReadID)
	req := f.request(1, row, read, "hello", 0o644)
	req.laneGuard = func(*index) error { return ErrSavePending }
	_, err := f.workspace.Create(t.Context(), f.seat, req)
	requireError(t, err, ErrSavePending)
	if f.exists(t, "new.txt") {
		t.Fatal("the refused write installed the file")
	}
	entries, err := os.ReadDir(filepath.Join(f.store.root, objectsName, "tmp"))
	requireOK(t, err)
	if len(entries) != 0 {
		t.Fatalf("the refused write left %d staged objects", len(entries))
	}
}

func TestIssue48WriteGuardAtMutation(t *testing.T) {
	f := newWriteFixture(t)
	read := f.readForUpdate(t, "new.txt")
	row := f.row("new.txt", []string{"create"}, read.State, read.ReadID)
	req := f.request(1, row, read, "hello", 0o644)
	calls := 0
	req.laneGuard = func(*index) error {
		calls++
		if calls == 1 {
			return nil
		}
		return ErrSavePending
	}
	_, err := f.workspace.Create(t.Context(), f.seat, req)
	requireError(t, err, ErrSavePending)
	if calls != 2 {
		t.Fatalf("the guard ran %d times, want once under the lock of the intent and once under the lock of the mutation", calls)
	}
	if f.exists(t, "new.txt") {
		t.Fatal("the refused write installed the file")
	}
	if _, found, err := f.workspace.WriteReceiptAt(t.Context(), f.operation, 1); err != nil || found {
		t.Fatal("the refused write left a receipt")
	}
	entries, err := os.ReadDir(filepath.Join(f.store.root, objectsName, "tmp"))
	requireOK(t, err)
	if len(entries) != 0 {
		t.Fatalf("the refused write left %d staged objects", len(entries))
	}
}

func TestIssue48CommitLock(t *testing.T) {
	for _, mode := range []string{"cancel", "exit"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			f := newConflictFixture(t, false)
			f.exitRun(t, "completed")
			f.resolve(t, "op:a", "op:lane", "A", "adoptObserved", "", "")
			r, err := f.workspace.HandoffStartConflict(ctx, f.bareHandoff("op:lane", "A", "adoptObserved"))
			requireOK(t, err)
			ap := f.applyRequest(*r.Switch)
			ap.Consent.DecisionID = "A"
			out, err := f.seat.ApplySwitch(ctx, ap)
			requireOK(t, err)
			req := commitRequest(f.switchFixture, *r.Switch, out, ap)
			staged := map[Hash]stagedObject{}
			observation, err := f.workspace.switchObservationTree(ctx, req.Plan.Rows, staged)
			requireOK(t, err)
			want := ErrBranchCancelled
			if mode == "cancel" {
				requestRef, ok := f.workspace.recordRef(ctx, "op:lane", "switch_request")
				if !ok {
					t.Fatal("the lane recorded no request")
				}
				requireOK(t, f.workspace.withProject(ctx, func(idx *index) error {
					_, err := f.workspace.appendSwitchRecord("op:lane:cancel", &OperationCancelAsk{
						Project: f.workspace.project, OwnerRef: requestRef, DecisionID: "late", Owner: f.owner,
						Reason: "the cancellation landed after the commit read the lane",
					}, &OperationCancelOut{AtUTCns: timeNow().UnixNano()}, nil)
					return err
				}))
			} else {
				want = ErrInvalid
				later := f.state
				later.Generation++
				_, err := f.workspace.RecordExecution(ctx, ExecutionRecord{Kind: "exit", Operation: "op:later", Owner: f.owner, Obligation: f.obligation, LastC: later, ExitClass: "completed"})
				requireOK(t, err)
			}
			var result SwitchCommitResult
			err = f.workspace.withProject(ctx, func(idx *index) error {
				return f.workspace.commitSwitch(idx, req, observation, staged, &result)
			})
			requireError(t, err, want)
			f.requireNoRecord(t, "op:lane:commit", "switch_commit")
			f.requireConflict(t, false)
		})
	}
}

func TestIssue48TwoLanes(t *testing.T) {
	t.Run("fresh", func(t *testing.T) {
		ctx := t.Context()
		f := newConflictFixture(t, false)
		f.exitRun(t, "completed")
		h := f.bareHandoff("op:first", "A", "returnOriginal")
		q := ConflictResolution{Operation: "op:a", Seat: f.seat, Owner: f.owner, Obligation: f.obligation, ConflictRef: f.conflict, ConflictID: "conflict-1", Copy: f.state, OriginalV: f.base, ObservedHead: f.observed.ID, DecisionID: "A", Choice: "returnOriginal", Selection: h.Selection}
		_, err := f.seat.ResolveStartConflict(ctx, q)
		requireOK(t, err)
		r, err := f.workspace.HandoffStartConflict(ctx, h)
		requireOK(t, err)
		cached := f.applyRequest(*r.Switch)
		cached.Consent.DecisionID = "A"
		_, err = f.workspace.CancelBranch(ctx, BranchCancel{Intent: h.Operation, Owner: f.owner, Seat: f.seat, DecisionID: "cancel", Reason: "withdraw"})
		requireOK(t, err)
		h.Operation = "op:second"
		second, err := f.workspace.HandoffStartConflict(ctx, h)
		requireOK(t, err)
		ap := f.applyRequest(*second.Switch)
		ap.Consent.DecisionID = "A"
		valid, err := f.seat.ApplySwitch(ctx, ap)
		requireOK(t, err)
		old, err := f.seat.ApplySwitch(ctx, cached)
		requireError(t, err, ErrBranchCancelled)
		if old.Prepared || len(old.Writes) != 0 {
			t.Fatal("the cancelled plan armed after its successor")
		}
		f.requireNoRecord(t, "op:first:prepare", "restore_prepared")
		result, err := f.seat.CommitSwitch(ctx, commitRequest(f.switchFixture, *second.Switch, valid, ap))
		requireOK(t, err)
		if result.Commit == (RecordRef{}) {
			t.Fatal("the successor did not land")
		}
	})
	t.Run("historical", func(t *testing.T) {
		ctx := t.Context()
		f := newConflictFixture(t, false)
		f.exitRun(t, "completed")
		first := f.bareHandoff("op:first", "A", "returnOriginal")
		q := ConflictResolution{Operation: "op:a", Seat: f.seat, Owner: f.owner, Obligation: f.obligation, ConflictRef: f.conflict, ConflictID: "conflict-1", Copy: f.state, OriginalV: f.base, ObservedHead: f.observed.ID, DecisionID: "A", Choice: "returnOriginal", Selection: first.Selection}
		_, err := f.seat.ResolveStartConflict(ctx, q)
		requireOK(t, err)
		r, err := f.workspace.HandoffStartConflict(ctx, first)
		requireOK(t, err)
		cached := f.applyRequest(*r.Switch)
		cached.Consent.DecisionID = "A"
		armed, err := f.seat.ApplySwitch(ctx, cached)
		requireOK(t, err)
		requestRef, ok := f.workspace.recordRef(ctx, "op:first", "switch_request")
		if !ok {
			t.Fatal("the first lane recorded no request")
		}
		requireOK(t, f.workspace.withProject(ctx, func(idx *index) error {
			stage := ""
			if state := idx.ext.switches["op:first"]; state != nil {
				stage = state.Stage
			}
			_, err := f.workspace.appendSwitchRecord("op:first:cancel", &OperationCancelAsk{
				Project: f.workspace.project, OwnerRef: requestRef, DecisionID: "legacy", Owner: f.owner,
				ExpectedStage: stage, Reason: "an older version cancelled an armed lane",
			}, &OperationCancelOut{AtUTCns: timeNow().UnixNano()}, nil)
			return err
		}))
		_, err = f.seat.CommitSwitch(ctx, commitRequest(f.switchFixture, *r.Switch, armed, cached))
		requireError(t, err, ErrBranchCancelled)
		f.requireNoRecord(t, "op:first:commit", "switch_commit")
		f.requireConflict(t, false)
	})
}

func TestIssue48DirectoryCuts(t *testing.T) {
	for _, stage := range []string{branchCutBeforePrepare, branchCutPlace, branchCutBeforeComplete, branchCutAfterLine} {
		t.Run(stage, func(t *testing.T) {
			ctx := t.Context()
			f := newConflictFixture(t, false)
			f.exitRun(t, "cancelled")
			f.resolve(t, "op:a", "op:lane", "A", "newDirectory", "", "")
			r, err := f.workspace.HandoffStartConflict(ctx, f.handoff(t, "op:lane", "A", "newDirectory"))
			requireOK(t, err)
			var destinationExists bool
			armCut(t, stage, func() {
				_, err := f.workspace.RecordExecution(ctx, ExecutionRecord{Kind: "exit", Operation: "op:later", Owner: f.owner, Obligation: f.obligation, LastC: f.state, ExitClass: "cancelled"})
				requireOK(t, err)
				_, statErr := os.Stat(r.Branch.Plan.Destination.CanonicalPath)
				destinationExists = statErr == nil
			}, false)
			out, err := f.materialize(t, *r.Branch)
			requireError(t, err, ErrSavePending)
			if out.Completed {
				t.Fatal("the directory completed after the exits of the duty changed")
			}
			f.requireNoRecord(t, "op:lane:complete", "dir_complete")
			f.requireConflict(t, false)
			if stage == branchCutBeforePrepare && destinationExists {
				t.Fatal("the destination was created before the preparation was recorded")
			}
			if stage != branchCutBeforePrepare && !destinationExists {
				t.Fatal("the destination of this cut should exist")
			}
			if stage == branchCutBeforePrepare {
				if _, err := os.Stat(r.Branch.Plan.Destination.CanonicalPath); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("the destination was created after the exits of the duty changed")
				}
			}
			lines, err := f.store.Lines(ctx)
			requireOK(t, err)
			want := 1
			if stage == branchCutAfterLine {
				want = 2
			}
			if len(lines) != want {
				t.Fatalf("%d lines are visible, want %d: %v", len(lines), want, lines)
			}
		})
	}
}

func TestIssue48CancelReleases(t *testing.T) {
	t.Run("successor", func(t *testing.T) {
		ctx := t.Context()
		f := newBranchFixture(t)
		intent := f.plan(t, "op:race")
		f.handoff(t, intent)
		f.recordPreparation(t, "op:race")
		_, err := f.workspace.CancelBranch(ctx, BranchCancel{Intent: "op:race", Owner: f.owner, DecisionID: "cancel", Successor: true})
		requireOK(t, err)
		requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
			if holders := idx.ext.resPins[reservationTarget+"/"+intent.Plan.Destination.CanonicalPath]; len(holders) != 0 {
				return fmt.Errorf("the cancelled branch still holds its destination: %v", holders)
			}
			for _, held := range [][2]string{{"op:race:prepare", "dir_prepare"}, {"op:race:handoff", "dir_handoff"}} {
				if holderPending(idx, held[0], held[1]) {
					return fmt.Errorf("the cancelled branch still holds %q", held[0])
				}
			}
			return nil
		}))
	})
	t.Run("replay", func(t *testing.T) {
		ctx := t.Context()
		f := newBranchFixture(t)
		intent := f.plan(t, "op:race")
		f.handoff(t, intent)
		armCut(t, branchCutBeforePrepare, nil, true)
		_, err := f.materialize(t, intent)
		requireError(t, err, ErrRecoveryRequired)
		if _, ok := f.workspace.recordRef(ctx, "op:race:reserve", "reserve"); !ok {
			t.Fatal("the interrupted materialization reserved no capacity")
		}
		requestRef, ok := f.workspace.recordRef(ctx, "op:race", "switch_request")
		if !ok {
			t.Fatal("the branch recorded no request")
		}
		requireOK(t, f.workspace.withProject(ctx, func(idx *index) error {
			_, err := f.workspace.appendSwitchRecord("op:race:cancel", &OperationCancelAsk{
				Project: f.workspace.project, OwnerRef: requestRef, DecisionID: "legacy", Owner: f.owner,
				ExpectedStage: "handoff", Reason: "the release never ran",
			}, &OperationCancelOut{AtUTCns: timeNow().UnixNano()}, nil)
			return err
		}))
		ref, err := f.workspace.CancelBranch(ctx, BranchCancel{Intent: "op:race", Owner: f.owner, DecisionID: "legacy", Reason: "the release never ran"})
		requireOK(t, err)
		if ref.Step != "operation_cancel" {
			t.Fatalf("the replay answered %v", ref)
		}
		if _, ok := f.workspace.recordRef(ctx, "op:race:release", "reserve_release"); !ok {
			t.Fatal("the replay did not release the capacity")
		}
	})
}

package fileversion

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type issue48DuringStage struct {
	fsys
	during func()
}

func (d *issue48DuringStage) OpenFile(name string, flag int, perm os.FileMode) (file, error) {
	if d.during != nil && flag&os.O_EXCL != 0 && strings.Contains(filepath.ToSlash(name), "/"+objectsName+"/tmp/") {
		callback := d.during
		d.during = nil
		callback()
	}
	return d.fsys.OpenFile(name, flag, perm)
}

func TestIssue48BeforePreparation(t *testing.T) {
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
			original := f.workspace.store.fs
			defer func() { f.workspace.store.fs = original }()
			want := ErrBranchCancelled
			f.workspace.store.fs = &issue48DuringStage{fsys: original, during: func() {
				if mode == "cancel" {
					_, err := f.workspace.CancelBranch(ctx, BranchCancel{Intent: "op:lane", Seat: f.seat, Owner: f.owner, DecisionID: "withdraw"})
					requireOK(t, err)
					return
				}
				want = ErrInvalid
				later := f.state
				later.Generation++
				_, err := f.workspace.RecordExecution(ctx, ExecutionRecord{Kind: "exit", Operation: "op:later", Owner: f.owner, Obligation: f.obligation, LastC: later, ExitClass: "completed"})
				requireOK(t, err)
			}}
			out, err := f.seat.ApplySwitch(ctx, ap)
			requireError(t, err, want)
			if out.Prepared || len(out.Writes) != 0 {
				t.Fatal("the lane armed or wrote after its authority changed")
			}
			f.requireNoRecord(t, "op:lane:prepare", "restore_prepared")
			f.requireConflict(t, false)
		})
	}
}

func TestIssue48ForeignCancelRecord(t *testing.T) {
	t.Run("cancelled under another record ID", func(t *testing.T) {
		ctx := t.Context()
		f := newConflictFixture(t, false)
		f.exitRun(t, "completed")
		f.resolve(t, "op:a", "op:lane", "A", "adoptObserved", "", "")
		r, err := f.workspace.HandoffStartConflict(ctx, f.bareHandoff("op:lane", "A", "adoptObserved"))
		requireOK(t, err)
		ap := f.applyRequest(*r.Switch)
		ap.Consent.DecisionID = "A"
		requestRef, ok := f.workspace.recordRef(ctx, "op:lane", "switch_request")
		if !ok {
			t.Fatal("the lane recorded no request")
		}
		requireOK(t, f.workspace.withProject(ctx, func(idx *index) error {
			stage := ""
			if state := idx.ext.switches["op:lane"]; state != nil {
				stage = state.Stage
			}
			_, err := f.workspace.appendSwitchRecord("withdraw-1", &OperationCancelAsk{
				Project: f.workspace.project, OwnerRef: requestRef, DecisionID: "withdraw", Owner: f.owner,
				ExpectedStage: stage, Reason: "the record carries an ID of its own",
			}, &OperationCancelOut{AtUTCns: timeNow().UnixNano()}, nil)
			return err
		}))
		out, err := f.seat.ApplySwitch(ctx, ap)
		requireError(t, err, ErrBranchCancelled)
		if out.Prepared || len(out.Writes) != 0 {
			t.Fatal("the cancelled lane armed or wrote")
		}
	})
	t.Run("a cancellation at this key for another owner", func(t *testing.T) {
		ctx := t.Context()
		f := newSwitchFixture(t)
		first := f.request("op:first")
		first.Selection.Route = switchRouteNewLine
		first.Selection.NewLineName = "back"
		_, err := f.seat.PlanSwitch(ctx, first)
		requireOK(t, err)
		second := f.request("op:second")
		second.Selection.Route = switchRouteNewLine
		second.Selection.NewLineName = "front"
		_, err = f.seat.PlanSwitch(ctx, second)
		requireOK(t, err)
		ownerRef, ok := f.workspace.recordRef(ctx, "op:second", "switch_request")
		if !ok {
			t.Fatal("the second request was not recorded")
		}
		requireOK(t, f.workspace.withProject(ctx, func(idx *index) error {
			stage := ""
			if state := idx.ext.switches["op:second"]; state != nil {
				stage = state.Stage
			}
			_, err := f.workspace.appendSwitchRecord("op:first:cancel", &OperationCancelAsk{
				Project: f.workspace.project, OwnerRef: ownerRef, DecisionID: "withdraw", Owner: f.owner,
				ExpectedStage: stage, Reason: "the record sits at the key of another request",
			}, &OperationCancelOut{AtUTCns: timeNow().UnixNano()}, nil)
			return err
		}))
		requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
			if taken, _ := switchLineNameTaken(idx, "back"); !taken {
				return errors.New("the live request lost its name to the cancellation of another owner")
			}
			if taken, _ := switchLineNameTaken(idx, "front"); taken {
				return errors.New("the cancelled request still claims its name")
			}
			return nil
		}))
	})
}

func TestIssue48BranchReserveRace(t *testing.T) {
	ctx := t.Context()
	f := newBranchFixture(t)
	intent := f.plan(t, "op:race")
	f.handoff(t, intent)
	original := f.workspace.store.fs
	defer func() { f.workspace.store.fs = original }()
	f.workspace.store.fs = &issue48DuringAllocate{fsys: original, during: func() {
		_, err := f.workspace.CancelBranch(ctx, BranchCancel{Intent: "op:race", Owner: f.owner, DecisionID: "cancel"})
		requireOK(t, err)
	}}
	_, err := f.materialize(t, intent)
	requireError(t, err, ErrBranchCancelled)
	f.requireNoRecord(t, "op:race:reserve", "reserve")
	f.requireNoRecord(t, "op:race:prepare", "dir_prepare")
}

func TestIssue48ReleaseLookup(t *testing.T) {
	t.Run("long operation", func(t *testing.T) {
		ctx := t.Context()
		f := newSwitchFixture(t)
		op := OperationID(strings.Repeat("o", 121))
		plan, err := f.seat.PlanSwitch(ctx, f.request(op))
		requireOK(t, err)
		apply := f.applyRequest(plan)
		target, err := f.workspace.verifySwitchTarget(ctx, plan.Target.NodeID)
		requireOK(t, err)
		rows, err := f.workspace.switchRowsFromPlan(ctx, plan, target)
		requireOK(t, err)
		reservations, err := f.workspace.reserveSwitchCapacity(ctx, apply, rows, nil)
		requireOK(t, err)
		_, err = f.workspace.CancelBranch(ctx, BranchCancel{Seat: f.seat, Owner: f.owner, Intent: op, DecisionID: "withdraw"})
		requireOK(t, err)
		requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
			for _, stored := range idx.receipts {
				if stored.kind != "reserve_release" {
					continue
				}
				var ask ReserveReleaseAsk
				if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
					return err
				}
				if ask.OwnerOp == op && len(ask.ReservationIDs) == len(reservations) {
					return nil
				}
			}
			return errors.New("the cancellation released no reservation of the long operation")
		}))
	})
	t.Run("already released", func(t *testing.T) {
		ctx := t.Context()
		f := newBranchFixture(t)
		intent := f.plan(t, "op:race")
		f.handoff(t, intent)
		armCut(t, branchCutBeforePrepare, nil, true)
		_, err := f.materialize(t, intent)
		requireError(t, err, ErrRecoveryRequired)
		var ids []string
		requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
			var err error
			ids, err = reservationIDsOf(idx, "op:race")
			return err
		}))
		if len(ids) == 0 {
			t.Fatal("the interrupted materialization reserved no capacity")
		}
		requestRef, ok := f.workspace.recordRef(ctx, "op:race", "switch_request")
		if !ok {
			t.Fatal("the branch recorded no request")
		}
		requireOK(t, f.workspace.withProject(ctx, func(idx *index) error {
			stage := ""
			if state := idx.ext.dirs["op:race"]; state != nil {
				stage = state.Stage
			}
			_, err := f.workspace.appendSwitchRecord("op:race:cancel", &OperationCancelAsk{
				Project: f.workspace.project, OwnerRef: requestRef, DecisionID: "cancel", Owner: f.owner,
				ExpectedStage: stage, Reason: "interrupted before the release",
			}, &OperationCancelOut{AtUTCns: timeNow().UnixNano()}, nil)
			return err
		}))
		cancelRef, ok := f.workspace.recordRef(ctx, "op:race:cancel", "operation_cancel")
		if !ok {
			t.Fatal("the cancellation was not recorded")
		}
		requireOK(t, f.capacity.Release(ctx, f.store, "op:sweep", ReserveReleaseAsk{
			Project: f.workspace.project, OwnerOp: "op:race", ReservationIDs: ids, TerminalRef: cancelRef,
		}))
		ref, err := f.workspace.CancelBranch(ctx, BranchCancel{Intent: "op:race", Owner: f.owner, DecisionID: "cancel", Reason: "interrupted before the release"})
		requireOK(t, err)
		if ref.Step != "operation_cancel" {
			t.Fatalf("the replay answered %v", ref)
		}
	})
	t.Run("foreign owner", func(t *testing.T) {
		idx := newIndex()
		out, err := encodeCanonical(ReserveOut{ReservationIDs: []string{"foreign-1"}})
		requireOK(t, err)
		foreign, err := encodeCanonical(ReserveAsk{Project: operationProject, OwnerOp: "op:other"})
		requireOK(t, err)
		idx.receipts[receiptKey{"op:race:reserve", "reserve"}] = receipt{seq: 5, kind: "reserve", ask: foreign, out: out}
		ids, err := reservationIDsOf(idx, "op:race")
		requireOK(t, err)
		if len(ids) != 0 {
			t.Fatalf("the lookup returned the reservation of another owner: %v", ids)
		}
		own, err := encodeCanonical(ReserveAsk{Project: operationProject, OwnerOp: "op:race"})
		requireOK(t, err)
		idx.receipts[receiptKey{"op:race:reserve", "reserve"}] = receipt{seq: 5, kind: "reserve", ask: own, out: out}
		ids, err = reservationIDsOf(idx, "op:race")
		requireOK(t, err)
		if len(ids) != 1 || ids[0] != "foreign-1" {
			t.Fatalf("the lookup returned %v", ids)
		}
	})
}

func TestIssue48AdoptionReplayInputs(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	q := f.requestTo("op:idle", f.base)
	q.Selection.Route = switchRouteHead
	plan, err := f.seat.PlanSwitch(ctx, q)
	requireOK(t, err)
	consent, _ := f.approval(plan)
	_, err = f.seat.CommitSwitch(ctx, SwitchCommitRequest{Seat: f.seat, Plan: plan, Consent: consent})
	requireOK(t, err)
	other := consent
	other.DecisionID = "decision-2"
	_, err = f.seat.CommitSwitch(ctx, SwitchCommitRequest{Seat: f.seat, Plan: plan, Consent: other})
	requireError(t, err, ErrOperationMismatch)
}

func TestIssue48ConflictWinnerByRecord(t *testing.T) {
	idx := newIndex()
	askBytes := func(v any) json.RawMessage {
		raw, err := encodeCanonical(v)
		requireOK(t, err)
		return raw
	}
	first := RecordRef{Seq: 10, Op: "op:conflict-a", Step: "head_conflict"}
	bare := RecordRef{Op: "op:conflict-b", Step: "head_conflict"}
	idx.receipts[receiptKey{"op:conflict-a", "head_conflict"}] = receipt{seq: 10, kind: "head_conflict", ask: askBytes(HeadConflictAsk{
		Project: operationProject, Obligation: "ob-1", ConflictID: "conflict-1",
	})}
	idx.receipts[receiptKey{"op:conflict-b", "head_conflict"}] = receipt{seq: 20, kind: "head_conflict", ask: askBytes(HeadConflictAsk{
		Project: operationProject, Obligation: "ob-2", ConflictID: "conflict-1",
	})}
	idx.ext.records[recordKey("op:conflict-a", "head_conflict")] = recordInfo{Kind: "head_conflict", Seq: 10, Op: "op:conflict-a", Step: "head_conflict"}
	idx.ext.records[recordKey("op:conflict-b", "head_conflict")] = recordInfo{Kind: "head_conflict", Seq: 20, Op: "op:conflict-b", Step: "head_conflict"}
	idx.receipts[receiptKey{"op:lane-a", "switch_commit"}] = receipt{seq: 30, kind: "switch_commit", ask: askBytes(SwitchCommitAsk{
		Project: operationProject,
		Bind:    BindPlus{DecisionFinish: &DecisionFinish{Obligation: "ob-1", ConflictID: "conflict-1", DecisionID: "A", ConflictRef: &first}},
	})}
	idx.receipts[receiptKey{"op:lane-b", "switch_commit"}] = receipt{seq: 40, kind: "switch_commit", ask: askBytes(SwitchCommitAsk{
		Project: operationProject,
		Bind:    BindPlus{DecisionFinish: &DecisionFinish{Obligation: "ob-2", ConflictID: "conflict-1", DecisionID: "B", ConflictRef: &bare}},
	})}
	for _, tc := range []struct {
		obligation ObligationID
		decision   string
		seq        uint64
		want       string
	}{
		{"ob-1", "A", 25, ConflictCompleted},
		{"ob-1", "X", 25, ConflictSuperseded},
		{"ob-2", "B", 45, ConflictCompleted},
		{"ob-2", "Y", 45, ConflictSuperseded},
	} {
		if got := closedConflictStatus(idx, "conflict-1", tc.obligation, tc.decision, tc.seq); got != tc.want {
			t.Fatalf("the decision %q of %q answered %q, want %q", tc.decision, tc.obligation, got, tc.want)
		}
	}
	owner := Owner{HolderID: "holder-1", ClaimEpoch: 1}
	selection := Selection{Action: switchActionWhole, Route: switchRouteHead, TargetV: VersionRef{LineID: 1, NodeID: 3}}
	digest, err := switchSelectionDigest(selection)
	requireOK(t, err)
	held := CopyState{CopyID: "copy-1", RegistrationID: "reg-1", Generation: 1}
	idx.receipts[receiptKey{"op:decision-a", "conflict_decision"}] = receipt{seq: 25, kind: "conflict_decision", ask: askBytes(ConflictDecisionAsk{
		Project: operationProject, Obligation: "ob-1", ConflictID: "conflict-1", DecisionID: "A", Copy: held,
		Choice: "adoptObserved", TargetV: selection.TargetV, ObservedHead: 3,
		Extension: ConflictDecisionExt{Holder: owner, SelectionDigest: digest},
	})}
	idx.ext.conflicts["conflict-1"] = &conflictState{ID: "conflict-1", Obligation: "ob-2", Decision: "B"}
	result, err := knownConflictResolution(idx, RecordRef{Seq: 25, Op: "op:decision-a", Step: "conflict_decision"}, ConflictResolution{
		ConflictID: "conflict-1", DecisionID: "A", Choice: "adoptObserved", Copy: held, ObservedHead: 3,
		Selection: selection, Owner: owner,
	})
	requireOK(t, err)
	if result.Status != ConflictCompleted {
		t.Fatalf("the decision of the closed instance answered %q, want %q", result.Status, ConflictCompleted)
	}
}

func TestIssue48ForeignChildKey(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	_, err := f.seat.PlanSwitch(ctx, f.request("op:x"))
	requireOK(t, err)
	_, err = f.seat.PlanSwitch(ctx, f.request("op:x:handoff"))
	requireOK(t, err)
	_, err = f.workspace.CancelBranch(ctx, BranchCancel{Seat: f.seat, Owner: f.owner, Intent: "op:x", DecisionID: "withdraw"})
	requireOK(t, err)
	requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
		if _, pending := idx.ext.holders["op:x:handoff"]; !pending {
			return errors.New("the cancellation released the request of another operation")
		}
		if _, pending := idx.ext.holders["op:x"]; pending {
			return errors.New("the cancelled request still holds its anchors")
		}
		return nil
	}))
}

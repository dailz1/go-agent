package fileversion

import (
	"errors"
	"strings"
	"testing"
)

func issue48Request(f *switchFixture) *SwitchRequestAsk {
	return &SwitchRequestAsk{
		Project: operationProject,
		Base: SwitchBase{
			Registration: f.workspace.Registration(), Copy: f.state, Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
			Expectation: Expectation{CopyID: f.state.CopyID, ExpectedLine: f.line, ExpectedGeneration: f.state.Generation, AnchorNode: f.node},
			Version:     VersionRef{LineID: f.line, NodeID: f.node}, Attachment: "attached",
			Owner: f.owner, ScopeHash: "scope-1",
		},
		Selection: Selection{Action: switchActionWhole, Route: switchRouteHistory, TargetV: f.target},
	}
}

func TestIssue48CancelByOwner(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	appendRecord(t, f.store, "op:odd", issue48Request(f), &SwitchRequestOut{AtUTCns: 20, RequestID: "req-other"})
	appendRecord(t, f.store, "op:odd:cancel", &OperationCancelAsk{
		Project: operationProject, OwnerRef: RecordRef{Op: "op:odd", Step: "switch_request"}, DecisionID: "withdraw",
		Owner: f.owner, Reason: "the request record is indexed under another ID",
	}, &OperationCancelOut{AtUTCns: 21})
	requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
		if !operationCancelled(idx, "op:odd") {
			return errors.New("the cancellation of the owner is not visible")
		}
		return nil
	}))
}

func TestIssue48ChildSettledByOwner(t *testing.T) {
	t.Run("cancel", func(t *testing.T) {
		ctx := t.Context()
		f := newSwitchFixture(t)
		appendRecord(t, f.store, "op:a", issue48Request(f), &SwitchRequestOut{AtUTCns: 20, RequestID: "op:a"})
		appendRecord(t, f.store, "op:b", issue48Request(f), &SwitchRequestOut{AtUTCns: 21, RequestID: "op:b"})
		appendRecord(t, f.store, "op:a:cancel", &OperationCancelAsk{
			Project: operationProject, OwnerRef: RecordRef{Op: "op:b", Step: "switch_request"}, DecisionID: "withdraw",
			Owner: f.owner, Reason: "the record sits at the key of another request",
		}, &OperationCancelOut{AtUTCns: 22})
		requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
			if childSettled(idx, "op:a") {
				return errors.New("the cancellation of another owner settled the child")
			}
			if !childSettled(idx, "op:b") {
				return errors.New("the cancelled owner is not settled")
			}
			return nil
		}))
	})
	t.Run("commit and complete", func(t *testing.T) {
		idx := newIndex()
		raw := func(v any) []byte {
			bytes, err := encodeCanonical(v)
			requireOK(t, err)
			return bytes
		}
		rows := []PlanRow{{Path: "a.txt", AllowedActions: []string{writeActionCreate}, ExpectedF: FileState{Type: fileTypeAbsent}, MaxNewBytes: 1 << 20}}
		seal, err := SealPlanRows("op:b:plan", rows)
		requireOK(t, err)
		request := RecordRef{Op: "op:b", Step: "switch_request"}
		saved := RecordRef{Op: "op:b:source", Step: "boundary_saved"}
		prepared := RecordRef{Op: "op:b:prepare", Step: "restore_prepared"}
		idx.receipts[receiptKey{"op:b", "switch_request"}] = receipt{seq: 1, kind: "switch_request", ask: raw(SwitchRequestAsk{Project: operationProject})}
		idx.receipts[receiptKey{"op:b:source", "boundary_saved"}] = receipt{seq: 2, kind: "boundary_saved", ask: raw(BoundarySavedAsk{Project: operationProject, RequestRef: &request})}
		idx.receipts[receiptKey{"op:b:plan", "plan_part"}] = receipt{seq: 3, kind: "plan_part", ask: raw(PlanPartAsk{Project: operationProject, OwnerOp: "op:b", PlanID: "op:b:plan", Rows: rows})}
		idx.receipts[receiptKey{"op:b:prepare", "restore_prepared"}] = receipt{seq: 4, kind: "restore_prepared",
			ask: raw(RestorePreparedAsk{Project: operationProject, SourceRef: saved, Seal: seal}),
			out: raw(RestorePreparedOut{})}
		idx.receipts[receiptKey{"op:a:commit", "switch_commit"}] = receipt{seq: 5, kind: "switch_commit", ask: raw(SwitchCommitAsk{Project: operationProject, PreparedRef: prepared})}
		idx.receipts[receiptKey{"op:a:complete", "dir_complete"}] = receipt{seq: 6, kind: "dir_complete", ask: raw(DirCompleteAsk{Project: operationProject, IntentRef: request})}
		// The same records under the keys of their owner settle it.
		idx.receipts[receiptKey{"op:b:commit", "switch_commit"}] = receipt{seq: 7, kind: "switch_commit", ask: raw(SwitchCommitAsk{Project: operationProject, PreparedRef: prepared})}
		idx.receipts[receiptKey{"op:b:complete", "dir_complete"}] = receipt{seq: 8, kind: "dir_complete", ask: raw(DirCompleteAsk{Project: operationProject, IntentRef: request})}
		for _, info := range []recordInfo{
			{Kind: "switch_request", Seq: 1, Op: "op:b", Step: "switch_request"},
			{Kind: "boundary_saved", Seq: 2, Op: "op:b:source", Step: "boundary_saved"},
			{Kind: "restore_prepared", Seq: 4, Op: "op:b:prepare", Step: "restore_prepared"},
		} {
			idx.ext.records[recordKey(info.Op, info.Step)] = info
		}
		if childSettled(idx, "op:a") {
			t.Fatal("the records of another owner settled the child")
		}
		if !childSettled(idx, "op:b") {
			t.Fatal("the owner of the commit and of the completion is not settled")
		}
	})
}

func TestIssue48HolderOwner(t *testing.T) {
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
		_, err = f.workspace.commitRestorePrepared(ctx, apply, rows, reservations, nil)
		requireOK(t, err)
		requestRef, ok := f.workspace.recordRef(ctx, string(op), "switch_request")
		if !ok {
			t.Fatal("the long operation recorded no request")
		}
		appendRecord(t, f.store, string(op)+":cancel", &OperationCancelAsk{
			Project: operationProject, OwnerRef: requestRef, DecisionID: "legacy",
			Owner: f.owner, Reason: "an older version cancelled an armed lane",
		}, &OperationCancelOut{AtUTCns: 40})
		requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
			if _, pending := idx.ext.holders[string(switchPrepareOp(op))]; pending {
				return errors.New("the cancellation left the preparation of the long operation pending")
			}
			return nil
		}))
	})
	t.Run("foreign preparation", func(t *testing.T) {
		ctx := t.Context()
		f := newBranchFixture(t)
		_, err := f.seat.PlanSwitch(ctx, f.switchFixture.request("op:a"))
		requireOK(t, err)
		intent := f.plan(t, "op:b")
		f.handoff(t, intent)
		var ask DirIntentAsk
		requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
			return decodeCanonicalShape(idx.receipts[receiptKey{"op:b", "dir_intent"}].ask, &ask)
		}))
		appendRecord(t, f.store, "op:a:prepare", &DirPrepareAsk{
			Project: operationProject, IntentRef: f.refOf(t, "op:b", "dir_intent"), HandoffRef: f.refOf(t, "op:b:handoff", "dir_handoff"),
			SourceR: ask.Registration, SourceC: ask.Copy, Destination: ask.Destination, Seal: ask.Seal,
			ReservationIDs: []string{switchReservationID("op:b", "workspace"), switchReservationID("op:b", "recovery")},
		}, &DirPrepareOut{AtUTCns: 80})
		_, err = f.workspace.CancelBranch(ctx, BranchCancel{Intent: "op:a", Owner: f.owner, DecisionID: "cancel"})
		requireOK(t, err)
		requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
			if _, pending := idx.ext.holders["op:a:prepare"]; !pending {
				return errors.New("the cancellation released the preparation of another operation")
			}
			return nil
		}))
	})
}

func TestIssue48PartialRelease(t *testing.T) {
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
	if len(ids) < 2 {
		t.Fatalf("the interrupted materialization reserved %v", ids)
	}
	requestRef, ok := f.workspace.recordRef(ctx, "op:race", "switch_request")
	if !ok {
		t.Fatal("the branch recorded no request")
	}
	appendRecord(t, f.store, "op:race:cancel", &OperationCancelAsk{
		Project: operationProject, OwnerRef: requestRef, DecisionID: "cancel",
		Owner: f.owner, Reason: "interrupted before the release",
	}, &OperationCancelOut{AtUTCns: 60})
	cancelRef, ok := f.workspace.recordRef(ctx, "op:race:cancel", "operation_cancel")
	if !ok {
		t.Fatal("the cancellation was not recorded")
	}
	requireOK(t, f.capacity.Release(ctx, f.store, "op:race:release", ReserveReleaseAsk{
		Project: f.workspace.project, OwnerOp: "op:race", ReservationIDs: ids[:1], TerminalRef: cancelRef,
	}))
	_, err = f.workspace.CancelBranch(ctx, BranchCancel{Intent: "op:race", Owner: f.owner, DecisionID: "cancel", Reason: "interrupted before the release"})
	requireOK(t, err)
	requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
		for _, id := range ids {
			if state, known := idx.ext.reservations[id]; !known || !state.Released {
				return errors.New("the replay left the reservation " + id + " held")
			}
		}
		return nil
	}))
}

func TestIssue48AdoptionInputs(t *testing.T) {
	t.Run("fresh", func(t *testing.T) {
		ctx := t.Context()
		f := newSwitchFixture(t)
		q := f.requestTo("op:idle", f.base)
		q.Selection.Route = switchRouteHead
		plan, err := f.seat.PlanSwitch(ctx, q)
		requireOK(t, err)
		consent, _ := f.approval(plan)
		tampered := plan
		tampered.Owner = Owner{HolderID: "someone-else", ClaimEpoch: 1}
		_, err = f.seat.CommitSwitch(ctx, SwitchCommitRequest{Seat: f.seat, Plan: tampered, Consent: consent})
		requireError(t, err, ErrOperationMismatch)
		if _, ok := f.workspace.recordRef(ctx, "op:idle:adopt", "bind"); ok {
			t.Fatal("the adoption of another owner was recorded")
		}
	})
	t.Run("foreign bind", func(t *testing.T) {
		ctx := t.Context()
		f := newSwitchFixture(t)
		q := f.requestTo("op:idle", f.base)
		q.Selection.Route = switchRouteHead
		plan, err := f.seat.PlanSwitch(ctx, q)
		requireOK(t, err)
		consent, _ := f.approval(plan)
		appendRecord(t, f.store, "op:idle:adopt", &BindAsk{
			Project: f.workspace.project,
			Effect: BindEffect{
				Reason: BindCauseAdopt, CopyID: plan.Copy.CopyID, NewR: f.workspace.Registration(),
				Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-other"}, NewV: plan.Target,
				NewGeneration: plan.Generation, DecisionID: consent.DecisionID,
				ExpectedAfter: Expectation{
					CopyID: plan.Copy.CopyID, ExpectedLine: plan.Target.LineID,
					ExpectedGeneration: plan.Generation, AnchorNode: plan.Target.NodeID,
				},
			},
		}, &BindOut{AtUTCns: 50, Generation: plan.Generation})
		_, err = f.seat.CommitSwitch(ctx, SwitchCommitRequest{Seat: f.seat, Plan: plan, Consent: consent})
		requireError(t, err, ErrOperationMismatch)
	})
}

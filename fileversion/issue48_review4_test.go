package fileversion

import (
	"errors"
	"fmt"
	"testing"
)

func issue48ReserveMany(t *testing.T, f *switchFixture, recordOp string, owner OperationID, prefix string, n int) []string {
	t.Helper()
	ids := make([]string, 0, n)
	allocations := make([]Allocation, 0, n)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("%s-%d", prefix, i)
		ids = append(ids, id)
		allocations = append(allocations, Allocation{
			ReservationID: id, FsID: "fs-1", Class: "workspace", ArenaID: "arena-1", AllocatedBytes: 1, AllocatedInodes: 1,
		})
	}
	appendRecord(t, f.store, recordOp, &ReserveAsk{
		Project: f.workspace.project, OwnerOp: owner, Copy: f.state, Allocations: allocations,
	}, &ReserveOut{AtUTCns: 30, ReservationIDs: ids})
	return ids
}

func issue48Preparation(t *testing.T, f *switchFixture, recordOp string, owner OperationID, spare, line LineID) {
	t.Helper()
	appendRecord(t, f.store, recordOp, &RestorePreparedAsk{
		Project: f.workspace.project, SourceRef: issue48Ref(t, f, string(owner), "switch_request"),
		NewG: f.state.Generation + 1, OldG: f.state.Generation, P: f.node, Seal: issue48Seal,
	}, &RestorePreparedOut{AtUTCns: 40, SpareLine: spare, NewLine: line})
}

func issue48IdlePlan(t *testing.T) (*switchFixture, SwitchPlan, Consent) {
	t.Helper()
	f := newSwitchFixture(t)
	q := f.requestTo("op:idle", f.base)
	q.Selection.Route = switchRouteHead
	plan, err := f.seat.PlanSwitch(t.Context(), q)
	requireOK(t, err)
	consent, _ := f.approval(plan)
	return f, plan, consent
}

func TestIssue48AdoptBind(t *testing.T) {
	t.Run("another binding", func(t *testing.T) {
		f := newSwitchFixture(t)
		_, err := f.seat.PlanSwitch(t.Context(), f.request("op:a"))
		requireOK(t, err)
		appendRecord(t, f.store, "op:a:adopt", &BindAsk{
			Project: f.workspace.project,
			Effect: BindEffect{
				Reason: "capture", CopyID: f.state.CopyID, NewR: f.workspace.Registration(),
				Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-other"}, NewV: f.base,
				NewGeneration: f.state.Generation,
				ExpectedAfter: Expectation{
					CopyID: f.state.CopyID, ExpectedLine: f.base.LineID,
					ExpectedGeneration: f.state.Generation, AnchorNode: f.base.NodeID,
				},
			},
		}, &BindOut{AtUTCns: 40, Generation: f.state.Generation})
		issue48Cancel(t, f, "op:a:cancel", "op:a", "cancel", "withdrawn")
	})
	t.Run("its own adoption", func(t *testing.T) {
		ctx := t.Context()
		f, plan, consent := issue48IdlePlan(t)
		_, err := f.seat.CommitSwitch(ctx, SwitchCommitRequest{Seat: f.seat, Plan: plan, Consent: consent})
		requireOK(t, err)
		_, _, err = f.store.AppendOperation(ctx, "op:idle:cancel", &OperationCancelAsk{
			Project: f.workspace.project, OwnerRef: issue48Ref(t, f, "op:idle", "switch_request"), DecisionID: "cancel",
			Owner: f.owner, Reason: "withdrawn",
		}, &OperationCancelOut{AtUTCns: 60})
		if err == nil {
			t.Fatal("the cancellation of a landed adoption was recorded")
		}
	})
}

func TestIssue48ReleaseBatches(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	_, err := f.seat.PlanSwitch(ctx, f.request("op:x"))
	requireOK(t, err)
	first := issue48ReserveMany(t, f, "op:x:reserve", "op:x", "first", maxTerminalList)
	second := issue48ReserveMany(t, f, "op:x:reserve:more", "op:x", "second", 2)
	issue48Cancel(t, f, "op:x:cancel", "op:x", "cancel", "withdrawn")
	requireOK(t, f.capacity.Release(ctx, f.store, "op:x:release:2", ReserveReleaseAsk{
		Project: f.workspace.project, OwnerOp: "op:x", ReservationIDs: first[:1],
		TerminalRef: issue48Ref(t, f, "op:x:cancel", "operation_cancel"),
	}))
	_, err = f.workspace.CancelBranch(ctx, BranchCancel{Intent: "op:x", Owner: f.owner, DecisionID: "cancel", Reason: "withdrawn"})
	requireOK(t, err)
	requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
		for _, id := range append(append([]string{}, first...), second...) {
			if state, known := idx.ext.reservations[id]; !known || !state.Released {
				return errors.New("the cancellation left the reservation " + id + " held")
			}
		}
		return nil
	}))
}

func TestIssue48CancelReplayFields(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	_, err := f.seat.PlanSwitch(ctx, f.request("op:a"))
	requireOK(t, err)
	issue48Reserve(t, f, "op:a:reserve", "op:a", "held-by-a")
	issue48Cancel(t, f, "op:a:cancel", "op:a", "first", "the first reason")
	_, err = f.workspace.CancelBranch(ctx, BranchCancel{Intent: "op:a", Owner: f.owner, DecisionID: "second"})
	requireError(t, err, ErrOperationMismatch)
	requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
		if state, known := idx.ext.reservations["held-by-a"]; !known || state.Released {
			return errors.New("the mismatched retry released the reservation")
		}
		return nil
	}))
	_, err = f.workspace.CancelBranch(ctx, BranchCancel{Intent: "op:a", Owner: f.owner, DecisionID: "first", Reason: "the first reason"})
	requireOK(t, err)
	requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
		if state, known := idx.ext.reservations["held-by-a"]; !known || !state.Released {
			return errors.New("the identical retry left the reservation held")
		}
		return nil
	}))
}

func TestIssue48AdoptionGeneration(t *testing.T) {
	ctx := t.Context()
	f, plan, consent := issue48IdlePlan(t)
	appendRecord(t, f.store, "op:idle:adopt", &BindAsk{
		Project: f.workspace.project,
		Effect: BindEffect{
			Reason: BindCauseAdopt, CopyID: plan.Copy.CopyID, NewR: f.workspace.Registration(),
			Thread: plan.Thread, NewV: plan.Target, NewGeneration: plan.Generation + 1, DecisionID: consent.DecisionID,
			ExpectedAfter: Expectation{
				CopyID: plan.Copy.CopyID, ExpectedLine: plan.Target.LineID,
				ExpectedGeneration: plan.Generation, AnchorNode: plan.Target.NodeID,
			},
		},
	}, &BindOut{AtUTCns: 50, Generation: plan.Generation})
	_, err := f.seat.CommitSwitch(ctx, SwitchCommitRequest{Seat: f.seat, Plan: plan, Consent: consent})
	requireError(t, err, ErrOperationMismatch)
}

func TestIssue48ReleaseForeignIDs(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	for _, op := range []OperationID{"op:a", "op:b"} {
		_, err := f.seat.PlanSwitch(ctx, f.request(op))
		requireOK(t, err)
	}
	issue48Reserve(t, f, "op:b:reserve", "op:b", "held-by-b")
	issue48Cancel(t, f, "op:a:cancel", "op:a", "cancel", "withdrawn")
	_, _, err := f.store.AppendOperation(ctx, "op:a:release", &ReserveReleaseAsk{
		Project: f.workspace.project, OwnerOp: "op:a", ReservationIDs: []string{"held-by-b"},
		TerminalRef: issue48Ref(t, f, "op:a:cancel", "operation_cancel"),
	}, &ReserveReleaseOut{AtUTCns: 32})
	if err == nil {
		t.Fatal("the release freed the reservation of another operation")
	}
	requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
		if state, known := idx.ext.reservations["held-by-b"]; !known || state.Released {
			return errors.New("the reservation of the live operation was released")
		}
		return nil
	}))
}

func TestIssue48LandedUnderAnotherKey(t *testing.T) {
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
	intent := RecordRef{Op: "op:b", Step: "dir_intent"}
	idx.receipts[receiptKey{"op:b", "switch_request"}] = receipt{seq: 1, kind: "switch_request", ask: raw(SwitchRequestAsk{Project: operationProject})}
	idx.receipts[receiptKey{"op:b:source", "boundary_saved"}] = receipt{seq: 2, kind: "boundary_saved", ask: raw(BoundarySavedAsk{Project: operationProject, RequestRef: &request})}
	idx.receipts[receiptKey{"op:b:plan", "plan_part"}] = receipt{seq: 3, kind: "plan_part", ask: raw(PlanPartAsk{Project: operationProject, OwnerOp: "op:b", PlanID: "op:b:plan", Rows: rows})}
	idx.receipts[receiptKey{"op:b:prepare", "restore_prepared"}] = receipt{seq: 4, kind: "restore_prepared",
		ask: raw(RestorePreparedAsk{Project: operationProject, SourceRef: saved, Seal: seal}),
		out: raw(RestorePreparedOut{})}
	idx.receipts[receiptKey{"op:b", "dir_intent"}] = receipt{seq: 5, kind: "dir_intent", ask: raw(DirIntentAsk{Project: operationProject, SourceRef: request})}
	for _, info := range []recordInfo{
		{Kind: "switch_request", Seq: 1, Op: "op:b", Step: "switch_request"},
		{Kind: "boundary_saved", Seq: 2, Op: "op:b:source", Step: "boundary_saved"},
		{Kind: "restore_prepared", Seq: 4, Op: "op:b:prepare", Step: "restore_prepared"},
		{Kind: "dir_intent", Seq: 5, Op: "op:b", Step: "dir_intent"},
	} {
		idx.ext.records[recordKey(info.Op, info.Step)] = info
	}
	if err := idx.checkCancelLanded("op:b"); err != nil {
		t.Fatalf("an operation that did not land reads as landed: %v", err)
	}
	idx.receipts[receiptKey{"op:b:commit:alt", "switch_commit"}] = receipt{seq: 6, kind: "switch_commit", ask: raw(SwitchCommitAsk{Project: operationProject, PreparedRef: prepared})}
	if err := idx.checkCancelLanded("op:b"); err == nil {
		t.Fatal("the operation that committed under another record ID reads as not landed")
	}
	if !childSettled(idx, "op:b") {
		t.Fatal("the lane that committed under another record ID is not settled")
	}
	idx.receipts[receiptKey{"op:b:complete:alt", "dir_complete"}] = receipt{seq: 7, kind: "dir_complete", ask: raw(DirCompleteAsk{Project: operationProject, IntentRef: intent})}
	if err := idx.checkCancelLanded("op:b"); err == nil {
		t.Fatal("the operation whose directory completed under another record ID reads as not landed")
	}
	if err := idx.checkCancelLanded("op:a"); err != nil {
		t.Fatalf("another operation reads as landed: %v", err)
	}
	if !childSettled(idx, "op:b") {
		t.Fatal("the lane that landed under another record ID is not settled")
	}
	if childSettled(idx, "op:a") {
		t.Fatal("another operation reads as settled")
	}
	requestC := RecordRef{Op: "op:c", Step: "switch_request"}
	intentC := RecordRef{Op: "op:c", Step: "dir_intent"}
	idx.receipts[receiptKey{"op:c", "switch_request"}] = receipt{seq: 8, kind: "switch_request", ask: raw(SwitchRequestAsk{Project: operationProject})}
	idx.receipts[receiptKey{"op:c", "dir_intent"}] = receipt{seq: 9, kind: "dir_intent", ask: raw(DirIntentAsk{Project: operationProject, SourceRef: requestC})}
	idx.ext.records[recordKey("op:c", "switch_request")] = recordInfo{Kind: "switch_request", Seq: 8, Op: "op:c", Step: "switch_request"}
	idx.ext.records[recordKey("op:c", "dir_intent")] = recordInfo{Kind: "dir_intent", Seq: 9, Op: "op:c", Step: "dir_intent"}
	if err := idx.checkCancelLanded("op:c"); err != nil {
		t.Fatalf("an operation whose directory did not complete reads as landed: %v", err)
	}
	idx.receipts[receiptKey{"op:c:complete:alt", "dir_complete"}] = receipt{seq: 10, kind: "dir_complete", ask: raw(DirCompleteAsk{Project: operationProject, IntentRef: intentC})}
	if err := idx.checkCancelLanded("op:c"); err == nil {
		t.Fatal("the operation whose directory completed under another record ID reads as not landed")
	}
	if !childSettled(idx, "op:c") {
		t.Fatal("the lane whose directory completed under another record ID is not settled")
	}
}

func TestIssue48HolderKinds(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	for _, op := range []OperationID{"op:a", "op:b"} {
		_, err := f.seat.PlanSwitch(ctx, f.request(op))
		requireOK(t, err)
	}
	issue48Preparation(t, f, "op:a", "op:b", 901, 902)
	appendRecord(t, f.store, "op:a:lane", &DirIntentAsk{
		Project: f.workspace.project, SourceRef: issue48Ref(t, f, "op:a", "switch_request"),
		Registration: f.workspace.Registration(), Copy: f.state, P: f.node, TargetV: f.target,
		Seal: issue48Seal, Destination: Destination{CanonicalPath: "/tmp/holder-kinds"},
		NewCopyID: "copy-new", NewT: ThreadRef{StoreNamespace: "ns", ThreadID: "th-new"}, NewLineName: "holder-kinds",
	}, &DirIntentOut{AtUTCns: 41, IntentID: "op:a:lane"})
	issue48Cancel(t, f, "op:a:cancel", "op:a", "cancel", "withdrawn")
	requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
		if !holderPending(idx, "op:a", "restore_prepared") {
			return errors.New("the cancellation released the preparation of another operation")
		}
		if holderPending(idx, "op:a", "switch_request") {
			return errors.New("the cancellation left the request of the operation pending")
		}
		if !holderPinsNode(idx, "op:a", "restore_prepared", f.node) || holderPinsNode(idx, "op:a", "switch_request", f.node) {
			return errors.New("the pins of the two records under one name were not kept apart")
		}
		if holderPending(idx, "op:a:lane", "dir_intent") {
			return errors.New("the cancellation left the intent of the operation pending")
		}
		return nil
	}))
}

func TestIssue48ArmedUnderAnotherKey(t *testing.T) {
	t.Run("cancel", func(t *testing.T) {
		ctx := t.Context()
		f := newSwitchFixture(t)
		_, err := f.seat.PlanSwitch(ctx, f.request("op:a"))
		requireOK(t, err)
		issue48Preparation(t, f, "op:a:prepared-elsewhere", "op:a", 901, 902)
		_, err = f.workspace.CancelBranch(ctx, BranchCancel{Intent: "op:a", Owner: f.owner, DecisionID: "cancel"})
		requireError(t, err, ErrRecoveryRequired)
	})
	t.Run("adoption", func(t *testing.T) {
		ctx := t.Context()
		f, plan, consent := issue48IdlePlan(t)
		issue48Preparation(t, f, "op:idle:prepared-elsewhere", "op:idle", 901, 902)
		_, err := f.seat.CommitSwitch(ctx, SwitchCommitRequest{Seat: f.seat, Plan: plan, Consent: consent})
		requireError(t, err, ErrInvalid)
		if _, ok := f.workspace.recordRef(ctx, "op:idle:adopt", "bind"); ok {
			t.Fatal("the adoption over a preparation was recorded")
		}
	})
}

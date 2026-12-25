package fileversion

import (
	"errors"
	"testing"
)

// issue48Seal is the seal of a plan no part recorded. The records of these
// tests are appended directly, and checkSeal accepts a plan it never folded.
var issue48Seal = PlanSeal{PlanID: "plan-unrecorded", PartCount: 1, RowCount: 1, Digest: "digest-unrecorded"}

func issue48Ref(t *testing.T, f *switchFixture, op, step string) RecordRef {
	t.Helper()
	ref, ok := f.workspace.recordRef(t.Context(), op, step)
	if !ok {
		t.Fatalf("the record %s of %q is not in the log", step, op)
	}
	return ref
}

func issue48Reserve(t *testing.T, f *switchFixture, recordOp string, owner OperationID, id string) {
	t.Helper()
	appendRecord(t, f.store, recordOp, &ReserveAsk{
		Project: f.workspace.project, OwnerOp: owner, Copy: f.state,
		Allocations: []Allocation{{ReservationID: id, FsID: "fs-1", Class: "workspace", ArenaID: "arena-1", AllocatedBytes: 1, AllocatedInodes: 1}},
	}, &ReserveOut{AtUTCns: 30, ReservationIDs: []string{id}})
}

func issue48Cancel(t *testing.T, f *switchFixture, recordOp string, owner OperationID, decision, reason string) {
	t.Helper()
	appendRecord(t, f.store, recordOp, &OperationCancelAsk{
		Project: f.workspace.project, OwnerRef: issue48Ref(t, f, string(owner), "switch_request"), DecisionID: decision,
		Owner: f.owner, Reason: reason,
	}, &OperationCancelOut{AtUTCns: 60})
}

func TestIssue48ReserveByOwner(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	plan, err := f.seat.PlanSwitch(ctx, f.request("op:x"))
	requireOK(t, err)
	issue48Reserve(t, f, "op:x:reserve:extra", plan.Operation, "extra-reservation")
	_, err = f.workspace.CancelBranch(ctx, BranchCancel{Intent: "op:x", Owner: f.owner, DecisionID: "cancel"})
	requireOK(t, err)
	requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
		state, known := idx.ext.reservations["extra-reservation"]
		if !known || !state.Released {
			return errors.New("the cancellation left the reservation of another record held")
		}
		return nil
	}))
}

func TestIssue48CancelTerminal(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	for _, op := range []OperationID{"op:a", "op:b"} {
		_, err := f.seat.PlanSwitch(ctx, f.request(op))
		requireOK(t, err)
	}
	issue48Reserve(t, f, "op:a:reserve", "op:a", "held-by-a")
	issue48Cancel(t, f, "op:a:cancel", "op:b", "forged", "the record sits at the key of another request")
	_, err := f.workspace.CancelBranch(ctx, BranchCancel{Intent: "op:a", Owner: f.owner, DecisionID: "cancel"})
	requireError(t, err, ErrOperationMismatch)
	_, _, err = f.store.AppendOperation(ctx, "op:a:release", &ReserveReleaseAsk{
		Project: f.workspace.project, OwnerOp: "op:a", ReservationIDs: []string{"held-by-a"},
		TerminalRef: issue48Ref(t, f, "op:a:cancel", "operation_cancel"),
	}, &ReserveReleaseOut{AtUTCns: 32})
	if err == nil {
		t.Fatal("the release followed the cancellation of another operation")
	}
	requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
		if state, known := idx.ext.reservations["held-by-a"]; !known || state.Released {
			return errors.New("the reservation of the live operation was released")
		}
		return nil
	}))
}

func TestIssue48HolderKeys(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	for _, op := range []OperationID{"op:a", "op:b"} {
		_, err := f.seat.PlanSwitch(ctx, f.request(op))
		requireOK(t, err)
	}
	// The preparation of the first request is filed under a key of its
	// own, and the preparation of the second at the derived key of the first.
	appendRecord(t, f.store, "op:a:prepared-elsewhere", &RestorePreparedAsk{
		Project: f.workspace.project, SourceRef: issue48Ref(t, f, "op:a", "switch_request"),
		NewG: f.state.Generation + 1, OldG: f.state.Generation, P: f.node, Seal: issue48Seal,
	}, &RestorePreparedOut{AtUTCns: 40, SpareLine: 901, NewLine: 902})
	appendRecord(t, f.store, "op:a:prepare", &RestorePreparedAsk{
		Project: f.workspace.project, SourceRef: issue48Ref(t, f, "op:b", "switch_request"),
		NewG: f.state.Generation + 1, OldG: f.state.Generation, P: f.node, Seal: issue48Seal,
	}, &RestorePreparedOut{AtUTCns: 41, SpareLine: 903, NewLine: 904})
	appendRecord(t, f.store, "op:a:direction", &RestoreDirectionAsk{
		Project: f.workspace.project, PreparedRef: issue48Ref(t, f, "op:a:prepared-elsewhere", "restore_prepared"),
		Owner: f.owner, DecisionID: "direction-a", Direction: "reverse",
	}, &RestoreDirectionOut{AtUTCns: 42})
	appendRecord(t, f.store, "op:a:direction-b", &RestoreDirectionAsk{
		Project: f.workspace.project, PreparedRef: issue48Ref(t, f, "op:a:prepare", "restore_prepared"),
		Owner: f.owner, DecisionID: "direction-b", Direction: "reverse",
	}, &RestoreDirectionOut{AtUTCns: 43})
	issue48Cancel(t, f, "op:a:cancel", "op:a", "cancel", "the first request is withdrawn")
	requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
		if holderPending(idx, "op:a:prepared-elsewhere", "restore_prepared") {
			return errors.New("the cancellation left the preparation of the operation pending")
		}
		if holderPending(idx, "op:a:direction", "restore_direction") {
			return errors.New("the cancellation left the direction of the operation pending")
		}
		if !holderPending(idx, "op:a:prepare", "restore_prepared") {
			return errors.New("the cancellation released the preparation of another operation")
		}
		if !holderPending(idx, "op:a:direction-b", "restore_direction") {
			return errors.New("the cancellation released the direction of another operation")
		}
		return nil
	}))
}

func TestIssue48DirLaneOwner(t *testing.T) {
	t.Run("holders", func(t *testing.T) {
		ctx := t.Context()
		f := newSwitchFixture(t)
		for _, op := range []OperationID{"op:a", "op:b"} {
			_, err := f.seat.PlanSwitch(ctx, f.request(op))
			requireOK(t, err)
		}
		// The directory lane filed under the first operation answers the
		// request of the second.
		destination := Destination{CanonicalPath: "/tmp/dir-lane"}
		appendRecord(t, f.store, "op:a", &DirIntentAsk{
			Project: f.workspace.project, SourceRef: issue48Ref(t, f, "op:b", "switch_request"),
			Registration: f.workspace.Registration(), Copy: f.state, P: f.node, TargetV: f.target,
			Seal: issue48Seal, Destination: destination, NewCopyID: "copy-new",
			NewT: ThreadRef{StoreNamespace: "ns", ThreadID: "th-new"}, NewLineName: "dir-lane",
		}, &DirIntentOut{AtUTCns: 50, IntentID: "op:a"})
		appendRecord(t, f.store, "op:a:handoff", &DirHandoffAsk{
			Project: f.workspace.project, IntentRef: issue48Ref(t, f, "op:a", "dir_intent"), Owner: f.owner, SourceC: f.state,
		}, &DirHandoffOut{AtUTCns: 51})
		appendRecord(t, f.store, "op:a:prepare", &DirPrepareAsk{
			Project: f.workspace.project, IntentRef: issue48Ref(t, f, "op:a", "dir_intent"),
			HandoffRef: issue48Ref(t, f, "op:a:handoff", "dir_handoff"),
			SourceR:    f.workspace.Registration(), SourceC: f.state, Destination: destination, Seal: issue48Seal,
		}, &DirPrepareOut{AtUTCns: 52})
		appendRecord(t, f.store, "op:a:cancel", &OperationCancelAsk{
			Project: f.workspace.project, OwnerRef: issue48Ref(t, f, "op:a", "switch_request"), DecisionID: "cancel",
			Owner: f.owner, ExpectedStage: "requested", Reason: "the first request is withdrawn",
		}, &OperationCancelOut{AtUTCns: 53})
		requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
			for _, held := range [][2]string{{"op:a:prepare", "dir_prepare"}, {"op:a:handoff", "dir_handoff"}} {
				if !holderPending(idx, held[0], held[1]) {
					return errors.New("the cancellation released the lane of another request: " + held[0])
				}
			}
			return nil
		}))
		_, err := f.workspace.CancelBranch(ctx, BranchCancel{Intent: "op:b", Owner: f.owner, DecisionID: "cancel"})
		requireError(t, err, ErrPendingWork)
		appendRecord(t, f.store, "op:b:cancel", &OperationCancelAsk{
			Project: f.workspace.project, OwnerRef: issue48Ref(t, f, "op:b", "switch_request"), DecisionID: "cancel",
			Owner: f.owner, ExpectedStage: "prepared", Reason: "the second request is withdrawn",
		}, &OperationCancelOut{AtUTCns: 54})
		requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
			for _, held := range [][2]string{{"op:a:prepare", "dir_prepare"}, {"op:a:handoff", "dir_handoff"}} {
				if holderPending(idx, held[0], held[1]) {
					return errors.New("the cancellation of the request left its lane pending: " + held[0])
				}
			}
			if state := idx.ext.dirs["op:a"]; state == nil || state.Stage != "cancelled" {
				return errors.New("the intent that answers the request is not marked cancelled")
			}
			return nil
		}))
	})
	t.Run("settled", func(t *testing.T) {
		idx := newIndex()
		raw := func(v any) []byte {
			bytes, err := encodeCanonical(v)
			requireOK(t, err)
			return bytes
		}
		request := RecordRef{Op: "op:b", Step: "switch_request"}
		intent := RecordRef{Op: "op:a", Step: "dir_intent"}
		idx.receipts[receiptKey{"op:b", "switch_request"}] = receipt{seq: 1, kind: "switch_request", ask: raw(SwitchRequestAsk{Project: operationProject})}
		idx.receipts[receiptKey{"op:a", "dir_intent"}] = receipt{seq: 2, kind: "dir_intent", ask: raw(DirIntentAsk{Project: operationProject, SourceRef: request})}
		idx.receipts[receiptKey{"op:a:complete", "dir_complete"}] = receipt{seq: 3, kind: "dir_complete", ask: raw(DirCompleteAsk{Project: operationProject, IntentRef: intent})}
		for _, info := range []recordInfo{
			{Kind: "switch_request", Seq: 1, Op: "op:b", Step: "switch_request"},
			{Kind: "dir_intent", Seq: 2, Op: "op:a", Step: "dir_intent"},
		} {
			idx.ext.records[recordKey(info.Op, info.Step)] = info
		}
		if childSettled(idx, "op:a") {
			t.Fatal("the completion of the lane of another request settled the child")
		}
		own := RecordRef{Op: "op:a", Step: "switch_request"}
		idx.receipts[receiptKey{"op:a", "switch_request"}] = receipt{seq: 4, kind: "switch_request", ask: raw(SwitchRequestAsk{Project: operationProject})}
		idx.receipts[receiptKey{"op:a", "dir_intent"}] = receipt{seq: 2, kind: "dir_intent", ask: raw(DirIntentAsk{Project: operationProject, SourceRef: own})}
		idx.ext.records[recordKey("op:a", "switch_request")] = recordInfo{Kind: "switch_request", Seq: 4, Op: "op:a", Step: "switch_request"}
		if !childSettled(idx, "op:a") {
			t.Fatal("the completion of the lane of the request did not settle it")
		}
	})
	t.Run("cancelled lane", func(t *testing.T) {
		ctx := t.Context()
		f := newSwitchFixture(t)
		_, err := f.seat.PlanSwitch(ctx, f.request("op:b"))
		requireOK(t, err)
		appendRecord(t, f.store, "op:lane", &DirIntentAsk{
			Project: f.workspace.project, SourceRef: issue48Ref(t, f, "op:b", "switch_request"),
			Registration: f.workspace.Registration(), Copy: f.state, P: f.node, TargetV: f.target,
			Seal: issue48Seal, Destination: Destination{CanonicalPath: "/tmp/cancelled-lane"},
			NewCopyID: "copy-lane", NewT: ThreadRef{StoreNamespace: "ns", ThreadID: "th-lane"}, NewLineName: "cancelled-lane",
		}, &DirIntentOut{AtUTCns: 50, IntentID: "op:lane"})
		issue48Cancel(t, f, "op:b:cancel", "op:b", "cancel", "the request is withdrawn")
		_, err = f.workspace.HandoffBranch(ctx, BranchHandoff{Intent: "op:lane", Seat: f.seat, Owner: f.owner})
		requireError(t, err, ErrBranchCancelled)
	})
}

func TestIssue48CancelArmed(t *testing.T) {
	arm := func(t *testing.T) (*switchFixture, SwitchPlan, SwitchApplyRequest, SwitchApplyOutcome) {
		t.Helper()
		f := newSwitchFixture(t)
		plan, err := f.seat.PlanSwitch(t.Context(), f.request("op:x"))
		requireOK(t, err)
		apply := f.applyRequest(plan)
		out, err := f.seat.ApplySwitch(t.Context(), apply)
		requireOK(t, err)
		return f, plan, apply, out
	}
	t.Run("unreconciled", func(t *testing.T) {
		ctx := t.Context()
		f, _, _, _ := arm(t)
		issue48Cancel(t, f, "op:x:cancel", "op:x", "late", "the cancellation names no direction")
		requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
			if childSettled(idx, "op:x") {
				return errors.New("the cancellation of an armed lane settled it for a replacement")
			}
			return nil
		}))
	})
	t.Run("reconciled", func(t *testing.T) {
		ctx := t.Context()
		f, plan, _, _ := arm(t)
		appendRecord(t, f.store, "op:x:direction", &RestoreDirectionAsk{
			Project: f.workspace.project, PreparedRef: issue48Ref(t, f, string(switchPrepareOp(plan.Operation)), "restore_prepared"),
			Owner: f.owner, DecisionID: "direction", Direction: "reverse",
		}, &RestoreDirectionOut{AtUTCns: 59})
		issue48Cancel(t, f, "op:x:cancel", "op:x", "direction", "the direction restored the old state")
		requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
			if !childSettled(idx, "op:x") {
				return errors.New("the cancellation under a direction did not settle the lane")
			}
			if holderPending(idx, "op:x:direction", "restore_direction") {
				return errors.New("the cancellation left the direction pending")
			}
			return nil
		}))
	})
	t.Run("landed", func(t *testing.T) {
		ctx := t.Context()
		f, plan, apply, out := arm(t)
		_, err := f.seat.CommitSwitch(ctx, commitRequest(f, plan, out, apply))
		requireOK(t, err)
		_, _, err = f.store.AppendOperation(ctx, "op:x:cancel", &OperationCancelAsk{
			Project: f.workspace.project, OwnerRef: issue48Ref(t, f, "op:x", "switch_request"), DecisionID: "late",
			Owner: f.owner, Reason: "the cancellation follows the commit",
		}, &OperationCancelOut{AtUTCns: 61})
		if err == nil {
			t.Fatal("the cancellation of a landed switch was recorded")
		}
		if _, ok := f.workspace.recordRef(ctx, "op:x:cancel", "operation_cancel"); ok {
			t.Fatal("the refused cancellation left a record")
		}
		requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
			if operationCancelled(idx, "op:x") {
				return errors.New("the landed switch reads as cancelled")
			}
			return nil
		}))
	})
}

func TestIssue48ConflictWinnerWithoutRef(t *testing.T) {
	idx := newIndex()
	raw := func(v any) []byte {
		bytes, err := encodeCanonical(v)
		requireOK(t, err)
		return bytes
	}
	idx.receipts[receiptKey{"op:conflict", "head_conflict"}] = receipt{seq: 10, kind: "head_conflict", ask: raw(HeadConflictAsk{
		Project: operationProject, Obligation: "ob-1", ConflictID: "conflict-1",
	})}
	idx.receipts[receiptKey{"op:conflict-again", "head_conflict"}] = receipt{seq: 50, kind: "head_conflict", ask: raw(HeadConflictAsk{
		Project: operationProject, Obligation: "ob-1", ConflictID: "conflict-1",
	})}
	// Neither frame names the conflict record it finished.
	idx.receipts[receiptKey{"op:lane-b", "dir_complete"}] = receipt{seq: 40, kind: "dir_complete", ask: raw(DirCompleteAsk{
		Project: operationProject,
		Bind:    BindPlus{DecisionFinish: &DecisionFinish{Obligation: "ob-1", ConflictID: "conflict-1", DecisionID: "B"}},
	})}
	idx.receipts[receiptKey{"op:lane-c", "dir_complete"}] = receipt{seq: 60, kind: "dir_complete", ask: raw(DirCompleteAsk{
		Project: operationProject,
		Bind:    BindPlus{DecisionFinish: &DecisionFinish{Obligation: "ob-1", ConflictID: "conflict-1", DecisionID: "C"}},
	})}
	for _, tc := range []struct {
		decision string
		seq      uint64
		want     string
	}{
		{"A", 25, ConflictSuperseded},
		{"B", 30, ConflictCompleted},
		{"C", 55, ConflictCompleted},
	} {
		if got := closedConflictStatus(idx, "conflict-1", "ob-1", tc.decision, tc.seq); got != tc.want {
			t.Fatalf("the decision %q answered %q, want %q", tc.decision, got, tc.want)
		}
	}
}

func TestIssue48AdoptionReceipt(t *testing.T) {
	plan := func(t *testing.T) (*switchFixture, SwitchPlan, Consent) {
		t.Helper()
		f := newSwitchFixture(t)
		q := f.requestTo("op:idle", f.base)
		q.Selection.Route = switchRouteHead
		p, err := f.seat.PlanSwitch(t.Context(), q)
		requireOK(t, err)
		consent, _ := f.approval(p)
		return f, p, consent
	}
	t.Run("scope", func(t *testing.T) {
		ctx := t.Context()
		f, p, consent := plan(t)
		p.ScopeHash = "scope-other"
		consent.ScopeHash = "scope-other"
		_, err := f.seat.CommitSwitch(ctx, SwitchCommitRequest{Seat: f.seat, Plan: p, Consent: consent})
		requireError(t, err, ErrOperationMismatch)
		if _, ok := f.workspace.recordRef(ctx, "op:idle:adopt", "bind"); ok {
			t.Fatal("the adoption of another scope was recorded")
		}
	})
	t.Run("expectation", func(t *testing.T) {
		ctx := t.Context()
		f, p, consent := plan(t)
		appendRecord(t, f.store, "op:idle:adopt", &BindAsk{
			Project: f.workspace.project,
			Effect: BindEffect{
				Reason: BindCauseAdopt, CopyID: p.Copy.CopyID, NewR: f.workspace.Registration(),
				Thread: p.Thread, NewV: p.Target, NewGeneration: p.Generation, DecisionID: consent.DecisionID,
				ExpectedAfter: Expectation{
					CopyID: p.Copy.CopyID, ExpectedLine: p.Target.LineID,
					ExpectedGeneration: p.Generation, AnchorNode: f.target.NodeID,
				},
			},
		}, &BindOut{AtUTCns: 50, Generation: p.Generation})
		_, err := f.seat.CommitSwitch(ctx, SwitchCommitRequest{Seat: f.seat, Plan: p, Consent: consent})
		requireError(t, err, ErrOperationMismatch)
	})
}

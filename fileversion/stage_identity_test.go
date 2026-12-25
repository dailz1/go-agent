package fileversion

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestStageByRequestRecord(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	request := issue48Request(f)
	request.Selection = Selection{Action: switchActionWhole, Route: switchRouteNewLine, TargetV: f.target, NewLineName: "line-7"}
	appendRecord(t, f.store, "op:rec", request, &SwitchRequestOut{AtUTCns: 20, RequestID: "req-7"})
	_, _, err := f.store.AppendOperation(ctx, "op:rec-2", request, &SwitchRequestOut{AtUTCns: 21, RequestID: "req-7"})
	if err == nil {
		t.Fatal("a second request took the ID of the first")
	}
	requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
		if _, ok := idx.ext.switches["op:rec"]; !ok {
			return errors.New("the stage is not filed under the record of the request")
		}
		if _, ok := idx.ext.switches["req-7"]; ok {
			return errors.New("the stage is filed under the ID the output names")
		}
		if taken, where := switchLineNameTaken(idx, "line-7"); !taken || where != "the request op:rec" {
			return fmt.Errorf("the request under another ID claims no name: %v %q", taken, where)
		}
		return nil
	}))
	issue48Cancel(t, f, "op:rec:cancel", "op:rec", "cancel", "withdrawn")
	requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
		if stage := idx.ext.switches["op:rec"]; stage == nil || stage.Stage != "cancelled" {
			return errors.New("the cancellation did not reach the stage of the record")
		}
		return nil
	}))
}

func TestStageByIntentRecord(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	appendRecord(t, f.store, "op:rec", issue48Request(f), &SwitchRequestOut{AtUTCns: 20, RequestID: "op:rec"})
	appendRecord(t, f.store, "op:lane", &DirIntentAsk{
		Project: f.workspace.project, SourceRef: issue48Ref(t, f, "op:rec", "switch_request"),
		Registration: f.workspace.Registration(), Copy: f.state, P: f.node, TargetV: f.target,
		Seal: issue48Seal, Destination: Destination{CanonicalPath: "/tmp/stage-lane"},
		NewCopyID: "copy-stage", NewT: ThreadRef{StoreNamespace: "ns", ThreadID: "th-stage"}, NewLineName: "stage-lane",
	}, &DirIntentOut{AtUTCns: 30, IntentID: "intent-9"})
	appendRecord(t, f.store, "op:lane:handoff", &DirHandoffAsk{
		Project: f.workspace.project, IntentRef: issue48Ref(t, f, "op:lane", "dir_intent"), Owner: f.owner, SourceC: f.state,
	}, &DirHandoffOut{AtUTCns: 31})
	requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
		if _, ok := idx.ext.dirs["intent-9"]; ok {
			return errors.New("the stage is filed under the ID the output names")
		}
		stage := idx.ext.dirs["op:lane"]
		if stage == nil || stage.Stage != "handoff" {
			return errors.New("the handoff did not reach the stage of the intent record")
		}
		return nil
	}))
}

// requireCancelledRefusal fails the test when a record whose owner was
// cancelled is appended, or when it is refused for another reason.
func requireCancelledRefusal(t *testing.T, s *Store, name, op string, ask RecordAsk, out RecordOut) {
	t.Helper()
	_, _, err := s.AppendOperation(t.Context(), op, ask, out)
	if !errors.Is(err, ErrCorruptLog) {
		t.Fatalf("the %s of a cancelled owner returned %v, want a refused record", name, err)
	}
	if !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("the %s was refused for %v, not for the cancellation", name, err)
	}
}

// TestIdentityCancelledOwnerRefused holds the fold to the cancellation: a
// record whose owner belongs to a cancelled request is refused, whoever
// appends it.
func TestIdentityCancelledOwnerRefused(t *testing.T) {
	t.Run("switch", func(t *testing.T) {
		ctx := t.Context()
		f := newSwitchFixture(t)
		plan, err := f.seat.PlanSwitch(ctx, f.request("op:x"))
		requireOK(t, err)
		apply := f.applyRequest(plan)
		_, err = f.seat.ApplySwitch(ctx, apply)
		requireOK(t, err)
		request := issue48Ref(t, f, "op:x", "switch_request")
		prepared := issue48Ref(t, f, "op:x:prepare", "restore_prepared")
		// A write of the armed preparation whose receipt never landed.
		appendRecord(t, f.store, writeOpID("op:x:prepare", writePurposeIntent, 900), &WriteIntentAsk{
			Project: f.workspace.project, OwnerOp: "op:x:prepare", Copy: f.state, Ordinal: 900, Path: "b.txt", Action: "create",
		}, &WriteIntentOut{AtUTCns: 40})
		appendRecord(t, f.store, "op:x:cancel", &OperationCancelAsk{
			Project: f.workspace.project, OwnerRef: request, DecisionID: "cancel",
			Owner: f.owner, ExpectedStage: "requested", Reason: "the request is withdrawn",
		}, &OperationCancelOut{AtUTCns: 41})
		for _, tc := range []struct {
			name, op string
			ask      RecordAsk
			out      RecordOut
		}{
			{"write intent", writeOpID("op:x:prepare", writePurposeIntent, 901), &WriteIntentAsk{
				Project: f.workspace.project, OwnerOp: "op:x:prepare", Copy: f.state, Ordinal: 901, Path: "c.txt", Action: "create",
			}, &WriteIntentOut{AtUTCns: 42}},
			{"write receipt", writeOpID("op:x:prepare", writePurposeReceipt, 900), &ActualWriteAsk{
				Project: f.workspace.project, OwnerOp: "op:x:prepare", Copy: f.state, Ordinal: 900, Path: "b.txt", Action: "create",
			}, &ActualWriteOut{AtUTCns: 42}},
			{"stop proof", "op:x:stop", &StoppedAsk{
				Project: f.workspace.project, OwnerOp: "op:x:prepare", Copy: f.state,
				Proof: StopProof{Disposition: "neverStarted"},
			}, &StoppedOut{AtUTCns: 42}},
			{"reservation", "op:x:reserve:2", &ReserveAsk{
				Project: f.workspace.project, OwnerOp: "op:x", Copy: f.state, Limits: f.limits,
			}, &ReserveOut{AtUTCns: 42}},
			{"plan part", "op:x:plan:2", &PlanPartAsk{
				Project: f.workspace.project, OwnerOp: "op:x", PlanID: "plan-2",
			}, &PlanPartOut{AtUTCns: 42}},
			{"preparation", "op:x:prepare:2", &RestorePreparedAsk{
				Project: f.workspace.project, SourceRef: request,
				NewG: f.state.Generation + 1, OldG: f.state.Generation, P: f.node, Seal: issue48Seal, SourceC: f.state,
			}, &RestorePreparedOut{AtUTCns: 42, SpareLine: 901, NewLine: 902}},
			{"load intent", "op:x:load", &LoadIntentAsk{
				Project: f.workspace.project, RestoreRef: prepared,
			}, &LoadIntentOut{AtUTCns: 42}},
			{"commit", "op:x:commit", &SwitchCommitAsk{
				Project: f.workspace.project, PreparedRef: prepared,
			}, &SwitchCommitOut{AtUTCns: 42}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				requireCancelledRefusal(t, f.store, tc.name, tc.op, tc.ask, tc.out)
			})
		}
	})
	t.Run("directory", func(t *testing.T) {
		ctx := t.Context()
		f := newSwitchFixture(t)
		_, err := f.seat.PlanSwitch(ctx, f.request("op:x"))
		requireOK(t, err)
		destination := Destination{CanonicalPath: "/tmp/lane"}
		appendRecord(t, f.store, "op:x:lane", &DirIntentAsk{
			Project: f.workspace.project, SourceRef: issue48Ref(t, f, "op:x", "switch_request"),
			Registration: f.workspace.Registration(), Copy: f.state, P: f.node, TargetV: f.target,
			Seal: issue48Seal, Destination: destination, NewCopyID: "copy-new",
			NewT: ThreadRef{StoreNamespace: "ns", ThreadID: "th-new"}, NewLineName: "lane",
		}, &DirIntentOut{AtUTCns: 50, IntentID: "op:x:lane"})
		appendRecord(t, f.store, "op:x:lane:handoff", &DirHandoffAsk{
			Project: f.workspace.project, IntentRef: issue48Ref(t, f, "op:x:lane", "dir_intent"), Owner: f.owner, SourceC: f.state,
		}, &DirHandoffOut{AtUTCns: 51})
		appendRecord(t, f.store, "op:x:lane:prepare", &DirPrepareAsk{
			Project: f.workspace.project, IntentRef: issue48Ref(t, f, "op:x:lane", "dir_intent"),
			HandoffRef: issue48Ref(t, f, "op:x:lane:handoff", "dir_handoff"),
			SourceR:    f.workspace.Registration(), SourceC: f.state, Destination: destination, Seal: issue48Seal,
		}, &DirPrepareOut{AtUTCns: 52})
		appendRecord(t, f.store, "op:x:lane:identity", &DirIdentityAsk{
			Project: f.workspace.project, PrepareRef: issue48Ref(t, f, "op:x:lane:prepare", "dir_prepare"),
			CanonicalPath: "/tmp/lane", FsID: "fs-1",
		}, &DirIdentityOut{AtUTCns: 52})
		appendRecord(t, f.store, "op:x:cancel", &OperationCancelAsk{
			Project: f.workspace.project, OwnerRef: issue48Ref(t, f, "op:x", "switch_request"), DecisionID: "cancel",
			Owner: f.owner, ExpectedStage: "prepared", Reason: "the request is withdrawn",
		}, &OperationCancelOut{AtUTCns: 53})
		lane := issue48Ref(t, f, "op:x:lane", "dir_intent")
		handoff := issue48Ref(t, f, "op:x:lane:handoff", "dir_handoff")
		prepare := issue48Ref(t, f, "op:x:lane:prepare", "dir_prepare")
		request := issue48Ref(t, f, "op:x", "switch_request")
		for _, tc := range []struct {
			name, op string
			ask      RecordAsk
			out      RecordOut
		}{
			{"handoff", "op:x:lane:handoff:2", &DirHandoffAsk{
				Project: f.workspace.project, IntentRef: lane, Owner: f.owner, SourceC: f.state,
			}, &DirHandoffOut{AtUTCns: 54}},
			{"preparation", "op:x:lane:prepare:2", &DirPrepareAsk{
				Project: f.workspace.project, IntentRef: lane, HandoffRef: handoff,
				SourceR: f.workspace.Registration(), SourceC: f.state, Destination: destination, Seal: issue48Seal,
			}, &DirPrepareOut{AtUTCns: 54}},
			{"identity", "op:x:lane:identity:2", &DirIdentityAsk{
				Project: f.workspace.project, PrepareRef: prepare, CanonicalPath: "/tmp/lane", FsID: "fs-1",
			}, &DirIdentityOut{AtUTCns: 54}},
			{"completion", "op:x:lane:complete", &DirCompleteAsk{
				Project: f.workspace.project, IntentRef: lane, PrepareRef: prepare,
			}, &DirCompleteOut{AtUTCns: 54}},
			{"intent", "op:x:lane:2", &DirIntentAsk{
				Project: f.workspace.project, SourceRef: request,
				Registration: f.workspace.Registration(), Copy: f.state, P: f.node, TargetV: f.target,
				Seal: issue48Seal, Destination: Destination{CanonicalPath: "/tmp/lane-2"}, NewCopyID: "copy-new-2",
				NewT: ThreadRef{StoreNamespace: "ns", ThreadID: "th-new-2"}, NewLineName: "lane-2",
			}, &DirIntentOut{AtUTCns: 54, IntentID: "op:x:lane:2"}},
			{"write of the lane", writeOpID("op:x:lane:identity", writePurposeIntent, 1), &WriteIntentAsk{
				Project: f.workspace.project, OwnerOp: "op:x:lane:identity", Copy: f.state, Ordinal: 1, Path: "a.txt", Action: "create",
			}, &WriteIntentOut{AtUTCns: 54}},
			{"reservation", "op:x:lane:reserve", &ReserveAsk{
				Project: f.workspace.project, OwnerOp: "op:x:lane", Copy: f.state, Limits: f.limits,
			}, &ReserveOut{AtUTCns: 54}},
			{"plan part", "op:x:lane:plan", &PlanPartAsk{
				Project: f.workspace.project, OwnerOp: "op:x:lane", PlanID: "plan-2",
			}, &PlanPartOut{AtUTCns: 54}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				requireCancelledRefusal(t, f.store, tc.name, tc.op, tc.ask, tc.out)
			})
		}
	})
}

package fileversion

import (
	"errors"
	"fmt"
	"testing"
)

func TestOwnershipStopProofReleased(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	plan, err := f.seat.PlanSwitch(ctx, f.request("op:x"))
	requireOK(t, err)
	apply := f.applyRequest(plan)
	out, err := f.seat.ApplySwitch(ctx, apply)
	requireOK(t, err)
	_, err = f.workspace.commitSwitchStop(ctx, apply, StopProof{
		Stop: StopEvidence{
			Method: "cgroup", IssuerID: "host", InstanceID: "inst-1",
			ExecutionDomain: "domain-1", ArmID: "arm-1", Copy: plan.Copy,
		},
		Disposition: "joined", SealID: "seal-stop",
	})
	requireOK(t, err)
	_, err = f.seat.CommitSwitch(ctx, commitRequest(f, plan, out, apply))
	requireOK(t, err)
	requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
		for _, holder := range idx.pendingHolders() {
			if holder.Kind == "stopped" {
				return errors.New("the committed switch still holds the stop proof " + holder.Op)
			}
		}
		return nil
	}))
}

func TestOwnershipHandoffRetry(t *testing.T) {
	ctx := t.Context()
	f := newBranchFixture(t)
	f.plan(t, "op:b")
	appendRecord(t, f.store, "op:other", &DirIntentAsk{
		Project: f.workspace.project, SourceRef: f.refOf(t, "op:b", "switch_request"),
		Registration: f.workspace.Registration(), Copy: f.switchFixture.state, P: f.switchFixture.node, TargetV: f.switchFixture.target,
		Seal: issue48Seal, Destination: Destination{CanonicalPath: "/tmp/other-lane"},
		NewCopyID: "copy-other", NewT: ThreadRef{StoreNamespace: "ns", ThreadID: "th-other"}, NewLineName: "other-lane",
	}, &DirIntentOut{AtUTCns: 40, IntentID: "op:other"})
	appendRecord(t, f.store, "op:b:handoff", &DirHandoffAsk{
		Project: f.workspace.project, IntentRef: f.refOf(t, "op:other", "dir_intent"), Owner: f.owner, SourceC: f.switchFixture.state,
	}, &DirHandoffOut{AtUTCns: 41})
	_, err := f.workspace.HandoffBranch(ctx, BranchHandoff{Intent: "op:b", Seat: f.seat, Owner: f.owner})
	requireError(t, err, ErrOperationMismatch)
}

func TestOwnershipLaneRecords(t *testing.T) {
	own := RecordRef{Op: "op:b", Step: "dir_intent"}
	other := RecordRef{Op: "op:other", Step: "dir_intent"}
	request := RecordRef{Op: "op:b", Step: "switch_request"}
	for _, tc := range []struct {
		name   string
		intent RecordRef
		want   bool
	}{
		{"its own intent", own, true},
		{"another intent", other, false},
		{"a request", request, false},
	} {
		if got := handoffAnswers(&DirHandoffAsk{IntentRef: tc.intent}, "op:b"); got != tc.want {
			t.Fatalf("the handoff of %s answered %v", tc.name, got)
		}
		if got := completionAnswers(&DirCompleteAsk{IntentRef: tc.intent}, "op:b"); got != tc.want {
			t.Fatalf("the completion of %s answered %v", tc.name, got)
		}
	}
}

func TestOwnershipOwnerKind(t *testing.T) {
	f := newSwitchFixture(t)
	appendRecord(t, f.store, "op:both", issue48Request(f), &SwitchRequestOut{AtUTCns: 20, RequestID: "op:both"})
	rows := []PlanRow{{Path: "a.txt", AllowedActions: []string{writeActionCreate}, ExpectedF: FileState{Type: fileTypeAbsent}, MaxNewBytes: 1 << 20}}
	appendRecord(t, f.store, "op:both:plan", &PlanPartAsk{
		Project: operationProject, OwnerOp: "op:both", PlanID: "op:both:plan", Index: 0, Rows: rows,
	}, &PlanPartOut{AtUTCns: 21, Digest: planPartDigest(rows), RowCount: uint64(len(rows))})
	issue48Reserve(t, f, "op:both:reserve", "op:both", "both-reservation")
}

func TestOwnershipSavedSource(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	for _, op := range []OperationID{"op:a", "op:b", "op:c"} {
		appendRecord(t, f.store, string(op), issue48Request(f), &SwitchRequestOut{AtUTCns: 20, RequestID: string(op)})
	}
	requestA := issue48Ref(t, f, "op:a", "switch_request")
	requestB := issue48Ref(t, f, "op:b", "switch_request")
	save := func(ref *RecordRef, windows []ScanWindow) *BoundarySavedAsk {
		return &BoundarySavedAsk{
			Project: operationProject, Obligation: f.obligation, Owner: f.owner, Copy: f.state, SaveOp: "op:save",
			SourceV: f.base, EndObservation: Observation{BaseTree: f.tree, ResultTree: f.tree, ClassificationTree: f.tree},
			VerifiedRefs: []RecordRef{}, ClearedVersions: []uint64{}, Route: switchSaveHeld,
			Image:        &NodeImage{Kind: "existing", NodeID: f.node, Tree: f.tree},
			Window:       ScanWindow{Attempt: 1, StartUTCns: 1, EndUTCns: 2, ElapsedNS: 1},
			ExpectedHead: f.node, ScanWindows: windows, RequestRef: ref,
		}
	}
	appendRecord(t, f.store, "op:a:source", save(&requestB, []ScanWindow{{Attempt: 1, StartUTCns: 1, EndUTCns: 2, ElapsedNS: 1}}),
		&BoundarySavedOut{AtUTCns: 30, Node: f.node, Line: f.line})
	appendRecord(t, f.store, "op:a:source:alt", save(&requestA, []ScanWindow{{Attempt: 1, StartUTCns: 1, EndUTCns: 2, ElapsedNS: 1}}),
		&BoundarySavedOut{AtUTCns: 31, Node: f.node, Line: f.line})
	appendRecord(t, f.store, "op:c:source", save(nil, nil), &BoundarySavedOut{AtUTCns: 32, Node: f.node, Line: f.line})
	requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
		if ref, _, ok := idx.savedSourceOf("op:a"); !ok || ref.Op != "op:a:source:alt" {
			return errors.New("the save that names the request was not found")
		}
		if ref, _, ok := idx.savedSourceOf("op:b"); !ok || ref.Op != "op:a:source" {
			return errors.New("the save filed under another name was not found")
		}
		if ref, _, ok := idx.savedSourceOf("op:c"); !ok || ref.Op != "op:c:source" {
			return errors.New("the save that names no request was not found")
		}
		return nil
	}))
}

func TestOwnershipPlanPart(t *testing.T) {
	f := newSwitchFixture(t)
	for _, op := range []OperationID{"op:a", "op:b"} {
		appendRecord(t, f.store, string(op), issue48Request(f), &SwitchRequestOut{AtUTCns: 20, RequestID: string(op)})
	}
	rows := []PlanRow{{Path: "a.txt", AllowedActions: []string{writeActionCreate}, ExpectedF: FileState{Type: fileTypeAbsent}, MaxNewBytes: 1 << 20}}
	appendRecord(t, f.store, "op:a:plan", &PlanPartAsk{
		Project: operationProject, OwnerOp: "op:b", PlanID: "op:b:plan", Index: 0, Rows: rows,
	}, &PlanPartOut{AtUTCns: 21, Digest: planPartDigest(rows), RowCount: uint64(len(rows))})
	appendRecord(t, f.store, "op:a:plan:alt", &PlanPartAsk{
		Project: operationProject, OwnerOp: "op:a", PlanID: "op:a:plan", Index: 0, Rows: rows,
	}, &PlanPartOut{AtUTCns: 22, Digest: planPartDigest(rows), RowCount: uint64(len(rows))})
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		if ref, _, ok := idx.planPartOf("op:a", "op:a:plan"); !ok || ref.Op != "op:a:plan:alt" {
			return errors.New("the plan part of the owner was not found")
		}
		return nil
	}))
}

func TestOwnershipEarlierWork(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	for _, op := range []OperationID{"op:a", "op:b"} {
		_, err := f.seat.PlanSwitch(ctx, f.request(op))
		requireOK(t, err)
	}
	appendRecord(t, f.store, "op:a:prepare", &RestorePreparedAsk{
		Project: f.workspace.project, SourceRef: issue48Ref(t, f, "op:b", "switch_request"),
		NewG: f.state.Generation + 1, OldG: f.state.Generation, P: f.node, Seal: issue48Seal, SourceC: f.state,
	}, &RestorePreparedOut{AtUTCns: 40, SpareLine: 901, NewLine: 902})
	requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
		err := checkSwitchEarlierWork(idx, f.request("op:a"))
		if !errors.Is(err, ErrPendingWork) {
			return fmt.Errorf("the preparation of another switch at the derived key answered %v", err)
		}
		return nil
	}))
}

func TestOwnershipPreparationOwner(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	for _, op := range []OperationID{"op:a", "op:b"} {
		_, err := f.seat.PlanSwitch(ctx, f.request(op))
		requireOK(t, err)
	}
	issue48Preparation(t, f, "op:b:prep-alt", "op:b", 901, 902)
	appendRecord(t, f.store, "op:b:write:1", &WriteIntentAsk{
		Project: operationProject, OwnerOp: "op:b:prep-alt", Ordinal: 1, Path: "a.txt", Action: "create",
	}, &WriteIntentOut{AtUTCns: 50})
	requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
		if copy := copyOfPreparation(idx, "op:b:prep-alt", "restore_prepared"); copy != f.state.CopyID {
			return fmt.Errorf("the preparation under another name answered the copy %q", copy)
		}
		if owner, ok := switchIntentRequest(idx, "op:b:write:1"); !ok || owner != "op:b" {
			return fmt.Errorf("the write of the preparation under another name answered %q", owner)
		}
		return nil
	}))
}

func TestOwnershipLineName(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	for _, op := range []OperationID{"op:a", "op:b"} {
		_, err := f.seat.PlanSwitch(ctx, f.request(op))
		requireOK(t, err)
	}
	appendRecord(t, f.store, "op:a:prepare", &RestorePreparedAsk{
		Project: f.workspace.project, SourceRef: issue48Ref(t, f, "op:b", "switch_request"),
		NewG: f.state.Generation + 1, OldG: f.state.Generation, P: f.node, Seal: issue48Seal, SourceC: f.state,
		Selection: Selection{Action: switchActionWhole, Route: switchRouteNewLine, TargetV: f.target, NewLineName: "line-x"},
	}, &RestorePreparedOut{AtUTCns: 40, SpareLine: 901, NewLine: 902})
	requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
		if taken, _ := idx.switchLineNameTakenBy("line-x", "op:a"); !taken {
			return errors.New("the preparation of another switch at the derived key did not hold the name")
		}
		return nil
	}))
}

func holderPending(idx *index, op, kind string) bool {
	_, pending := idx.ext.holders[holderKey{Op: op, Kind: kind}]
	return pending
}

func anyHolderPending(idx *index, op string) bool {
	for key := range idx.ext.holders {
		if key.Op == op {
			return true
		}
	}
	return false
}

func holderPinsNode(idx *index, op, kind string, node NodeID) bool {
	return idx.ext.pins[node][holderKey{Op: op, Kind: kind}]
}

func holderPinsReservation(idx *index, op, kind, reservation string) bool {
	return idx.ext.resPins[reservation][holderKey{Op: op, Kind: kind}]
}

// ownershipLane files a request and the directory intent of a lane the
// way the workspace does, without the seat: the second phase reads the
// records, and a test that stands between them must hold no seat.
func ownershipLane(t *testing.T, f *switchFixture, op, line string) {
	t.Helper()
	appendRecord(t, f.store, op, &SwitchRequestAsk{
		Project: operationProject,
		Base: SwitchBase{
			Registration: f.workspace.Registration(), Copy: f.state, Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
			Version: f.base, Attachment: switchRouteHistory, Owner: f.owner, ScopeHash: "scope-" + line,
		},
		Selection: Selection{Action: switchActionWhole, Route: switchRouteNewLine, TargetV: f.target, NewLineName: line + "-line"},
	}, &SwitchRequestOut{AtUTCns: 59, RequestID: op})
	appendRecord(t, f.store, op, &DirIntentAsk{
		Project: f.workspace.project, SourceRef: issue48Ref(t, f, op, "switch_request"),
		Registration: f.workspace.Registration(), Copy: f.state, P: f.node, TargetV: f.target,
		Seal: issue48Seal, Destination: Destination{CanonicalPath: "/tmp/" + line},
		NewCopyID: "copy-" + line, NewT: ThreadRef{StoreNamespace: "ns", ThreadID: "th-" + line}, NewLineName: line,
	}, &DirIntentOut{AtUTCns: 60, IntentID: op})
}

// TestOwnershipForeignHandoffUnderTheKey holds the second phase of a
// branch to the record it reads: a handoff filed under the key of a
// branch that names another intent does not answer the branch.
func TestOwnershipForeignHandoffUnderTheKey(t *testing.T) {
	f := newBranchFixture(t)
	ownershipLane(t, f.switchFixture, "op:other", "other")
	ownershipLane(t, f.switchFixture, "op:mine", "mine")
	// The branch was handed off under a key of its own, so it stands in
	// the stage the second phase continues.
	appendRecord(t, f.store, "op:mine:handoff:2", &DirHandoffAsk{
		Project: f.workspace.project, IntentRef: issue48Ref(t, f.switchFixture, "op:mine", "dir_intent"),
		Owner: f.owner, SourceC: f.state,
	}, &DirHandoffOut{AtUTCns: 62})
	// The handoff of the other branch is filed under the key the second
	// phase reads.
	appendRecord(t, f.store, "op:mine:handoff", &DirHandoffAsk{
		Project: f.workspace.project, IntentRef: issue48Ref(t, f.switchFixture, "op:other", "dir_intent"),
		Owner: f.owner, SourceC: f.state,
	}, &DirHandoffOut{AtUTCns: 63})
	// The second phase takes the registry lock: the seat of the fixture
	// is released before it starts.
	requireOK(t, f.seat.Release(t.Context()))
	_, err := f.workspace.MaterializeBranch(t.Context(), BranchMaterialize{
		Intent: "op:mine", Capacity: f.capacity, Limits: f.limits,
	})
	requireError(t, err, ErrOperationMismatch)
}

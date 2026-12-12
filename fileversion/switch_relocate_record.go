package fileversion

import "fmt"

// The relocate lane holds the cancellation of a switch, the relocation of a
// registration and the explicit release of a retained hold.

// switchRelocateRecordPlanners maps the kinds of the relocate lane to their
// validation.
var switchRelocateRecordPlanners = map[string]operationPlanner{
	"operation_cancel": planOperation((*index).planOperationCancel),
	"rehome_prepared":  planOperation((*index).planRehomePrepared),
	"rehome_commit":    planOperation((*index).planRehomeCommit),
	"retained_release": planOperation((*index).planRetainedRelease),
}

// planOperationCancel withdraws the right of one operation and the
// references it no longer needs. It touches no other operation.
func (idx *index) planOperationCancel(r record, ask *OperationCancelAsk, _ *OperationCancelOut) (recordRefs, func(), error) {
	owner, err := idx.resolveRef(ask.OwnerRef)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if owner.Kind != "switch_request" {
		return recordRefs{}, nil, fmt.Errorf("the cancelled owner is a %s record", owner.Kind)
	}
	if ask.DecisionID == "" {
		return recordRefs{}, nil, fmt.Errorf("the cancellation has no decision ID")
	}
	if ask.ExpectedStage != "" {
		state, ok := idx.ext.switches[ask.OwnerRef.Op]
		if !ok {
			return recordRefs{}, nil, fmt.Errorf("the request %q is unknown", ask.OwnerRef.Op)
		}
		if state.Stage != ask.ExpectedStage {
			return recordRefs{}, nil, fmt.Errorf("the request is in stage %q, not %q", state.Stage, ask.ExpectedStage)
		}
	}
	return recordRefs{}, func() {
		if state, ok := idx.ext.switches[ask.OwnerRef.Op]; ok {
			state.Stage = "cancelled"
		}
		idx.releaseHolders("operation_cancel")
		idx.addHolder(r.Op, "operation_cancel", r.Seq, recordRefs{}, "the cancellation holds no reference")
	}, nil
}

// planRehomePrepared reserves the candidate registration of a relocation and
// the exact marker change it needs.
func (idx *index) planRehomePrepared(r record, ask *RehomePreparedAsk, _ *RehomePreparedOut) (recordRefs, func(), error) {
	if err := idx.requireKind("bind"); err != nil {
		return recordRefs{}, nil, err
	}
	if _, ok := idx.ext.copies[ask.OldC.CopyID]; !ok {
		return recordRefs{}, nil, fmt.Errorf("copy %q is not registered", ask.OldC.CopyID)
	}
	if ask.CandidateR.RegistrationID == ask.OldR.RegistrationID {
		return recordRefs{}, nil, fmt.Errorf("the candidate registration is the old one")
	}
	if ask.ConfirmationID == "" {
		return recordRefs{}, nil, fmt.Errorf("the relocation has no confirmation")
	}
	if ask.DestCopyID == "" {
		return recordRefs{}, nil, fmt.Errorf("the relocation names no copy")
	}
	refs := recordRefs{
		Nodes:   compactNodes(ask.OldV.NodeID, ask.BaselineI.NodeID),
		Objects: append(observationRoots(&ask.Observation), fileStateRoots(&ask.OldMarkerF)...),
		Reservations: []reservationRef{
			{Class: reservationTarget, ID: ask.DestCopyID},
		},
	}
	if ask.NewT != nil {
		refs.Reservations = append(refs.Reservations,
			reservationRef{Class: reservationThread, ID: ask.NewT.ThreadID})
	}
	return refs, func() {
		idx.addHolder(r.Op, "rehome_prepared", r.Seq, refs, "the relocation holds its candidate")
	}, nil
}

// planRehomeCommit retires the old registration and raises the generation.
// A copied copy gets its own number and its own generation.
func (idx *index) planRehomeCommit(r record, ask *RehomeCommitAsk, out *RehomeCommitOut) (recordRefs, func(), error) {
	prepared, err := idx.resolveRef(ask.PrepareRef)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if prepared.Kind != "rehome_prepared" {
		return recordRefs{}, nil, fmt.Errorf("the commit owner is a %s record", prepared.Kind)
	}
	copyState, ok := idx.ext.copies[ask.Bind.CopyID]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("copy %q is not registered", ask.Bind.CopyID)
	}
	if out.Generation != copyState.Generation+1 {
		return recordRefs{}, nil, fmt.Errorf("the generation %d does not follow %d", out.Generation, copyState.Generation)
	}
	switch ask.LineEffect.Kind {
	case "unchanged", "requireHead", "newReservedLine", "compareAdvance":
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown line effect %q", ask.LineEffect.Kind)
	}
	refs := recordRefs{
		Nodes:   compactNodes(ask.Bind.NewV.NodeID),
		Objects: rootHash(ask.MarkerCheck.ObservationTree),
	}
	return refs, func() {
		copyState.Generation = out.Generation
		copyState.Registration = ask.CandidateR
		copyState.Line = ask.Bind.NewV.LineID
		copyState.Node = ask.Bind.NewV.NodeID
		idx.addHolder(r.Op, "rehome_commit", r.Seq, refs, "the relocation holds the new registration")
	}, nil
}

// planRetainedRelease releases a detached hold the user decided about. It
// releases exactly the named hold.
func (idx *index) planRetainedRelease(r record, ask *RetainedReleaseAsk, _ *RetainedReleaseOut) (recordRefs, func(), error) {
	info, err := idx.resolveRef(ask.HoldRef)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if _, ok := idx.ext.holders[info.Op]; !ok {
		return recordRefs{}, nil, fmt.Errorf("operation %q holds no reference to release", info.Op)
	}
	if ask.UserDecisionID == "" {
		return recordRefs{}, nil, fmt.Errorf("the release has no decision ID")
	}
	return recordRefs{}, func() {
		delete(idx.ext.holders, info.Op)
		idx.ext.releaseRefs(info.Op)
		idx.addHolder(r.Op, "retained_release", r.Seq, recordRefs{}, "the release holds no reference")
	}, nil
}

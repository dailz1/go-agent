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
//
// The owner is the switch request of a switch or of a directory branch. A
// branch keeps the stage of its lane under its intent, so the expected
// stage is compared with that stage first, and a cancelled branch is
// marked cancelled under both.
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
	_, branch := idx.ext.dirs[ask.OwnerRef.Op]
	if ask.ExpectedStage != "" {
		state := idx.ext.switches[ask.OwnerRef.Op]
		if branch {
			state = idx.ext.dirs[ask.OwnerRef.Op]
		}
		if state == nil {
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
		if branch {
			idx.ext.dirs[ask.OwnerRef.Op].Stage = "cancelled"
		}
		idx.releaseHolderOps("operation_cancel", ask.OwnerRef.Op, ask.OwnerRef.Op+":prepare")
		idx.addHolder(r.Op, "operation_cancel", r.Seq, recordRefs{}, "the cancellation holds no reference")
	}, nil
}

// planRehomePrepared reserves the candidate registration of a relocation,
// the seat of the copy it moves and the exact marker change it needs.
// The old copy state it names must be the one the ledger holds, and a
// copy has at most one pending relocation.
func (idx *index) planRehomePrepared(r record, ask *RehomePreparedAsk, _ *RehomePreparedOut) (recordRefs, func(), error) {
	if err := idx.requireKind("bind"); err != nil {
		return recordRefs{}, nil, err
	}
	state, ok := idx.ext.copies[ask.OldC.CopyID]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("copy %q is not registered", ask.OldC.CopyID)
	}
	if ask.OldC.RegistrationID != state.Registration.RegistrationID || ask.OldC.Generation != state.Generation {
		return recordRefs{}, nil, fmt.Errorf("copy %q is at registration %q generation %d, the preparation names %q generation %d",
			ask.OldC.CopyID, state.Registration.RegistrationID, state.Generation, ask.OldC.RegistrationID, ask.OldC.Generation)
	}
	switch ask.Kind {
	case "move", "migrate":
		if ask.DestCopyID != ask.OldC.CopyID {
			return recordRefs{}, nil, fmt.Errorf("a %s keeps the copy %q, the preparation names %q", ask.Kind, ask.OldC.CopyID, ask.DestCopyID)
		}
		if ask.Kind == "migrate" && !ask.SoleSource {
			return recordRefs{}, nil, fmt.Errorf("a migration needs the sole-source confirmation")
		}
		if ask.Kind == "move" && (ask.NewMarkerF.Blob == nil || ask.OldMarkerF.Blob == nil || *ask.NewMarkerF.Blob != *ask.OldMarkerF.Blob) {
			return recordRefs{}, nil, fmt.Errorf("a move keeps its marker: both marker ends must be the same object")
		}
	case "copy":
		if ask.DestCopyID == "" || ask.DestCopyID == ask.OldC.CopyID {
			return recordRefs{}, nil, fmt.Errorf("a copy registers another copy, the preparation names %q", ask.DestCopyID)
		}
		if ask.NewT == nil || ask.NewT.ThreadID == "" || !validLineName(ask.NewLineName) {
			return recordRefs{}, nil, fmt.Errorf("a copy names no thread or no line name")
		}
		baseline := idx.nodes[ask.BaselineI.NodeID]
		if baseline == nil || baseline.deleted || baseline.Line == 0 || idx.names[ask.NewLineName] != baseline.Line {
			return recordRefs{}, nil, fmt.Errorf("the line name %q does not name the line of the baseline %v", ask.NewLineName, ask.BaselineI.NodeID)
		}
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown relocation kind %q", ask.Kind)
	}
	if ask.CandidateR.RegistrationID == ask.OldR.RegistrationID {
		return recordRefs{}, nil, fmt.Errorf("the candidate registration is the old one")
	}
	if ask.CandidateR.RegistrationID == "" || ask.CandidateR.CanonicalPath == "" ||
		ask.CandidateR.PersistentRootHandle == "" || ask.CandidateR.MarkerID == "" {
		return recordRefs{}, nil, fmt.Errorf("the candidate registration has no identity")
	}
	if ask.ConfirmationID == "" {
		return recordRefs{}, nil, fmt.Errorf("the relocation has no confirmation")
	}
	if ask.OldMarkerF.Blob == nil || ask.NewMarkerF.Blob == nil {
		return recordRefs{}, nil, fmt.Errorf("the preparation names no marker ends")
	}
	for op, holder := range idx.ext.holders {
		if holder.Kind == "rehome_prepared" && op != r.Op && copyOfPreparation(idx, op, "rehome_prepared") == ask.OldC.CopyID {
			return recordRefs{}, nil, fmt.Errorf("copy %q already has the pending relocation %q: %w", ask.OldC.CopyID, op, ErrBusy)
		}
	}
	refs := recordRefs{
		Nodes:        compactNodes(ask.OldV.NodeID, ask.BaselineI.NodeID),
		Objects:      append(observationRoots(&ask.Observation), fileStateRoots(&ask.OldMarkerF)...),
		Reservations: []reservationRef{{Class: reservationTarget, ID: ask.CandidateR.CanonicalPath}},
	}
	if ask.Kind == "copy" {
		refs.Reservations = append(refs.Reservations,
			reservationRef{Class: reservationSeat, ID: ask.DestCopyID},
			reservationRef{Class: reservationThread, ID: ask.NewT.ThreadID})
	} else {
		refs.Reservations = append(refs.Reservations, reservationRef{Class: reservationSeat, ID: ask.OldC.CopyID})
	}
	return refs, func() {
		idx.addHolder(r.Op, "rehome_prepared", r.Seq, refs, "the relocation holds its candidate")
	}, nil
}

// planRehomeCommit is the terminal frame of a relocation. Only this
// frame opens the new registration: a move and a migration retire the
// old registration of the same copy and raise its generation; a copy
// publishes the new copy at generation one. The preparation of this
// relocation is released here, exactly that one.
func (idx *index) planRehomeCommit(r record, ask *RehomeCommitAsk, out *RehomeCommitOut) (recordRefs, func(), error) {
	prepared, err := idx.resolveRef(ask.PrepareRef)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if prepared.Kind != "rehome_prepared" {
		return recordRefs{}, nil, fmt.Errorf("the commit owner is a %s record", prepared.Kind)
	}
	stored, ok := idx.receipts[receiptKey{prepared.Op, "rehome_prepared"}]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("the preparation %q is not in the log", prepared.Op)
	}
	var preparedAsk RehomePreparedAsk
	if err := decodeCanonicalShape(stored.ask, &preparedAsk); err != nil {
		return recordRefs{}, nil, err
	}
	copyState, ok := idx.ext.copies[ask.Bind.CopyID]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("copy %q is not registered", ask.Bind.CopyID)
	}
	if ask.CandidateR.RegistrationID != preparedAsk.CandidateR.RegistrationID {
		return recordRefs{}, nil, fmt.Errorf("the commit names the candidate %q, the preparation reserved %q",
			ask.CandidateR.RegistrationID, preparedAsk.CandidateR.RegistrationID)
	}
	if ask.Bind.NewGeneration != out.Generation {
		return recordRefs{}, nil, fmt.Errorf("the binding names generation %d, the commit installs %d", ask.Bind.NewGeneration, out.Generation)
	}
	if ask.Bind.NewV.NodeID != 0 && !idx.alive(ask.Bind.NewV.NodeID) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", ask.Bind.NewV.NodeID)
	}
	sameCopy := ask.Bind.CopyID == preparedAsk.OldC.CopyID
	switch {
	case sameCopy && (preparedAsk.Kind == "move" || preparedAsk.Kind == "migrate"):
		if copyState.Registration.RegistrationID != preparedAsk.OldR.RegistrationID {
			return recordRefs{}, nil, fmt.Errorf("copy %q is no longer at the old registration %q", ask.Bind.CopyID, preparedAsk.OldR.RegistrationID)
		}
		if out.Generation != copyState.Generation+1 {
			return recordRefs{}, nil, fmt.Errorf("the generation %d does not follow %d", out.Generation, copyState.Generation)
		}
	case !sameCopy && preparedAsk.Kind == "copy" && ask.Bind.CopyID == preparedAsk.DestCopyID:
		if copyState.Registration.RegistrationID != ask.CandidateR.RegistrationID || copyState.Generation != 1 {
			return recordRefs{}, nil, fmt.Errorf("copy %q is not registered to the candidate at generation 1", ask.Bind.CopyID)
		}
		if out.Generation != 1 {
			return recordRefs{}, nil, fmt.Errorf("a copied copy starts at generation 1, not %d", out.Generation)
		}
	default:
		return recordRefs{}, nil, fmt.Errorf("the %s relocation of copy %q cannot commit copy %q",
			preparedAsk.Kind, preparedAsk.OldC.CopyID, ask.Bind.CopyID)
	}
	switch ask.LineEffect.Kind {
	case "unchanged", "requireHead", "newReservedLine", "compareAdvance":
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown line effect %q", ask.LineEffect.Kind)
	}
	refs := recordRefs{
		Nodes:   compactNodes(ask.Bind.NewV.NodeID, ask.Bind.ExpectedAfter.AnchorNode),
		Objects: rootHash(ask.MarkerCheck.ObservationTree),
	}
	return refs, func() {
		copyState.Generation = out.Generation
		copyState.Registration = ask.CandidateR
		copyState.Line = ask.Bind.NewV.LineID
		copyState.Node = ask.Bind.NewV.NodeID
		if !sameCopy {
			copyState.Visibility = copyVisibilityOnline
		}
		if ask.Bind.Thread.ThreadID != "" {
			idx.ext.threads[threadKey(ask.Bind.Thread)] = ask.Bind.ExpectedAfter
		}
		delete(idx.ext.holders, prepared.Op)
		idx.ext.releaseRefs(prepared.Op)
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

package fileversion

import (
	"encoding/json"
	"fmt"
)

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
//
// The record is folded on what the log holds, not on the stage the caller
// states: an operation that landed is never cancelled. The release reads
// the owner from every pending record of the lane, whatever key the
// record was filed under.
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
	op := ask.OwnerRef.Op
	if err := idx.checkCancelLanded(op); err != nil {
		return recordRefs{}, nil, err
	}
	intents := idx.intentsAnswering(op)
	if ask.ExpectedStage != "" {
		state := idx.ext.switches[op]
		if _, lane := idx.ownedDirLane(op); lane != nil {
			state = lane
		}
		if state == nil {
			return recordRefs{}, nil, fmt.Errorf("the request %q is unknown", op)
		}
		if state.Stage != ask.ExpectedStage {
			return recordRefs{}, nil, fmt.Errorf("the request is in stage %q, not %q", state.Stage, ask.ExpectedStage)
		}
	}
	return recordRefs{}, func() {
		if state, ok := idx.ext.switches[op]; ok {
			state.Stage = "cancelled"
		}
		for _, intentOp := range intents {
			if state := idx.ext.dirs[intentOp]; state != nil {
				state.Stage = "cancelled"
			}
		}
		idx.ext.cancelled[op] = true
		if holder, pending := idx.ext.holders[op]; pending && holder.Kind == "switch_request" {
			idx.releaseHolder(op)
		}
		for key, holder := range idx.ext.holders {
			switch holder.Kind {
			case "restore_prepared", "dir_prepare", "dir_handoff", "dir_intent":
				if idx.holderIsChildOf(key, holder.Kind, op) {
					idx.releaseHolder(key)
				}
			}
		}
		// A recorded direction is spent with the switch it directed: the
		// direction is released when the preparation it references is a
		// preparation of the cancelled operation.
		for key, holder := range idx.ext.holders {
			if holder.Kind != "restore_direction" {
				continue
			}
			if prepared, ok := idx.directionOwner(key); ok && idx.preparedIsChildOf(prepared, op) {
				idx.releaseHolder(key)
			}
		}
		idx.addHolder(r.Op, "operation_cancel", r.Seq, recordRefs{}, "the cancellation holds no reference")
	}, nil
}

// checkCancelLanded refuses the cancellation of an operation that landed:
// a commit of its request, an adoption that answers its request, or the
// completion of a directory lane that answers it, under any record ID.
func (idx *index) checkCancelLanded(op string) error {
	if idx.committedFor(op) {
		return fmt.Errorf("the switch %q landed: %w", op, ErrInvalid)
	}
	if idx.completedFor(op) {
		return fmt.Errorf("the branch %q is complete: %w", op, ErrInvalid)
	}
	if stored, ok := idx.receipts[receiptKey{op + ":adopt", "bind"}]; ok {
		var ask BindAsk
		var request SwitchRequestAsk
		if decodeCanonicalShape(stored.ask, &ask) == nil && idx.receiptInto(op, "switch_request", &request, nil) == nil &&
			ask.Effect.Reason == BindCauseAdopt && ask.Effect.CopyID == request.Base.Copy.CopyID &&
			ask.Effect.Thread == request.Base.Thread && ask.Effect.NewV == request.Selection.TargetV {
			return fmt.Errorf("the switch %q landed: %w", op, ErrInvalid)
		}
	}
	return nil
}

// committedFor reports whether a switch commit of the request of an
// operation is on record, under any record ID.
func (idx *index) committedFor(op string) bool {
	for _, stored := range idx.receipts {
		if stored.kind != "switch_commit" {
			continue
		}
		var ask SwitchCommitAsk
		if decodeCanonicalShape(stored.ask, &ask) != nil {
			continue
		}
		if records, err := idx.readSwitchCommitRecords(ask.PreparedRef); err == nil && records.requestOp == op {
			return true
		}
	}
	return false
}

// completedFor reports whether a directory completion of a lane that
// answers the request of an operation is on record, under any record ID.
func (idx *index) completedFor(op string) bool {
	for _, stored := range idx.receipts {
		if stored.kind != "dir_complete" {
			continue
		}
		var ask DirCompleteAsk
		if decodeCanonicalShape(stored.ask, &ask) == nil && idx.intentRefAnswers(ask.IntentRef, op) {
			return true
		}
	}
	return false
}

// armedFor reports whether a preparation of the request of an operation is
// on record, under any record ID.
func (idx *index) armedFor(op string) bool {
	for key, stored := range idx.receipts {
		if stored.kind == "restore_prepared" && idx.preparedIsChildOf(key.op, op) {
			return true
		}
	}
	return false
}

// intentsAnswering lists the directory intents that answer the request of
// an operation, whatever operation ID each was filed under.
func (idx *index) intentsAnswering(op string) []string {
	var intents []string
	for key, stored := range idx.receipts {
		if stored.kind == "dir_intent" && idx.intentAnswers(key.op, op) {
			intents = append(intents, key.op)
		}
	}
	return intents
}

// ownedDirLane returns the operation ID and the stage of the directory
// lane of an operation: the lane of an intent that answers its request.
func (idx *index) ownedDirLane(op string) (string, *stageState) {
	for _, intentOp := range idx.intentsAnswering(op) {
		if state := idx.ext.dirs[intentOp]; state != nil {
			return intentOp, state
		}
	}
	return "", nil
}

// preparedIsChildOf reports whether the preparation filed under a record
// ID is a preparation of the owner operation: its source is the request of
// the owner, or the saved source that names that request.
func (idx *index) preparedIsChildOf(preparedOp, owner string) bool {
	stored, ok := idx.receipts[receiptKey{preparedOp, "restore_prepared"}]
	if !ok {
		return false
	}
	var ask RestorePreparedAsk
	if decodeCanonicalShape(stored.ask, &ask) != nil {
		return false
	}
	source, err := idx.resolveRef(ask.SourceRef)
	if err != nil {
		return false
	}
	if source.Kind == "switch_request" {
		return source.Op == owner
	}
	var saved BoundarySavedAsk
	if err := idx.receiptInto(source.Op, source.Step, &saved, nil); err != nil || saved.RequestRef == nil {
		return false
	}
	request, err := idx.resolveRef(*saved.RequestRef)
	return err == nil && request.Kind == "switch_request" && request.Op == owner
}

// intentAnswers reports whether the directory intent filed under an
// operation ID answers the switch request of the owner operation.
func (idx *index) intentAnswers(intentOp, owner string) bool {
	stored, ok := idx.receipts[receiptKey{intentOp, "dir_intent"}]
	if !ok {
		return false
	}
	var ask DirIntentAsk
	if decodeCanonicalShape(stored.ask, &ask) != nil {
		return false
	}
	request, err := idx.resolveRef(ask.SourceRef)
	return err == nil && request.Kind == "switch_request" && request.Op == owner
}

// intentRefAnswers reports whether the intent a reference names answers
// the switch request of the owner operation.
func (idx *index) intentRefAnswers(ref RecordRef, owner string) bool {
	intent, err := idx.resolveRef(ref)
	return err == nil && intent.Kind == "dir_intent" && idx.intentAnswers(intent.Op, owner)
}

// holderIsChildOf reports whether the holder at a key is a child of the
// owner operation: the kind is one the lane writes under a child key, and
// the record the holder stands for names the owner as the request it
// answers.
func (idx *index) holderIsChildOf(key, kind, owner string) bool {
	stored, ok := idx.receipts[receiptKey{key, kind}]
	if !ok {
		return false
	}
	switch kind {
	case "restore_prepared":
		return idx.preparedIsChildOf(key, owner)
	case "dir_prepare":
		var ask DirPrepareAsk
		if decodeCanonicalShape(stored.ask, &ask) != nil {
			return false
		}
		return idx.intentRefAnswers(ask.IntentRef, owner)
	case "dir_handoff":
		var ask DirHandoffAsk
		if decodeCanonicalShape(stored.ask, &ask) != nil {
			return false
		}
		return idx.intentRefAnswers(ask.IntentRef, owner)
	case "dir_intent":
		return idx.intentAnswers(key, owner)
	}
	return false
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
		if ask.BaselineI.Kind != "existing" || !idx.alive(ask.BaselineI.NodeID) {
			return recordRefs{}, nil, fmt.Errorf("a %s keeps the node of the copy, the preparation images %+v", ask.Kind, ask.BaselineI)
		}
	case "copy":
		if ask.DestCopyID == "" || ask.DestCopyID == ask.OldC.CopyID {
			return recordRefs{}, nil, fmt.Errorf("a copy registers another copy, the preparation names %q", ask.DestCopyID)
		}
		if _, registered := idx.ext.copies[ask.DestCopyID]; registered {
			return recordRefs{}, nil, fmt.Errorf("the copy %q is already registered", ask.DestCopyID)
		}
		if ask.NewT == nil || ask.NewT.ThreadID == "" || !validLineName(ask.NewLineName) {
			return recordRefs{}, nil, fmt.Errorf("a copy names no thread or no line name")
		}
		// The new thread is fresh and in the namespace the acting thread
		// owns: the original thread keeps its own expectation.
		if ask.NewT.StoreNamespace != ask.ActorT.StoreNamespace || ask.NewT.ThreadID == ask.ActorT.ThreadID {
			return recordRefs{}, nil, fmt.Errorf("the new thread %q is the acting thread or lives in another namespace", ask.NewT.ThreadID)
		}
		if err := checkThreadKeyFree(idx, threadKey(*ask.NewT), r.Op); err != nil {
			return recordRefs{}, nil, err
		}
		if idx.names[ask.NewLineName] != 0 || idx.ext.resPins[reservationLineName+"/"+ask.NewLineName] != nil {
			return recordRefs{}, nil, fmt.Errorf("the line name %q is taken or reserved", ask.NewLineName)
		}
		// The candidate baseline is a new node on that line, based on the
		// selected node; the terminal frame allocates it.
		if ask.BaselineI.Kind != "new" || ask.BaselineI.NodeID != 0 || !validRecordHash(ask.BaselineI.Tree) ||
			ask.BaselineI.Origin == nil || !idx.alive(ask.BaselineI.Origin.NodeID) {
			return recordRefs{}, nil, fmt.Errorf("a copy prepares a new baseline image, the preparation images %+v", ask.BaselineI)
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
	selected := NodeID(0)
	if ask.BaselineI.Origin != nil {
		selected = ask.BaselineI.Origin.NodeID
	}
	refs := recordRefs{
		// The selected parent of a copy's baseline stays alive until the
		// terminal frame publishes the baseline or the preparation ends.
		Nodes:        compactNodes(ask.OldV.NodeID, ask.BaselineI.NodeID, selected),
		Objects:      append(observationRoots(&ask.Observation), append(fileStateRoots(&ask.OldMarkerF), rootHash(ask.BaselineI.Tree)...)...),
		Reservations: []reservationRef{{Class: reservationTarget, ID: ask.CandidateR.CanonicalPath}},
	}
	if ask.Kind == "copy" {
		refs.Reservations = append(refs.Reservations,
			reservationRef{Class: reservationSeat, ID: ask.DestCopyID},
			reservationRef{Class: reservationThread, ID: threadKey(*ask.NewT)},
			reservationRef{Class: reservationLineName, ID: ask.NewLineName})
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
// allocates its line, its baseline node and its number here and
// publishes the new copy at generation one. The preparation of this
// relocation and the holders of its marker write are released here,
// exactly those.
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
	sameCopy := ask.Bind.CopyID == preparedAsk.OldC.CopyID
	var nodeApply func()
	switch {
	case sameCopy && (preparedAsk.Kind == "move" || preparedAsk.Kind == "migrate"):
		if copyState.Registration.RegistrationID != preparedAsk.OldR.RegistrationID {
			return recordRefs{}, nil, fmt.Errorf("copy %q is no longer at the old registration %q", ask.Bind.CopyID, preparedAsk.OldR.RegistrationID)
		}
		if out.Generation != copyState.Generation+1 {
			return recordRefs{}, nil, fmt.Errorf("the generation %d does not follow %d", out.Generation, copyState.Generation)
		}
		if ask.Bind.NewV.NodeID != 0 && !idx.alive(ask.Bind.NewV.NodeID) {
			return recordRefs{}, nil, fmt.Errorf("node %v is not alive", ask.Bind.NewV.NodeID)
		}
	case !sameCopy && preparedAsk.Kind == "copy" && ask.Bind.CopyID == preparedAsk.DestCopyID:
		if copyState.Registration.RegistrationID != ask.CandidateR.RegistrationID || copyState.Generation != 1 ||
			copyState.Visibility == copyVisibilityOnline {
			return recordRefs{}, nil, fmt.Errorf("copy %q is not registered unpublished to the candidate at generation 1", ask.Bind.CopyID)
		}
		if out.Generation != 1 || len(out.NewNodes) != 1 || len(out.NewLines) != 1 || len(out.NewCopyCodes) != 0 {
			return recordRefs{}, nil, fmt.Errorf("a copied copy commits one node and one line at generation 1, keeping the number its placeholder reserved")
		}
		if ask.Bind.NewV != (VersionRef{LineID: out.NewLines[0], NodeID: out.NewNodes[0]}) ||
			ask.LineEffect.Kind != "newReservedLine" || ask.LineEffect.Line != out.NewLines[0] || ask.LineEffect.Name != preparedAsk.NewLineName {
			return recordRefs{}, nil, fmt.Errorf("the binding and the line effect do not name the allocated line and node")
		}
		if ask.Bind.Thread != *preparedAsk.NewT {
			return recordRefs{}, nil, fmt.Errorf("the commit binds the thread %q, the preparation reserved %q", ask.Bind.Thread.ThreadID, preparedAsk.NewT.ThreadID)
		}
		if _, recorded := idx.ext.threads[threadKey(ask.Bind.Thread)]; recorded {
			return recordRefs{}, nil, fmt.Errorf("the thread %q already holds an expectation", ask.Bind.Thread.ThreadID)
		}
		// A line a pending preparation reserved is not allocated here,
		// the same rule the storage core's publication holds.
		if idx.ext.resPins[reservationLine+"/"+lineReservationID(out.NewLines[0])] != nil {
			return recordRefs{}, nil, fmt.Errorf("the line %v is reserved by a pending preparation: %w", out.NewLines[0], ErrBusy)
		}
		// The line and the baseline node come into existence with this
		// frame, from the image the preparation pinned.
		author, err := descAuthor(ByAuto)
		if err != nil {
			return recordRefs{}, nil, err
		}
		name, err := json.Marshal(preparedAsk.NewLineName)
		if err != nil {
			return recordRefs{}, nil, err
		}
		origin := *preparedAsk.BaselineI.Origin
		nodeApply, err = idx.planNode(r.Seq, nodeAsk{
			Parent: &origin.NodeID, Line: name, Origin: &originAsk{From: origin.NodeID, Paths: origin.Paths},
			Desc: describeText{By: author, Text: "copy at " + preparedAsk.CandidateR.CanonicalPath},
		}, nodeOut{ID: out.NewNodes[0], Line: out.NewLines[0], Created: out.AtUTCns, Root: preparedAsk.BaselineI.Tree})
		if err != nil {
			return recordRefs{}, nil, err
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
		if nodeApply != nil {
			nodeApply()
		}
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
		idx.releaseHolder(prepared.Op)
		for _, purpose := range []string{writePurposeIntent, writePurposeReceipt} {
			idx.releaseHolder(writeOpID(OperationID(prepared.Op), purpose, 1))
		}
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

package fileversion

import "fmt"

// The branch lane holds the change that moves a copy to another directory:
// the intent, the handoff, the preparation of the place, the confirmation of
// its identity and the completion that publishes the new copy.

// branchRecordPlanners maps the kinds of the branch lane to their
// validation.
var branchRecordPlanners = map[string]operationPlanner{
	"dir_intent":   planOperation((*index).planDirIntent),
	"dir_handoff":  planOperation((*index).planDirHandoff),
	"dir_prepare":  planOperation((*index).planDirPrepare),
	"dir_identity": planOperation((*index).planDirIdentity),
	"dir_complete": planOperation((*index).planDirComplete),
}

// planDirIntent reserves the number, the line name, the thread key and the
// target place of a new copy. It touches no target file.
func (idx *index) planDirIntent(r record, ask *DirIntentAsk, out *DirIntentOut) (recordRefs, func(), error) {
	source, err := idx.resolveRef(ask.SourceRef)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if source.Kind != "switch_request" {
		return recordRefs{}, nil, fmt.Errorf("the intent owner is a %s record", source.Kind)
	}
	if err := idx.checkOwnerRecordLive(source); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.Registration.RegistrationID == "" {
		return recordRefs{}, nil, fmt.Errorf("the intent names no registration")
	}
	if !idx.alive(ask.P) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", ask.P)
	}
	if ask.TargetV.NodeID != 0 && !idx.alive(ask.TargetV.NodeID) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", ask.TargetV.NodeID)
	}
	if out.IntentID == "" {
		return recordRefs{}, nil, fmt.Errorf("the intent has no ID")
	}
	if len(out.NewCopyCodes) == 1 && out.CopyCode != out.NewCopyCodes[0] {
		return recordRefs{}, nil, fmt.Errorf("the copy code %d is not the assigned one", out.CopyCode)
	}
	if ask.NewT.ThreadID == "" {
		return recordRefs{}, nil, fmt.Errorf("the intent names no thread")
	}
	// The thread key is the pair of the store namespace and the thread
	// identifier: the same identifier in two namespaces is two keys.
	refs := recordRefs{
		Nodes: compactNodes(ask.P, ask.TargetV.NodeID),
		Reservations: []reservationRef{
			{Class: reservationTarget, ID: ask.Destination.CanonicalPath},
			{Class: reservationThread, ID: threadKey(ask.NewT)},
			{Class: reservationSeat, ID: ask.NewCopyID},
		},
	}
	return refs, func() {
		idx.ext.dirs[r.Op] = &stageState{Stage: "intent"}
		if len(out.NewCopyCodes) == 1 {
			idx.ext.nextCopyCode++
		}
		idx.addHolder(r.Op, "dir_intent", r.Seq, refs, "the intent holds its reservations")
	}, nil
}

// planDirHandoff marks the copy ready for the second phase. The source
// binding stays as it is.
func (idx *index) planDirHandoff(r record, ask *DirHandoffAsk, _ *DirHandoffOut) (recordRefs, func(), error) {
	intent, err := idx.resolveRef(ask.IntentRef)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if intent.Kind != "dir_intent" {
		return recordRefs{}, nil, fmt.Errorf("the handoff owner is a %s record", intent.Kind)
	}
	if err := idx.checkOwnerRecordLive(intent); err != nil {
		return recordRefs{}, nil, err
	}
	if err := idx.checkSourceFinished(intent); err != nil {
		return recordRefs{}, nil, err
	}
	return recordRefs{}, func() {
		idx.ext.dirs[intent.Op] = &stageState{Stage: "handoff"}
		idx.addHolder(r.Op, "dir_handoff", r.Seq, recordRefs{}, "the handoff holds no reference")
	}, nil
}

// checkSourceFinished refuses a handoff whose source is not finished.
//
// A source that met a start conflict and chose a new directory waits for the
// record that says its files are finished: the decision waits for the
// directory and the directory waits for the source. The record breaks the
// cycle, and the logical freeze of the duty stays until the directory is
// complete or the decision is revoked.
func (idx *index) checkSourceFinished(intent recordInfo) error {
	found, ok := idx.receipts[receiptKey{intent.Op, intent.Step}]
	if !ok {
		return fmt.Errorf("the intent %q is not in the log", intent.Op)
	}
	var ask DirIntentAsk
	if err := decodeCanonicalShape(found.ask, &ask); err != nil {
		return fmt.Errorf("the intent %q is not readable: %w", intent.Op, err)
	}
	if ask.ConflictRef == nil || ask.Obligation == nil {
		return nil
	}
	obligation, ok := idx.ext.obligations[string(*ask.Obligation)]
	if !ok {
		return fmt.Errorf("the duty %q of the intent is not open", *ask.Obligation)
	}
	if obligation.Finished || obligation.SourceDone {
		return nil
	}
	return fmt.Errorf("the source of the directory is not finished: the duty %q waits for the record that says its files are finished",
		*ask.Obligation)
}

// planDirPrepare reserves the place of the new copy. The physical identity
// of the place is still empty.
func (idx *index) planDirPrepare(r record, ask *DirPrepareAsk, _ *DirPrepareOut) (recordRefs, func(), error) {
	intent, err := idx.resolveRef(ask.IntentRef)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if intent.Kind != "dir_intent" {
		return recordRefs{}, nil, fmt.Errorf("the preparation owner is a %s record", intent.Kind)
	}
	if err := idx.checkOwnerRecordLive(intent); err != nil {
		return recordRefs{}, nil, err
	}
	handoff, err := idx.resolveRef(ask.HandoffRef)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if handoff.Kind != "dir_handoff" {
		return recordRefs{}, nil, fmt.Errorf("the preparation follows a %s record", handoff.Kind)
	}
	if err := boundedList("the reservations of the preparation", len(ask.ReservationIDs)); err != nil {
		return recordRefs{}, nil, err
	}
	if err := idx.checkSeal(ask.Seal); err != nil {
		return recordRefs{}, nil, err
	}
	refs := recordRefs{
		Reservations: []reservationRef{
			{Class: reservationTarget, ID: ask.Destination.CanonicalPath},
		},
	}
	for _, id := range ask.ReservationIDs {
		refs.Reservations = append(refs.Reservations, reservationRef{Class: reservationStage, ID: id})
	}
	return refs, func() {
		idx.ext.dirs[intent.Op] = &stageState{Stage: "prepared"}
		idx.addHolder(r.Op, "dir_prepare", r.Seq, refs, "the preparation holds its place")
	}, nil
}

// planDirIdentity confirms the identity of one component of the new place.
func (idx *index) planDirIdentity(r record, ask *DirIdentityAsk, _ *DirIdentityOut) (recordRefs, func(), error) {
	prepare, err := idx.resolveRef(ask.PrepareRef)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if prepare.Kind != "dir_prepare" {
		return recordRefs{}, nil, fmt.Errorf("the identity owner is a %s record", prepare.Kind)
	}
	if err := idx.checkOwnerRecordLive(prepare); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.CanonicalPath == "" || ask.FsID == "" {
		return recordRefs{}, nil, fmt.Errorf("the confirmed component has no identity")
	}
	refs := recordRefs{
		Reservations: []reservationRef{
			{Class: reservationTarget, ID: ask.CanonicalPath},
		},
	}
	return refs, func() {
		idx.addHolder(r.Op, "dir_identity", r.Seq, refs, "the confirmed component holds its place")
	}, nil
}

// planDirComplete publishes the new copy in one frame: the new line points
// at the pinned node, the copy becomes public, the new thread binding is
// installed, the intent ends and, when the intent answers a conflict
// decision, that decision completes.
//
// A directory decision completes with its directory: the conflict the
// intent named has to still hold exactly the decision the consent
// approved. Its completion closes the conflict, releases the decision and
// the finished source it waited for, and finishes the duty of a cancelled
// run whose files were finished while this decision waited.
func (idx *index) planDirComplete(r record, ask *DirCompleteAsk, out *DirCompleteOut) (recordRefs, func(), error) {
	intent, err := idx.resolveRef(ask.IntentRef)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if intent.Kind != "dir_intent" {
		return recordRefs{}, nil, fmt.Errorf("the completion owner is a %s record", intent.Kind)
	}
	if err := idx.checkOwnerRecordLive(intent); err != nil {
		return recordRefs{}, nil, err
	}
	prepare, err := idx.resolveRef(ask.PrepareRef)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if prepare.Kind != "dir_prepare" {
		return recordRefs{}, nil, fmt.Errorf("the completion follows a %s record", prepare.Kind)
	}
	if !idx.alive(ask.PinnedNode) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", ask.PinnedNode)
	}
	if idx.lines[ask.NewLineID].ID == 0 {
		return recordRefs{}, nil, fmt.Errorf("line %v does not exist", ask.NewLineID)
	}
	// The publication lands the reserved node as the head of its own
	// line, binds the new copy at generation one on the registration of
	// the destination, and installs the expectation of the new thread in
	// this one frame: a reader sees the thread exactly when the copy is
	// public, and a line that moved past the pinned node is refused.
	if idx.lines[ask.NewLineID].Head != ask.PinnedNode {
		return recordRefs{}, nil, fmt.Errorf("the head of the line %v is %v, not the pinned node %v",
			ask.NewLineID, idx.lines[ask.NewLineID].Head, ask.PinnedNode)
	}
	named, err := directoryIntentOf(idx, intent)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if ask.Bind.CopyID != named.NewCopyID || ask.NewT != named.NewT || ask.Bind.Thread != named.NewT {
		return recordRefs{}, nil, fmt.Errorf("the binding names another copy or thread than the intent %q reserved", intent.Op)
	}
	if ask.Bind.NewGeneration != 1 || ask.Bind.NewR != ask.FinalR ||
		ask.Bind.NewV != (VersionRef{LineID: ask.NewLineID, NodeID: ask.PinnedNode}) ||
		ask.Bind.ExpectedAfter != (Expectation{
			CopyID: ask.Bind.CopyID, ExpectedLine: ask.NewLineID, ExpectedGeneration: 1, AnchorNode: ask.PinnedNode,
		}) || out.Line != ask.NewLineID {
		return recordRefs{}, nil, fmt.Errorf("the binding does not land the line, the node, the generation and the expectation of the completion")
	}
	if err := idx.checkDirectoryDecision(ask, intent, named); err != nil {
		return recordRefs{}, nil, err
	}
	if err := idx.checkDirectoryReservations(ask, intent, named); err != nil {
		return recordRefs{}, nil, err
	}
	copyState, ok := idx.ext.copies[ask.Bind.CopyID]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("copy %q is not registered", ask.Bind.CopyID)
	}
	if len(out.NewCopyCodes) == 1 && out.CopyCode != out.NewCopyCodes[0] {
		return recordRefs{}, nil, fmt.Errorf("the copy code %d is not the assigned one", out.CopyCode)
	}
	var finished *decisionClosure
	if ask.Bind.DecisionFinish != nil {
		if named.ConflictRef == nil || named.Obligation == nil {
			return recordRefs{}, nil, fmt.Errorf("the intent %q answers no conflict decision", intent.Op)
		}
		if named.Consent.DecisionID != ask.Bind.DecisionFinish.DecisionID {
			return recordRefs{}, nil, fmt.Errorf("the consent of the intent approved the decision %q, the completion finishes %q",
				named.Consent.DecisionID, ask.Bind.DecisionFinish.DecisionID)
		}
		finished, err = idx.checkDecisionClosure(*named.Obligation, ask.Bind.DecisionFinish)
		if err != nil {
			return recordRefs{}, nil, err
		}
	}
	// The frame closes the duty of the source when its files are finished
	// and its run exited: a frozen duty closes only with the completion of
	// its redirect, and the frame completes the redirect in the same
	// write. The holder that closes is the holder of the duty: the
	// authority of the frame is the decision the intent answers.
	var completes *redirectFreezeRecord
	if finished != nil {
		if duty := idx.ext.obligations[finished.obligation]; duty != nil && duty.SourceDone && duty.Exited && !duty.Finished {
			freeze, _, err := idx.checkRedirectCompletionOf(ObligationID(finished.obligation), duty.Owner, ask.RedirectComplete, duty)
			if err != nil {
				return recordRefs{}, nil, err
			}
			completes = freeze
		}
	}
	refs := recordRefs{
		Nodes: compactNodes(ask.PinnedNode, ask.Bind.NewV.NodeID),
		Reservations: []reservationRef{
			{Class: reservationThread, ID: threadKey(ask.NewT)},
			{Class: reservationSeat, ID: ask.Bind.CopyID},
		},
	}
	return refs, func() {
		idx.ext.threads[threadKey(ask.NewT)] = ask.Bind.ExpectedAfter
		if state := idx.ext.dirs[intent.Op]; state != nil {
			state.Stage = "complete"
		}
		copyState.Visibility = copyVisibilityOnline
		copyState.Registration = ask.FinalR
		copyState.Line = out.Line
		copyState.Node = ask.PinnedNode
		copyState.Code = out.CopyCode
		if len(out.NewCopyCodes) == 1 {
			idx.ext.nextCopyCode++
		}
		idx.releaseHolderOps("dir_complete", intent.Op)
		if finished != nil {
			idx.close(finished)
			idx.releaseHolder(intent.Op+":source-finished", "source_finished_directory_pending")
			if duty := idx.ext.obligations[finished.obligation]; duty != nil && duty.SourceDone && duty.Exited && !duty.Finished {
				duty.Finished = true
				if completes != nil {
					idx.completeRedirect(*completes)
				}
			}
		}
		idx.addHolder(r.Op, "dir_complete", r.Seq, refs, "the new copy holds its node")
	}, nil
}

// directoryIntentOf reads the ask of the intent a completion finishes.
func directoryIntentOf(idx *index, intent recordInfo) (DirIntentAsk, error) {
	var named DirIntentAsk
	stored, ok := idx.receipts[receiptKey{intent.Op, intent.Step}]
	if !ok {
		return named, fmt.Errorf("the intent %q is not in the log", intent.Op)
	}
	if err := decodeCanonicalShape(stored.ask, &named); err != nil {
		return named, fmt.Errorf("the intent %q is not readable: %w", intent.Op, err)
	}
	return named, nil
}

// checkDirectoryDecision checks the conflict decision a completion
// finishes against the intent it answers. An intent that answers a start
// conflict finishes exactly the decision its consent approved, and that
// decision is still the one the conflict holds; an intent without a
// conflict finishes none.
func (idx *index) checkDirectoryDecision(ask *DirCompleteAsk, intent recordInfo, named DirIntentAsk) error {
	if named.ConflictRef == nil || named.Obligation == nil {
		if ask.Bind.DecisionFinish != nil {
			return fmt.Errorf("the intent %q answers no conflict and the completion finishes a decision", intent.Op)
		}
		return nil
	}
	finish := ask.Bind.DecisionFinish
	if finish == nil {
		return fmt.Errorf("the intent %q answers a conflict and the completion finishes no decision", intent.Op)
	}
	conflict, err := idx.resolveRef(*named.ConflictRef)
	if err != nil {
		return fmt.Errorf("the conflict of the intent %q does not resolve: %w", intent.Op, err)
	}
	if conflict.Kind != "head_conflict" {
		return fmt.Errorf("the conflict reference of the intent %q is a %s record", intent.Op, conflict.Kind)
	}
	var recorded HeadConflictAsk
	if err := idx.receiptInto(conflict.Op, conflict.Step, &recorded, nil); err != nil {
		return err
	}
	state, ok := idx.ext.conflicts[recorded.ConflictID]
	if !ok {
		return fmt.Errorf("the conflict %q of the intent %q is not recorded", recorded.ConflictID, intent.Op)
	}
	if finish.Obligation != *named.Obligation || finish.ConflictID != recorded.ConflictID ||
		state.Obligation != *named.Obligation {
		return fmt.Errorf("the completion finishes another duty or conflict than the one the intent %q answers", intent.Op)
	}
	if state.Decision == "" || state.Decision != named.Consent.DecisionID || finish.DecisionID != state.Decision {
		return fmt.Errorf("the conflict %q holds the decision %q, the consent of the intent %q approved %q and the completion finishes %q",
			recorded.ConflictID, state.Decision, intent.Op, named.Consent.DecisionID, finish.DecisionID)
	}
	return nil
}

// checkDirectoryReservations checks at the completion that the intent
// still holds what it reserved and that nothing it depends on moved.
//
// The target place, the copy and the thread key are held by this intent
// alone; the thread key is still unbound, so a bind that took it after
// the intent is refused instead of being overwritten; the source copy is
// at the generation and the registration the intent named, so a switch
// or a relocation of the source between the preparation and this record
// invalidates the intent; and the line the completion binds carries the
// name the intent reserved.
func (idx *index) checkDirectoryReservations(ask *DirCompleteAsk, intent recordInfo, named DirIntentAsk) error {
	for _, held := range []string{
		reservationSeat + "/" + named.NewCopyID,
		reservationTarget + "/" + named.Destination.CanonicalPath,
		reservationThread + "/" + threadKey(named.NewT),
	} {
		if !idx.ext.resPins[held][holderKey{Op: intent.Op, Kind: "dir_intent"}] {
			return fmt.Errorf("the intent %q no longer holds its reservation %s", intent.Op, held)
		}
	}
	if _, bound := idx.ext.threads[threadKey(named.NewT)]; bound {
		return fmt.Errorf("the thread %q/%q was bound after the intent %q reserved it",
			named.NewT.StoreNamespace, named.NewT.ThreadID, intent.Op)
	}
	source, ok := idx.ext.copies[named.Copy.CopyID]
	if !ok {
		return fmt.Errorf("the source copy %q of the intent %q is not registered", named.Copy.CopyID, intent.Op)
	}
	if source.Generation != named.Copy.Generation {
		return fmt.Errorf("the source copy %q is at generation %d, the intent %q named %d",
			named.Copy.CopyID, source.Generation, intent.Op, named.Copy.Generation)
	}
	if source.Registration != named.Registration {
		return fmt.Errorf("the source copy %q belongs to another root than the intent %q named",
			named.Copy.CopyID, intent.Op)
	}
	if line := idx.lines[ask.NewLineID]; line.Name != named.NewLineName {
		return fmt.Errorf("the line %v carries the name %q, the intent %q reserved %q",
			ask.NewLineID, line.Name, intent.Op, named.NewLineName)
	}
	return nil
}

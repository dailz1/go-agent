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
	refs := recordRefs{
		Nodes: compactNodes(ask.P, ask.TargetV.NodeID),
		Reservations: []reservationRef{
			{Class: reservationTarget, ID: ask.Destination.CanonicalPath},
			{Class: reservationThread, ID: ask.NewT.ThreadID},
			{Class: reservationSeat, ID: ask.NewCopyID},
		},
	}
	return refs, func() {
		idx.ext.dirs[out.IntentID] = &stageState{Stage: "intent"}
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
	copyState, ok := idx.ext.copies[ask.Bind.CopyID]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("copy %q is not registered", ask.Bind.CopyID)
	}
	if len(out.NewCopyCodes) == 1 && out.CopyCode != out.NewCopyCodes[0] {
		return recordRefs{}, nil, fmt.Errorf("the copy code %d is not the assigned one", out.CopyCode)
	}
	var finished *decisionClosure
	if ask.Bind.DecisionFinish != nil {
		stored, ok := idx.receipts[receiptKey{intent.Op, intent.Step}]
		if !ok {
			return recordRefs{}, nil, fmt.Errorf("the intent %q is not in the log", intent.Op)
		}
		var named DirIntentAsk
		if err := decodeCanonicalShape(stored.ask, &named); err != nil {
			return recordRefs{}, nil, fmt.Errorf("the intent %q is not readable: %w", intent.Op, err)
		}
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
	refs := recordRefs{
		Nodes: compactNodes(ask.PinnedNode, ask.Bind.NewV.NodeID),
		Reservations: []reservationRef{
			{Class: reservationThread, ID: ask.NewT.ThreadID},
			{Class: reservationSeat, ID: ask.Bind.CopyID},
		},
	}
	return refs, func() {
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
			idx.releaseHolder(intent.Op + ":source-finished")
			if duty := idx.ext.obligations[finished.obligation]; duty != nil && duty.SourceDone && duty.Exited && !duty.Finished {
				duty.Finished = true
			}
		}
		idx.addHolder(r.Op, "dir_complete", r.Seq, refs, "the new copy holds its node")
	}, nil
}

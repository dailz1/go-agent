package fileversion

import "fmt"

// The capture lane holds the run obligation, the scans that open it, the
// preparation that admits a tool call and the plans that let a staged
// operation write back.

// captureRecordPlanners maps the kinds of the capture lane to their
// validation.
var captureRecordPlanners = map[string]operationPlanner{
	"obligation_open":                   planOperation((*index).planObligationOpen),
	"obligation_claim":                  planOperation((*index).planObligationClaim),
	"scan_result":                       planOperation((*index).planScanResult),
	"head_conflict":                     planOperation((*index).planHeadConflict),
	"conflict_decision":                 planOperation((*index).planConflictDecision),
	"source_finished_directory_pending": planOperation((*index).planSourceFinishedDirectoryPending),
	"prepared":                          planOperation((*index).planPrepared),
	"write_plan":                        planOperation((*index).planWritePlan),
}

// planObligationOpen opens a managed obligation on a registered copy. The
// admitted node and the seat stay pinned until the obligation finishes.
func (idx *index) planObligationOpen(r record, ask *ObligationOpenAsk, out *ObligationOpenOut) (recordRefs, func(), error) {
	if err := idx.requireKind("bind"); err != nil {
		return recordRefs{}, nil, err
	}
	copyState, ok := idx.ext.copies[ask.Copy.CopyID]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("copy %q is not registered", ask.Copy.CopyID)
	}
	if _, exists := idx.ext.obligations[string(ask.Obligation)]; exists {
		return recordRefs{}, nil, fmt.Errorf("obligation %q is already open", ask.Obligation)
	}
	if ask.PrepareOp == ask.SaveOp {
		return recordRefs{}, nil, fmt.Errorf("the prepare and the save share one operation")
	}
	if ask.Version.NodeID != 0 && !idx.alive(ask.Version.NodeID) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", ask.Version.NodeID)
	}
	if out.Node != 0 && !idx.alive(out.Node) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", out.Node)
	}
	if len(out.NewRunNos) == 1 && out.HostRunNo != out.NewRunNos[0] {
		return recordRefs{}, nil, fmt.Errorf("the run number %d is not the assigned one", out.HostRunNo)
	}
	refs := recordRefs{
		Nodes: compactNodes(ask.Version.NodeID, out.Node),
		Reservations: []reservationRef{
			{Class: reservationSeat, ID: ask.Copy.CopyID},
		},
	}
	return refs, func() {
		idx.ext.obligations[string(ask.Obligation)] = &obligationState{
			Op:         r.Op,
			Obligation: ask.Obligation,
			Copy:       ask.Copy,
			Owner:      ask.Owner,
			Thread:     ask.Thread,
			Version:    ask.Version,
			Mode:       ask.Mode,
			SaveOp:     ask.SaveOp,
			PrepareOp:  ask.PrepareOp,
			RunNo:      out.HostRunNo,
			Dirty:      make(map[uint64]bool),
		}
		if len(out.NewRunNos) == 1 {
			idx.ext.nextRunNo++
		}
		idx.addHolder(r.Op, "obligation_open", r.Seq, refs, "the obligation holds the admitted node")
		_ = copyState
	}, nil
}

// planObligationClaim hands the completion authority of an obligation to the
// successor that owns the same physical seat. It neither adds nor releases
// a reference.
func (idx *index) planObligationClaim(_ record, ask *ObligationClaimAsk, _ *ObligationClaimOut) (recordRefs, func(), error) {
	obligation, ok := idx.ext.obligations[string(ask.Obligation)]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("obligation %q is not open", ask.Obligation)
	}
	if obligation.Copy.CopyID != ask.Copy.CopyID {
		return recordRefs{}, nil, fmt.Errorf("the obligation belongs to another copy")
	}
	if ask.NewOwner.ClaimEpoch != ask.PreviousOwner.ClaimEpoch+1 {
		return recordRefs{}, nil, fmt.Errorf("the claim epoch %d does not follow %d",
			ask.NewOwner.ClaimEpoch, ask.PreviousOwner.ClaimEpoch)
	}
	return recordRefs{}, func() { obligation.Owner = ask.NewOwner }, nil
}

// planScanResult folds the result of a scan. An opening scan needs an
// established run; a failed scan commits no image.
func (idx *index) planScanResult(r record, ask *ScanResultAsk, out *ScanResultOut) (recordRefs, func(), error) {
	if ask.Obligation != nil {
		obligation, ok := idx.ext.obligations[string(*ask.Obligation)]
		if !ok {
			return recordRefs{}, nil, fmt.Errorf("obligation %q is not open", *ask.Obligation)
		}
		if (ask.Phase == "opening" || ask.Phase == "roundEnd") && !obligation.Established {
			return recordRefs{}, nil, fmt.Errorf("the %s scan has no established run", ask.Phase)
		}
	}
	switch ask.Phase {
	case "opening", "openingHeld", "roundEnd", "manual", "refusedPre":
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown scan phase %q", ask.Phase)
	}
	switch ask.Status {
	case "ok", "error":
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown scan status %q", ask.Status)
	}
	if ask.Status == "ok" {
		if ask.Image == nil {
			return recordRefs{}, nil, fmt.Errorf("a successful scan carries no image")
		}
		if out.Node != 0 && !idx.alive(out.Node) {
			return recordRefs{}, nil, fmt.Errorf("node %v is not alive", out.Node)
		}
	} else if out.Node != 0 {
		return recordRefs{}, nil, fmt.Errorf("a failed scan commits no node")
	}
	refs := recordRefs{
		Nodes:   compactNodes(out.Node, ask.ExpectedHead),
		Objects: append(nodeImageRoots(ask.Image), observationRoots(ask.Observation)...),
	}
	return refs, func() {
		if ask.Status == "error" {
			return
		}
		idx.addHolder(r.Op, "scan_result", r.Seq, refs, "the scan result holds its image")
	}, nil
}

// planHeadConflict closes the ordinary admission and installs the conflict
// barrier result. The original node and the observed head stay pinned.
func (idx *index) planHeadConflict(r record, ask *HeadConflictAsk, _ *HeadConflictOut) (recordRefs, func(), error) {
	obligation, ok := idx.ext.obligations[string(ask.Obligation)]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("obligation %q is not open", ask.Obligation)
	}
	if !obligation.Established {
		return recordRefs{}, nil, fmt.Errorf("the conflict follows no established run")
	}
	if _, exists := idx.ext.conflicts[ask.ConflictID]; exists {
		return recordRefs{}, nil, fmt.Errorf("conflict %q is already recorded", ask.ConflictID)
	}
	if ask.ObservedHead == ask.OriginalV.NodeID {
		return recordRefs{}, nil, fmt.Errorf("the observed head is the original one")
	}
	refs := recordRefs{
		Nodes:   compactNodes(ask.OriginalV.NodeID, ask.ObservedHead),
		Objects: append(nodeImageRoots(ask.RetainedImage), observationRoots(ask.Observation)...),
	}
	return refs, func() {
		idx.ext.conflicts[ask.ConflictID] = &conflictState{
			ID:         ask.ConflictID,
			Obligation: ask.Obligation,
			Target:     ask.OriginalV.NodeID,
			Copy:       ask.Copy,
			Original:   ask.OriginalV,
			Observed:   ask.ObservedHead,
		}
		idx.addHolder(r.Op, "head_conflict", r.Seq, refs, "the conflict holds both heads")
	}, nil
}

// planConflictDecision records the decision the seat owner made. The
// decision is recorded before the action it allows.
//
// The decision restates the copy and the observed head of its conflict, and
// a second decision on one conflict names the decision it supersedes: a
// changed selection is an explicit replacement, never a silent retarget.
func (idx *index) planConflictDecision(r record, ask *ConflictDecisionAsk, _ *ConflictDecisionOut) (recordRefs, func(), error) {
	conflict, ok := idx.ext.conflicts[ask.ConflictID]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("conflict %q is not recorded", ask.ConflictID)
	}
	switch ask.Choice {
	case "adoptObserved", "returnOriginal", "newDirectory":
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown conflict choice %q", ask.Choice)
	}
	if ask.DecisionID == "" {
		return recordRefs{}, nil, fmt.Errorf("the decision ID %q is empty", ask.DecisionID)
	}
	// A decision identifier is immutable: an identifier the conflict
	// recorded before, superseded or not, is never recorded again.
	if _, used := conflictDecisionRef(idx, ask.ConflictID, ask.DecisionID); used {
		return recordRefs{}, nil, fmt.Errorf("the decision ID %q is already used on the conflict", ask.DecisionID)
	}
	obligation := idx.ext.obligations[string(ask.Obligation)]
	if obligation == nil {
		return recordRefs{}, nil, fmt.Errorf("obligation %q is not open", ask.Obligation)
	}
	if conflict.Obligation != ask.Obligation {
		return recordRefs{}, nil, fmt.Errorf("the decision belongs to the duty %q, not %q", conflict.Obligation, ask.Obligation)
	}
	if ask.Extension.Holder.HolderID != obligation.Owner.HolderID {
		return recordRefs{}, nil, fmt.Errorf("the decision comes from another holder")
	}
	if ask.Copy != conflict.Copy {
		return recordRefs{}, nil, fmt.Errorf("the conflict is on the copy %q at generation %d, the decision names %q at generation %d",
			conflict.Copy.CopyID, conflict.Copy.Generation, ask.Copy.CopyID, ask.Copy.Generation)
	}
	if ask.ObservedHead != conflict.Observed {
		return recordRefs{}, nil, fmt.Errorf("the conflict observed the head %v, the decision names %v", conflict.Observed, ask.ObservedHead)
	}
	if conflict.Decision != "" && ask.SupersedesDecisionID != conflict.Decision {
		return recordRefs{}, nil, fmt.Errorf("the conflict holds the decision %q; the decision %q supersedes %q and not that one",
			conflict.Decision, ask.DecisionID, ask.SupersedesDecisionID)
	}
	if !idx.alive(ask.TargetV.NodeID) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", ask.TargetV.NodeID)
	}
	refs := recordRefs{Nodes: compactNodes(ask.TargetV.NodeID)}
	return refs, func() {
		conflict.Decision = ask.DecisionID
		conflict.Target = ask.TargetV.NodeID
		idx.addHolder(r.Op, "conflict_decision", r.Seq, refs, "the decision holds its target")
	}, nil
}

// planPrepared admits one tool call. It saves the pre-image and the link
// between the input and the future node, and it advances no public line.
func (idx *index) planPrepared(r record, ask *PreparedAsk, out *PreparedOut) (recordRefs, func(), error) {
	obligation, ok := idx.ext.obligations[string(ask.Obligation)]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("obligation %q is not open", ask.Obligation)
	}
	if obligation.Copy.CopyID != ask.Copy.CopyID {
		return recordRefs{}, nil, fmt.Errorf("the preparation belongs to another copy")
	}
	if ask.SourceV.NodeID != ask.Head {
		return recordRefs{}, nil, fmt.Errorf("the head %v is not the source node %v", ask.Head, ask.SourceV.NodeID)
	}
	if !idx.alive(ask.Head) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", ask.Head)
	}
	if ask.PreImage.NodeID != 0 && !idx.alive(ask.PreImage.NodeID) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", ask.PreImage.NodeID)
	}
	if err := boundedList("the reservations of the preparation", len(ask.ReservationIDs)); err != nil {
		return recordRefs{}, nil, err
	}
	if out.SpareLine == 0 {
		return recordRefs{}, nil, fmt.Errorf("the preparation reserves no spare line")
	}
	if out.Node != 0 && !idx.alive(out.Node) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", out.Node)
	}
	refs := recordRefs{
		Nodes:   compactNodes(ask.Head, ask.PreImage.NodeID, ask.SourceV.NodeID, out.Node, valueNode(ask.LastPairedProgramNode)),
		Objects: append(nodeImageRoots(&ask.PreImage), observationRoots(&ask.PreObservation)...),
		Reservations: []reservationRef{
			{Class: reservationSeat, ID: ask.Copy.CopyID},
		},
	}
	for _, id := range ask.ReservationIDs {
		refs.Reservations = append(refs.Reservations, reservationRef{Class: reservationStage, ID: id})
	}
	return refs, func() {
		idx.addHolder(r.Op, "prepared", r.Seq, refs, "the preparation holds its endpoints")
	}, nil
}

// planWritePlan opens the write service to the rows of a sealed stage. The
// sealed stage stays reserved until the operation settles.
func (idx *index) planWritePlan(r record, ask *WritePlanAsk, _ *WritePlanOut) (recordRefs, func(), error) {
	if err := idx.requireOp(string(ask.CaptureOp), "prepared"); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.StageSealID == "" {
		return recordRefs{}, nil, fmt.Errorf("the staged plan has no seal")
	}
	refs := recordRefs{
		Objects:      append(rootHash(ask.CandidateTree), rootHash(ask.BlockerTree)...),
		Reservations: []reservationRef{{Class: reservationStage, ID: ask.StageSealID}},
	}
	return refs, func() {
		idx.addHolder(r.Op, "write_plan", r.Seq, refs, "the staged plan holds its seal")
	}, nil
}

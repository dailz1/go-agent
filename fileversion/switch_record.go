package fileversion

import "fmt"

// The switch lane holds the request that starts a switch, the preparation
// that seals it, the observations of the site and the commit that lands it.

// switchRecordPlanners maps the kinds of the switch lane to their
// validation.
var switchRecordPlanners = map[string]operationPlanner{
	"switch_request":    planOperation((*index).planSwitchRequest),
	"restore_prepared":  planOperation((*index).planRestorePrepared),
	"restore_observed":  planOperation((*index).planRestoreObserved),
	"restore_direction": planOperation((*index).planRestoreDirection),
	"switch_commit":     planOperation((*index).planSwitchCommit),
}

// planSwitchRequest opens an immutable request. It grants no write right and
// pins the source anchor and the selected node.
func (idx *index) planSwitchRequest(r record, ask *SwitchRequestAsk, out *SwitchRequestOut) (recordRefs, func(), error) {
	if err := idx.requireKind("bind"); err != nil {
		return recordRefs{}, nil, err
	}
	if _, ok := idx.ext.copies[ask.Base.Copy.CopyID]; !ok {
		return recordRefs{}, nil, fmt.Errorf("copy %q is not registered", ask.Base.Copy.CopyID)
	}
	switch ask.Selection.Action {
	case "whole", "singleFile", "directory":
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown selection action %q", ask.Selection.Action)
	}
	switch ask.Selection.Route {
	case "lineHead", "history", "newLine", "appendSource":
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown route %q", ask.Selection.Route)
	}
	if out.RequestID == "" {
		return recordRefs{}, nil, fmt.Errorf("the request has no ID")
	}
	if _, exists := idx.ext.switches[out.RequestID]; exists {
		return recordRefs{}, nil, fmt.Errorf("request %q already exists", out.RequestID)
	}
	refs := recordRefs{
		Nodes: compactNodes(ask.Base.Version.NodeID, ask.Selection.TargetV.NodeID),
	}
	return refs, func() {
		idx.ext.switches[out.RequestID] = &stageState{Stage: "requested"}
		idx.addHolder(r.Op, "switch_request", r.Seq, refs, "the request holds its anchors")
	}, nil
}

// planRestorePrepared seals a switch after every precondition passed. The
// copy stays bound to the save source until the commit lands.
func (idx *index) planRestorePrepared(r record, ask *RestorePreparedAsk, out *RestorePreparedOut) (recordRefs, func(), error) {
	if _, err := idx.resolveRef(ask.SourceRef); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.NewG != ask.OldG+1 {
		return recordRefs{}, nil, fmt.Errorf("the generation %d does not follow %d", ask.NewG, ask.OldG)
	}
	if !idx.alive(ask.P) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", ask.P)
	}
	if ask.TargetV.NodeID != 0 && !idx.alive(ask.TargetV.NodeID) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", ask.TargetV.NodeID)
	}
	if err := boundedList("the reservations of the preparation", len(ask.ReservationIDs)); err != nil {
		return recordRefs{}, nil, err
	}
	if out.SpareLine == 0 || out.NewLine == 0 || out.NewLine != out.SpareLine+1 {
		return recordRefs{}, nil, fmt.Errorf("the reserved lines %v and %v do not follow each other", out.SpareLine, out.NewLine)
	}
	if err := idx.checkSeal(ask.Seal); err != nil {
		return recordRefs{}, nil, err
	}
	refs := recordRefs{
		Nodes:   compactNodes(ask.P, ask.TargetV.NodeID),
		Objects: rootHash(ask.SiteBeforeTree),
		Reservations: []reservationRef{
			{Class: reservationSeat, ID: ask.SourceC.CopyID},
		},
	}
	for _, id := range ask.ReservationIDs {
		refs.Reservations = append(refs.Reservations, reservationRef{Class: reservationStage, ID: id})
	}
	// The reserved line IDs are held like every other reservation: while the
	// preparation is pending, no ordinary allocator hands them to another
	// line, and the approved new line name is a duplicate for every other
	// line. The hold ends with the holder, at the commit or the cancel.
	refs.Reservations = append(refs.Reservations,
		reservationRef{Class: reservationLine, ID: lineReservationID(out.SpareLine)},
		reservationRef{Class: reservationLine, ID: lineReservationID(out.NewLine)},
	)
	if ask.Selection.Route == switchRouteNewLine {
		if !validLineName(ask.Selection.NewLineName) || idx.names[ask.Selection.NewLineName] != 0 {
			return recordRefs{}, nil, fmt.Errorf("the reserved line name %q is invalid or duplicate", ask.Selection.NewLineName)
		}
		refs.Reservations = append(refs.Reservations,
			reservationRef{Class: reservationLineName, ID: ask.Selection.NewLineName})
	}
	return refs, func() {
		idx.addHolder(r.Op, "restore_prepared", r.Seq, refs, "the preparation holds its endpoints")
	}, nil
}

// planRestoreObserved records an observation of the site. It establishes the
// current state only; it never establishes the original author.
func (idx *index) planRestoreObserved(r record, ask *RestoreObservedAsk, _ *RestoreObservedOut) (recordRefs, func(), error) {
	owner, err := idx.resolveRef(ask.OwnerRef)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if owner.Kind != "restore_prepared" {
		return recordRefs{}, nil, fmt.Errorf("the observation owner is a %s record", owner.Kind)
	}
	switch ask.Side {
	case "before", "after":
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown observation side %q", ask.Side)
	}
	refs := recordRefs{Objects: fileStateRoots(ask.ObservedF)}
	return refs, func() {
		idx.addHolder(r.Op, "restore_observed", r.Seq, refs, "the observation holds its third state")
	}, nil
}

// planRestoreDirection authorizes the rows that still equal the other side.
// The reverse direction swaps the old and the new predicate.
func (idx *index) planRestoreDirection(r record, ask *RestoreDirectionAsk, _ *RestoreDirectionOut) (recordRefs, func(), error) {
	prepared, err := idx.resolveRef(ask.PreparedRef)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if prepared.Kind != "restore_prepared" {
		return recordRefs{}, nil, fmt.Errorf("the direction owner is a %s record", prepared.Kind)
	}
	switch ask.Direction {
	case "forward", "reverse":
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown direction %q", ask.Direction)
	}
	if ask.DecisionID == "" {
		return recordRefs{}, nil, fmt.Errorf("the direction has no decision ID")
	}
	return recordRefs{}, func() {
		idx.addHolder(r.Op, "restore_direction", r.Seq, recordRefs{}, "the direction holds no reference")
	}, nil
}

// planSwitchCommit lands a switch: it applies the line effect, publishes the
// result, changes the binding and the generation, transfers the duties and
// ends the decision in one frame.
func (idx *index) planSwitchCommit(r record, ask *SwitchCommitAsk, out *SwitchCommitOut) (recordRefs, func(), error) {
	prepared, err := idx.resolveRef(ask.PreparedRef)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if prepared.Kind != "restore_prepared" {
		return recordRefs{}, nil, fmt.Errorf("the commit owner is a %s record", prepared.Kind)
	}
	if !idx.alive(ask.ResultNode) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", ask.ResultNode)
	}
	switch ask.LineEffect.Kind {
	case "unchanged", "requireHead", "newReservedLine", "compareAdvance":
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown line effect %q", ask.LineEffect.Kind)
	}
	copyState, ok := idx.ext.copies[ask.Bind.CopyID]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("copy %q is not registered", ask.Bind.CopyID)
	}
	if out.Generation != copyState.Generation+1 {
		return recordRefs{}, nil, fmt.Errorf("the generation %d does not follow %d", out.Generation, copyState.Generation)
	}
	refs := recordRefs{
		Nodes:   compactNodes(ask.ResultNode, ask.VisibleI.NodeID, ask.Bind.NewV.NodeID),
		Objects: rootHash(ask.EndCheck.ObservationTree),
	}
	if ask.Bind.Outbox != nil && ask.Bind.Outbox.TargetNode != 0 {
		refs.Extra = append(refs.Extra, holderRefs{
			Key:  outboxHolderKey(ask.Bind.Outbox.NotificationID),
			Refs: recordRefs{Nodes: []NodeID{ask.Bind.Outbox.TargetNode}},
		})
	}
	return refs, func() {
		copyState.Generation = out.Generation
		copyState.Line = out.Line
		copyState.Node = out.Node
		copyState.Registration = ask.Bind.NewR
		idx.releaseHolders("switch_commit")
		idx.addHolder(r.Op, "switch_commit", r.Seq, refs, "the commit holds the new line")
	}, nil
}

// checkSeal checks a plan seal against the folded parts of its plan.
func (idx *index) checkSeal(seal PlanSeal) error {
	if seal.PlanID == "" {
		return fmt.Errorf("the seal names no plan")
	}
	plan, ok := idx.ext.plans[seal.PlanID]
	if !ok {
		return nil
	}
	if plan.Parts != seal.PartCount || plan.Rows != seal.RowCount || plan.Digest != seal.Digest {
		return fmt.Errorf("the seal of plan %q does not match its parts", seal.PlanID)
	}
	return nil
}

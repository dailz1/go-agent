package fileversion

import "fmt"

// The binding lane holds the project ledger, the copy registrations, the
// bindings themselves and the durable diagnostics. Every kind declares the
// references it takes and the predecessor it needs.

// bindingRecordPlanners maps the kinds of the binding lane to their
// validation.
var bindingRecordPlanners = map[string]operationPlanner{
	"project_open":  planOperation((*index).planProjectOpen),
	"copy_register": planOperation((*index).planCopyRegister),
	"bind":          planOperation((*index).planBind),
	"hold":          planOperation((*index).planHold),
}

// planProjectOpen initializes the capture ledger of a project. It happens
// once per project and takes no reference.
func (idx *index) planProjectOpen(_ record, ask *ProjectOpenAsk, _ *ProjectOpenOut) (recordRefs, func(), error) {
	if idx.ext.projectOpen {
		return recordRefs{}, nil, fmt.Errorf("the project ledger is already open")
	}
	if ask.MetaProjectID == "" || ask.ShortRadix != 36 || ask.ShortWidth != 6 {
		return recordRefs{}, nil, fmt.Errorf("invalid project identity")
	}
	return recordRefs{}, func() { idx.ext.projectOpen = true }, nil
}

// planCopyRegister installs a copy registration. An unpublished copy keeps
// its number and its target reserved while its physical identity is still
// empty.
func (idx *index) planCopyRegister(_ record, ask *CopyRegisterAsk, out *CopyRegisterOut) (recordRefs, func(), error) {
	if err := idx.requireKind("project_open"); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.CopyID == "" {
		return recordRefs{}, nil, fmt.Errorf("the copy has no ID")
	}
	if _, exists := idx.ext.copies[ask.CopyID]; exists {
		return recordRefs{}, nil, fmt.Errorf("copy %q is already registered", ask.CopyID)
	}
	if out.Generation != 1 {
		return recordRefs{}, nil, fmt.Errorf("a registered copy starts at generation 1")
	}
	if len(out.NewCopyCodes) == 1 && out.CopyCode != out.NewCopyCodes[0] {
		return recordRefs{}, nil, fmt.Errorf("the copy code %d is not the assigned one", out.CopyCode)
	}
	if idx.lines[out.Line].ID == 0 {
		return recordRefs{}, nil, fmt.Errorf("line %v does not exist", out.Line)
	}
	if out.Node != 0 && !idx.alive(out.Node) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", out.Node)
	}
	refs := recordRefs{
		Nodes:   compactNodes(out.Node, ask.InitialV.NodeID, ask.BaselineImage.NodeID),
		Objects: append(nodeImageRoots(&ask.BaselineImage), observationRoots(ask.BaselineObservation)...),
	}
	if ask.Registration == nil {
		// An unpublished copy reserves its number and its target place.
		refs.Reservations = append(refs.Reservations,
			reservationRef{Class: reservationTarget, ID: ask.CopyID},
			reservationRef{Class: reservationSeat, ID: ask.CopyID})
	}
	return refs, func() {
		state := &copyState{
			CopyID:     ask.CopyID,
			Generation: out.Generation,
			Visibility: ask.Visibility,
			Code:       out.CopyCode,
			Line:       out.Line,
			Node:       out.Node,
		}
		if ask.Registration != nil {
			state.Registration = *ask.Registration
		}
		idx.ext.copies[ask.CopyID] = state
		if len(out.NewCopyCodes) == 1 {
			idx.ext.nextCopyCode++
		}
	}, nil
}

// planBind installs the effects of a binding: the copy, its generation, its
// node and the thread expectation that goes with them.
func (idx *index) planBind(r record, ask *BindAsk, out *BindOut) (recordRefs, func(), error) {
	effect := ask.Effect
	copyState, ok := idx.ext.copies[effect.CopyID]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("copy %q is not registered", effect.CopyID)
	}
	if effect.ExpectedBefore != nil {
		before := *effect.ExpectedBefore
		if before.CopyID != effect.CopyID || before.ExpectedGeneration != copyState.Generation ||
			(copyState.Line != 0 && before.ExpectedLine != copyState.Line) {
			return recordRefs{}, nil, fmt.Errorf("the expectation before the binding does not hold")
		}
	}
	switch {
	case out.Generation == copyState.Generation:
	case out.Generation == copyState.Generation+1:
		sameLine := effect.OldV == nil || effect.OldV.LineID == effect.NewV.LineID
		sameRoot := effect.OldR == nil || effect.OldR.RegistrationID == effect.NewR.RegistrationID
		if sameLine && sameRoot {
			return recordRefs{}, nil, fmt.Errorf("the generation grows only for a line or a root switch")
		}
	default:
		return recordRefs{}, nil, fmt.Errorf("the generation %d does not follow %d", out.Generation, copyState.Generation)
	}
	if effect.NewV.NodeID != 0 && !idx.alive(effect.NewV.NodeID) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", effect.NewV.NodeID)
	}
	if effect.Outbox != nil {
		if err := idx.checkBindOutbox(r.Op, &effect, out); err != nil {
			return recordRefs{}, nil, err
		}
	}
	// A binding that lands the decision of a start conflict closes it: the
	// conflict has to still hold exactly the decision the binding names.
	var closed *decisionClosure
	if effect.DecisionFinish != nil {
		if effect.DecisionID != effect.DecisionFinish.DecisionID {
			return recordRefs{}, nil, fmt.Errorf("the binding completes the decision %q and names the decision %q",
				effect.DecisionFinish.DecisionID, effect.DecisionID)
		}
		var err error
		closed, err = idx.checkDecisionClosure(effect.DecisionFinish.Obligation, effect.DecisionFinish)
		if err != nil {
			return recordRefs{}, nil, err
		}
	}
	refs := recordRefs{}
	if effect.NewV.NodeID != 0 {
		refs.Nodes = append(refs.Nodes, effect.NewV.NodeID)
	}
	// The thread anchor of the expectation stays alive with the binding.
	if effect.ExpectedAfter.AnchorNode != 0 {
		refs.Nodes = append(refs.Nodes, effect.ExpectedAfter.AnchorNode)
	}
	if effect.Outbox != nil && effect.Outbox.TargetNode != 0 {
		refs.Extra = append(refs.Extra, holderRefs{
			Key:  outboxHolderKey(effect.Outbox.NotificationID),
			Refs: recordRefs{Nodes: []NodeID{effect.Outbox.TargetNode}},
		})
	}
	return refs, func() {
		copyState.Generation = out.Generation
		copyState.Registration = effect.NewR
		copyState.Line = effect.NewV.LineID
		copyState.Node = effect.NewV.NodeID
		// The thread keeps the expectation of the binding, so a seat can
		// check it against the copy it is about to claim.
		if effect.Thread.ThreadID != "" {
			idx.ext.threads[threadKey(effect.Thread)] = effect.ExpectedAfter
		}
		if closed != nil {
			idx.close(closed)
		}
	}, nil
}

// planHold records a durable diagnostic about work that is still running. It
// changes nothing and takes no reference.
func (idx *index) planHold(_ record, ask *HoldAsk, _ *HoldOut) (recordRefs, func(), error) {
	if ask.Obligation != nil {
		if _, ok := idx.ext.obligations[string(*ask.Obligation)]; !ok {
			return recordRefs{}, nil, fmt.Errorf("obligation %q is not open", *ask.Obligation)
		}
	}
	return recordRefs{}, func() {}, nil
}

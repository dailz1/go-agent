package fileversion

import "fmt"

// The redirect lane holds the change of the target of a thread: the freeze
// that stops the deletion of the thread, the kernel token it keeps, the
// decision of the user and the confirmation that settles the work.

// redirectRecordPlanners maps the kinds of the redirect lane to their
// validation.
var redirectRecordPlanners = map[string]operationPlanner{
	"redirect_freeze":    planOperation((*index).planRedirectFreeze),
	"redirect_token":     planOperation((*index).planRedirectToken),
	"redirect_decision":  planOperation((*index).planRedirectDecision),
	"redirect_confirmed": planOperation((*index).planRedirectConfirmed),
}

// planRedirectFreeze inserts the redirect and the freeze in one frame. It
// forbids the deletion and the recreation of the thread and pins the
// original anchor.
func (idx *index) planRedirectFreeze(r record, ask *RedirectFreezeAsk, _ *RedirectFreezeOut) (recordRefs, func(), error) {
	if _, ok := idx.ext.obligations[string(ask.Obligation)]; !ok {
		return recordRefs{}, nil, fmt.Errorf("obligation %q is not open", ask.Obligation)
	}
	if ask.RedirectID == "" {
		return recordRefs{}, nil, fmt.Errorf("the redirect has no ID")
	}
	if _, exists := idx.ext.redirects[ask.RedirectID]; exists {
		return recordRefs{}, nil, fmt.Errorf("redirect %q already exists", ask.RedirectID)
	}
	switch ask.Stage {
	case "W", "P", "S", "D":
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown redirect stage %q", ask.Stage)
	}
	if ask.SourceV.NodeID != 0 && !idx.alive(ask.SourceV.NodeID) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", ask.SourceV.NodeID)
	}
	refs := recordRefs{
		Nodes: compactNodes(ask.SourceV.NodeID),
		Reservations: []reservationRef{
			{Class: reservationThread, ID: ask.Thread.ThreadID},
		},
	}
	return refs, func() {
		idx.ext.redirects[ask.RedirectID] = &stageState{Stage: ask.Stage, Frozen: ask.Frozen}
		idx.addHolder(r.Op, "redirect_freeze", r.Seq, refs, "the redirect holds its anchor")
	}, nil
}

// planRedirectToken saves the raw kernel token. The freeze stays in place.
func (idx *index) planRedirectToken(_ record, ask *RedirectTokenAsk, _ *RedirectTokenOut) (recordRefs, func(), error) {
	state, ok := idx.ext.redirects[ask.RedirectID]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("redirect %q is not frozen", ask.RedirectID)
	}
	if state.Stage != "W" {
		return recordRefs{}, nil, fmt.Errorf("redirect %q is in stage %q, not W", ask.RedirectID, state.Stage)
	}
	if err := boundedList("the stop references", len(ask.StopRefs)); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.OriginalToken.ThreadID == "" {
		return recordRefs{}, nil, fmt.Errorf("the token names no thread")
	}
	if _, err := idx.resolveRef(ask.StartRef); err != nil {
		return recordRefs{}, nil, err
	}
	return recordRefs{}, func() { state.Stage = ask.Stage }, nil
}

// planRedirectDecision records the decision of the user. It may be retried
// only for its own target.
func (idx *index) planRedirectDecision(_ record, ask *RedirectDecisionAsk, _ *RedirectDecisionOut) (recordRefs, func(), error) {
	if _, ok := idx.ext.redirects[ask.RedirectID]; !ok {
		return recordRefs{}, nil, fmt.Errorf("redirect %q is not frozen", ask.RedirectID)
	}
	if ask.DecisionID == "" {
		return recordRefs{}, nil, fmt.Errorf("the decision has no ID")
	}
	if ask.Choice == "" || ask.ExactTarget == "" {
		return recordRefs{}, nil, fmt.Errorf("the decision names no choice or target")
	}
	return recordRefs{}, func() {}, nil
}

// planRedirectConfirmed records the labelled evidence that settles the
// work. It keeps every pin of the obligation.
func (idx *index) planRedirectConfirmed(_ record, ask *RedirectConfirmedAsk, _ *RedirectConfirmedOut) (recordRefs, func(), error) {
	state, ok := idx.ext.redirects[ask.RedirectID]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("redirect %q is not frozen", ask.RedirectID)
	}
	switch ask.Stage {
	case "W", "P", "S", "D":
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown redirect stage %q", ask.Stage)
	}
	if err := boundedList("the stop references", len(ask.StopRefs)); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.Origin == "" {
		return recordRefs{}, nil, fmt.Errorf("the confirmation names no origin")
	}
	return recordRefs{}, func() { state.Stage = ask.Stage }, nil
}

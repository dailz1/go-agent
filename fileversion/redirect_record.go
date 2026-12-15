package fileversion

import (
	"fmt"
	"strings"
)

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
// original anchor. The duty must be open and belong to the thread, the
// holder and the host run the freeze names; another redirect may not hold
// the same duty.
func (idx *index) planRedirectFreeze(r record, ask *RedirectFreezeAsk, _ *RedirectFreezeOut) (recordRefs, func(), error) {
	duty, ok := idx.ext.obligations[string(ask.Obligation)]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("obligation %q is not open", ask.Obligation)
	}
	if ask.RedirectID == "" {
		return recordRefs{}, nil, fmt.Errorf("the redirect has no ID")
	}
	if _, exists := idx.ext.redirects[ask.RedirectID]; exists {
		return recordRefs{}, nil, fmt.Errorf("redirect %q already exists", ask.RedirectID)
	}
	// A second redirect for a duty another redirect holds is refused by
	// the workspace entry (FreezeRedirect) with the conflict class; the
	// fold keeps the latest un-settled frozen freeze as the holder, so a
	// record another lane appends for its own refusal cases never lifts
	// the hold of the first.
	if ask.Stage != RedirectStageW {
		return recordRefs{}, nil, fmt.Errorf("a freeze starts in stage %q, not %q", RedirectStageW, ask.Stage)
	}
	if duty.Finished {
		return recordRefs{}, nil, fmt.Errorf("the duty %q is closed", ask.Obligation)
	}
	// A run duty belongs to its thread; a boundary duty names none, and
	// the freeze then binds the thread the request names.
	if duty.Thread.ThreadID != "" && duty.Thread != ask.Thread {
		return recordRefs{}, nil, fmt.Errorf("the duty %q belongs to the thread %q, not %q: %w",
			ask.Obligation, duty.Thread.ThreadID, ask.Thread.ThreadID, ErrRedirectConflict)
	}
	if duty.Owner != ask.Owner {
		return recordRefs{}, nil, fmt.Errorf("the duty %q belongs to the holder %q at the epoch %d, not %q at %d: %w",
			ask.Obligation, duty.Owner.HolderID, duty.Owner.ClaimEpoch, ask.Owner.HolderID, ask.Owner.ClaimEpoch, ErrRedirectConflict)
	}
	if duty.RunNo != ask.HostRunNo {
		return recordRefs{}, nil, fmt.Errorf("the duty %q is the host run %d, not %d: %w",
			ask.Obligation, duty.RunNo, ask.HostRunNo, ErrRedirectConflict)
	}
	if duty.SaveOp != ask.SaveOp {
		return recordRefs{}, nil, fmt.Errorf("the duty %q owes the save %q, not %q: %w",
			ask.Obligation, duty.SaveOp, ask.SaveOp, ErrRedirectConflict)
	}
	// The source copy is what the thread expected when the freeze landed;
	// the copy itself may have moved on, which is what the redirect is for.
	if _, registered := idx.ext.copies[ask.SourceC.CopyID]; !registered {
		return recordRefs{}, nil, fmt.Errorf("the freeze names the copy %q, which is not registered: %w", ask.SourceC.CopyID, ErrNotFound)
	}
	if duty.Copy.CopyID != ask.SourceC.CopyID {
		return recordRefs{}, nil, fmt.Errorf("the duty %q runs on the copy %q, not %q: %w",
			ask.Obligation, duty.Copy.CopyID, ask.SourceC.CopyID, ErrRedirectConflict)
	}
	if ask.SourceV.NodeID != 0 && !idx.alive(ask.SourceV.NodeID) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", ask.SourceV.NodeID)
	}
	if ask.StartRef != nil {
		if err := idx.checkStartOf(ask.Obligation, *ask.StartRef, "the freeze"); err != nil {
			return recordRefs{}, nil, err
		}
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

// checkRedirectCopy checks that a record of the lane names the copy at
// the generation the copy is at.
func (idx *index) checkRedirectCopy(copy CopyState, what string) error {
	state, ok := idx.ext.copies[copy.CopyID]
	if !ok {
		return fmt.Errorf("%s names the copy %q, which is not registered: %w", what, copy.CopyID, ErrNotFound)
	}
	if state.Generation != copy.Generation {
		return fmt.Errorf("%s names the copy %q at the generation %d, not %d: %w",
			what, copy.CopyID, copy.Generation, state.Generation, ErrGenerationChanged)
	}
	return nil
}

// checkWriterStops checks that the stop references of a record of the lane
// are exactly the durable stop records of the duty's writers: every
// prepared capture that stopped names its record, and no prepared capture
// is left neither stopped nor landed. The memory of the host is no proof.
func (idx *index) checkWriterStops(obligation ObligationID, refs []RecordRef, what string) error {
	if err := boundedList("the stop references", len(refs)); err != nil {
		return err
	}
	for _, ref := range refs {
		if _, err := idx.resolveRef(ref); err != nil {
			return fmt.Errorf("%s: the stop reference: %w", what, err)
		}
	}
	want, err := idx.writerStopsOf(obligation)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	have := map[string]bool{}
	for _, ref := range refs {
		have[ref.Op] = true
	}
	for _, ref := range want {
		if !have[ref.Op] {
			return fmt.Errorf("%s names no stop record for the capture %q of the duty: %w", what, strings.TrimSuffix(ref.Op, ":stopped"), ErrPendingWork)
		}
	}
	if len(have) != len(want) {
		return fmt.Errorf("%s names %d stop records, while the duty's stopped writers are %d", what, len(have), len(want))
	}
	return nil
}

// checkStartOf checks that a reference names the start of the invocation
// of a duty: its run_established record or the session_expect record of
// its start.
func (idx *index) checkStartOf(obligation ObligationID, ref RecordRef, what string) error {
	info, err := idx.resolveRef(ref)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	stored, ok := idx.receipts[receiptKey{ref.Op, ref.Step}]
	if !ok {
		return fmt.Errorf("%s: reference to operation %q step %q is unknown", what, ref.Op, ref.Step)
	}
	switch info.Kind {
	case "run_established":
		var ask RunEstablishedAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil || ask.Obligation != obligation {
			return fmt.Errorf("%s names the establishment of another duty: %w", what, ErrRedirectConflict)
		}
	case "session_expect":
		var ask SessionExpectAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil || ask.Obligation != obligation || ask.Role != SessionRoleStart {
			return fmt.Errorf("%s names a session expectation that is not the start of the duty: %w", what, ErrRedirectConflict)
		}
	default:
		return fmt.Errorf("%s names a %s record, not the start of the duty: %w", what, info.Kind, ErrRedirectConflict)
	}
	return nil
}

// planRedirectToken saves the raw kernel token. The freeze stays in place.
// The token must be the one the run_exit record of this duty kept, and
// that record must be the exit of the established, joined run.
func (idx *index) planRedirectToken(r record, ask *RedirectTokenAsk, _ *RedirectTokenOut) (recordRefs, func(), error) {
	freeze, duty, err := idx.redirectDutyOf(ask.RedirectID, ask.Obligation, ask.Thread, ask.HostRunNo, ask.Owner, ask.LastC, "the token")
	if err != nil {
		return recordRefs{}, nil, err
	}
	if idx.ext.redirects[ask.RedirectID].Stage != RedirectStageW {
		return recordRefs{}, nil, fmt.Errorf("redirect %q is in stage %q, not W", ask.RedirectID, idx.ext.redirects[ask.RedirectID].Stage)
	}
	if ask.Stage != RedirectStageP || !ask.Frozen {
		return recordRefs{}, nil, fmt.Errorf("a token moves the redirect to %q frozen, not %q %v", RedirectStageP, ask.Stage, ask.Frozen)
	}
	if err := idx.checkWriterStops(ask.Obligation, ask.StopRefs, "the token"); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.OriginalToken.ThreadID == "" || ask.OriginalToken.ThreadID != ask.Thread.ThreadID || ask.OriginalToken.ExpectedHead < 1 {
		return recordRefs{}, nil, fmt.Errorf("the token does not name the thread %q at a head past zero", ask.Thread.ThreadID)
	}
	if !duty.Established || !duty.Exited {
		return recordRefs{}, nil, fmt.Errorf("the duty %q has no joined established run to preserve a token for", ask.Obligation)
	}
	if err := idx.checkStartOf(ask.Obligation, ask.StartRef, "the token"); err != nil {
		return recordRefs{}, nil, err
	}
	exitInfo, err := idx.resolveRef(ask.ExitRef)
	if err != nil {
		return recordRefs{}, nil, fmt.Errorf("the exit reference: %w", err)
	}
	if exitInfo.Kind != "run_exit" {
		return recordRefs{}, nil, fmt.Errorf("the exit reference names a %s record, not the run_exit of the duty", exitInfo.Kind)
	}
	stored, ok := idx.receipts[receiptKey{ask.ExitRef.Op, ask.ExitRef.Step}]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("the exit reference to operation %q step %q is unknown", ask.ExitRef.Op, ask.ExitRef.Step)
	}
	var exit RunExitAsk
	if err := decodeCanonicalShape(stored.ask, &exit); err != nil {
		return recordRefs{}, nil, err
	}
	if exit.Obligation != ask.Obligation {
		return recordRefs{}, nil, fmt.Errorf("the exit record belongs to the duty %q, not %q: %w", exit.Obligation, ask.Obligation, ErrRedirectConflict)
	}
	recorded, err := DecodeSessionToken(exit.ExitToken)
	if err != nil || recorded != ask.OriginalToken {
		return recordRefs{}, nil, fmt.Errorf("the token is not the one the exit record of this invocation kept: %w", ErrRedirectConflict)
	}
	_ = freeze
	return recordRefs{}, func() { idx.ext.redirects[ask.RedirectID].Stage = ask.Stage }, nil
}

// redirectDutyOf checks that a record of the lane names the redirect, the
// duty, the thread, the host run, the current holder and the copy the
// freeze recorded. The duty must still be open.
func (idx *index) redirectDutyOf(redirectID string, obligation ObligationID, thread ThreadRef, hostRunNo uint64, owner Owner, lastC CopyState, what string) (redirectFreezeRecord, *obligationState, error) {
	state := idx.redirectStateOf()
	freeze, ok := state.freezeOf(redirectID)
	if !ok {
		return redirectFreezeRecord{}, nil, fmt.Errorf("%s: redirect %q is not frozen: %w", what, redirectID, ErrNotFound)
	}
	if _, done := state.completed[redirectID]; done {
		return redirectFreezeRecord{}, nil, fmt.Errorf("%s: redirect %q is complete", what, redirectID)
	}
	if freeze.ask.Obligation != obligation || freeze.ask.Thread != thread || freeze.ask.HostRunNo != hostRunNo {
		return redirectFreezeRecord{}, nil, fmt.Errorf("%s names the duty %q of thread %q at run %d, while the freeze recorded the duty %q of thread %q at run %d: %w",
			what, obligation, thread.ThreadID, hostRunNo, freeze.ask.Obligation, freeze.ask.Thread.ThreadID, freeze.ask.HostRunNo, ErrRedirectConflict)
	}
	duty, ok := idx.ext.obligations[string(obligation)]
	if !ok || duty.Finished {
		return redirectFreezeRecord{}, nil, fmt.Errorf("%s: the duty %q is not open: %w", what, obligation, ErrNotFound)
	}
	if duty.Owner != owner {
		return redirectFreezeRecord{}, nil, fmt.Errorf("%s names the holder %q at the epoch %d, while the duty belongs to %q at %d: %w",
			what, owner.HolderID, owner.ClaimEpoch, duty.Owner.HolderID, duty.Owner.ClaimEpoch, ErrRedirectConflict)
	}
	if err := idx.checkRedirectCopy(lastC, what); err != nil {
		return redirectFreezeRecord{}, nil, err
	}
	return freeze, duty, nil
}

// planRedirectDecision records the decision of the user. It may be retried
// only for its own target, it names the start of the run the user saw, and
// a second decision supersedes the one before it.
func (idx *index) planRedirectDecision(_ record, ask *RedirectDecisionAsk, _ *RedirectDecisionOut) (recordRefs, func(), error) {
	freeze, ok := idx.redirectStateOf().freezeOf(ask.RedirectID)
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("the decision: redirect %q is not frozen: %w", ask.RedirectID, ErrNotFound)
	}
	if _, _, err := idx.redirectDutyOf(ask.RedirectID, ask.Obligation, ask.Thread, freeze.ask.HostRunNo, ask.Owner, ask.LastC, "the decision"); err != nil {
		return recordRefs{}, nil, err
	}
	if stage := idx.ext.redirects[ask.RedirectID].Stage; stage != RedirectStageW && stage != RedirectStageP {
		return recordRefs{}, nil, fmt.Errorf("redirect %q is in stage %q: no decision is open", ask.RedirectID, stage)
	}
	if ask.DecisionID == "" {
		return recordRefs{}, nil, fmt.Errorf("the decision has no ID")
	}
	switch ask.Choice {
	case DecisionSettleInspectedRun, DecisionQuarantineThread:
	default:
		return recordRefs{}, nil, fmt.Errorf("the choice %q is not one of the two decisions", ask.Choice)
	}
	target, err := DecodeSessionToken(ask.ExactTarget)
	if err != nil || target.ThreadID != ask.Thread.ThreadID {
		return recordRefs{}, nil, fmt.Errorf("the decision names no exact target of the thread %q", ask.Thread.ThreadID)
	}
	if err := idx.checkStartOf(ask.Obligation, ask.StartRef, "the decision"); err != nil {
		return recordRefs{}, nil, err
	}
	state := idx.redirectStateOf()
	prior := state.decisions[ask.RedirectID]
	for _, decision := range prior {
		if decision.ask.DecisionID == ask.DecisionID {
			return recordRefs{}, nil, fmt.Errorf("the decision %q is recorded already", ask.DecisionID)
		}
	}
	if len(prior) > 0 && ask.SupersedesDecisionID != prior[len(prior)-1].ask.DecisionID {
		return recordRefs{}, nil, fmt.Errorf("the decision supersedes %q, while the decision %q is the latest one: %w",
			ask.SupersedesDecisionID, prior[len(prior)-1].ask.DecisionID, ErrRedirectConflict)
	}
	return recordRefs{}, func() {}, nil
}

// planRedirectConfirmed records the labelled evidence that settles the
// work. It keeps every pin of the obligation and moves the redirect to S.
func (idx *index) planRedirectConfirmed(_ record, ask *RedirectConfirmedAsk, _ *RedirectConfirmedOut) (recordRefs, func(), error) {
	_, duty, err := idx.redirectDutyOf(ask.RedirectID, ask.Obligation, ask.Thread, ask.HostRunNo, ask.Owner, ask.LastC, "the confirmation")
	if err != nil {
		return recordRefs{}, nil, err
	}
	if stage := idx.ext.redirects[ask.RedirectID].Stage; stage != RedirectStageW && stage != RedirectStageP {
		return recordRefs{}, nil, fmt.Errorf("redirect %q is in stage %q, not W or P", ask.RedirectID, stage)
	}
	// A confirmation of this lane moves the redirect to S. The settlement
	// origin belongs to the handoff lanes and records the stage they
	// settled at; a handoff that reads it refuses a stage that is not S
	// or D (checkBranchSessionConfirmation).
	if ask.Stage != RedirectStageS && ask.Origin != RedirectSettlement {
		return recordRefs{}, nil, fmt.Errorf("a confirmation moves the redirect to %q, not %q", RedirectStageS, ask.Stage)
	}
	if ask.TerminalRef != nil && ask.TerminalRef.Op == "" {
		ask.TerminalRef = nil
	}
	if ask.NoStartProof != nil && ask.NoStartProof.Op == "" {
		ask.NoStartProof = nil
	}
	if err := idx.checkWriterStops(ask.Obligation, ask.StopRefs, "the confirmation"); err != nil {
		return recordRefs{}, nil, err
	}
	state := idx.redirectStateOf()
	token, hasToken := state.tokens[ask.RedirectID]
	if ask.TerminalRef != nil && ask.Origin != RedirectNatural && ask.Origin != RedirectSettlement {
		if err := idx.checkTerminalOf(ask.Obligation, *ask.TerminalRef, "the confirmation"); err != nil {
			return recordRefs{}, nil, err
		}
	}
	switch ask.Origin {
	case RedirectOriginalCancel:
		if !hasToken || idx.ext.redirects[ask.RedirectID].Stage != RedirectStageP {
			return recordRefs{}, nil, fmt.Errorf("an original cancellation needs the token of the redirect")
		}
		if ask.ExitRef == nil || *ask.ExitRef != token.ask.ExitRef || ask.StartRef == nil || *ask.StartRef != token.ask.StartRef {
			return recordRefs{}, nil, fmt.Errorf("the confirmation does not name the exit and the start the token recorded: %w", ErrRedirectConflict)
		}
	case RedirectDecisionCancel:
		decision, ok := state.decisionOf(ask.RedirectID, ask.DecisionID)
		if !ok {
			return recordRefs{}, nil, fmt.Errorf("the confirmation names no decision of the redirect: %w", ErrRedirectConflict)
		}
		if ask.StartRef == nil || *ask.StartRef != decision.ask.StartRef {
			return recordRefs{}, nil, fmt.Errorf("the confirmation does not name the start the decision recorded: %w", ErrRedirectConflict)
		}
		if hasToken && (ask.ExitRef == nil || *ask.ExitRef != token.ask.ExitRef) {
			return recordRefs{}, nil, fmt.Errorf("the confirmation does not name the exit the token recorded: %w", ErrRedirectConflict)
		}
	case RedirectNatural:
		if ask.TerminalRef == nil {
			return recordRefs{}, nil, fmt.Errorf("a natural end names its terminal expectation")
		}
		info, err := idx.resolveRef(*ask.TerminalRef)
		if err != nil {
			return recordRefs{}, nil, fmt.Errorf("the terminal reference: %w", err)
		}
		stored, ok := idx.receipts[receiptKey{ask.TerminalRef.Op, ask.TerminalRef.Step}]
		var expect SessionExpectAsk
		if !ok || info.Kind != "session_expect" || decodeCanonicalShape(stored.ask, &expect) != nil ||
			expect.Obligation != ask.Obligation || expect.Role != SessionRoleTerminal {
			return recordRefs{}, nil, fmt.Errorf("the terminal reference names no terminal expectation of the duty: %w", ErrRedirectConflict)
		}
		if !duty.Established || !duty.Exited {
			return recordRefs{}, nil, fmt.Errorf("a natural end needs the joined established run of the duty")
		}
	case RedirectSettlement:
		// Another lane records the cancelled session of a duty it hands
		// off. Whether the record proves anything is the handoff's own
		// check (checkBranchSessionConfirmation); this lane only requires
		// that a proof it names belongs to the duty.
		if ask.TerminalRef != nil {
			if err := idx.checkTerminalOf(ask.Obligation, *ask.TerminalRef, "the confirmation"); err != nil {
				return recordRefs{}, nil, err
			}
		}
		if ask.NoStartProof != nil {
			if err := idx.checkBaselineOf(ask.Obligation, *ask.NoStartProof, "the confirmation"); err != nil {
				return recordRefs{}, nil, err
			}
		}
	case RedirectNeverEstablished:
		if duty.Established {
			return recordRefs{}, nil, fmt.Errorf("the duty %q established a run: %q does not apply", ask.Obligation, ask.Origin)
		}
		if ask.NoStartProof == nil {
			return recordRefs{}, nil, fmt.Errorf("%q names the admission baseline it was proved against", ask.Origin)
		}
		if err := idx.checkBaselineOf(ask.Obligation, *ask.NoStartProof, "the confirmation"); err != nil {
			return recordRefs{}, nil, err
		}
		// A duty that continues an active resume has an original start the
		// kernel reuses: no new start proves nothing about it.
		if admission, err := idx.admissionOf(ask.Obligation); err == nil && admission.ResumedStartRef != nil {
			return recordRefs{}, nil, fmt.Errorf("the duty %q continues the resumed run %v: the absence of a new start is no proof: %w",
				ask.Obligation, admission.ResumedStartRef, ErrRedirectConflict)
		}
	case RedirectCancelledReadOnly:
		if duty.Established {
			return recordRefs{}, nil, fmt.Errorf("the duty %q established a run: %q does not apply", ask.Obligation, ask.Origin)
		}
		if ask.NoStartProof == nil || ask.TerminalRef == nil {
			return recordRefs{}, nil, fmt.Errorf("a cancelled read-only resume names its admission baseline and the previously confirmed cancellation")
		}
		if err := idx.checkBaselineOf(ask.Obligation, *ask.NoStartProof, "the confirmation"); err != nil {
			return recordRefs{}, nil, err
		}
		if err := idx.checkCancelledExpectation(ask.Obligation, *ask.TerminalRef, "the confirmation"); err != nil {
			return recordRefs{}, nil, err
		}
	default:
		return recordRefs{}, nil, fmt.Errorf("the confirmation names no known origin")
	}
	return recordRefs{}, func() { idx.ext.redirects[ask.RedirectID].Stage = ask.Stage }, nil
}

// checkTerminalOf checks that a reference names the end of the invocation
// of a duty: its run_exit record, or the session_expect record of its
// natural terminal.
func (idx *index) checkTerminalOf(obligation ObligationID, ref RecordRef, what string) error {
	info, err := idx.resolveRef(ref)
	if err != nil {
		return fmt.Errorf("%s: the terminal reference: %w", what, err)
	}
	stored, ok := idx.receipts[receiptKey{ref.Op, ref.Step}]
	if !ok {
		return fmt.Errorf("%s: the terminal reference to operation %q step %q is unknown", what, ref.Op, ref.Step)
	}
	switch info.Kind {
	case "run_exit":
		var ask RunExitAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil || ask.Obligation != obligation {
			return fmt.Errorf("%s names the exit of another duty: %w", what, ErrRedirectConflict)
		}
	case "session_expect":
		var ask SessionExpectAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil || ask.Obligation != obligation || ask.Role != SessionRoleTerminal {
			return fmt.Errorf("%s names a session expectation that is not the terminal of the duty: %w", what, ErrRedirectConflict)
		}
	default:
		return fmt.Errorf("%s names a %s record, not the end of the duty: %w", what, info.Kind, ErrRedirectConflict)
	}
	return nil
}

// admissionOf reads the obligation_open ask of an open duty.
func (idx *index) admissionOf(obligation ObligationID) (ObligationOpenAsk, error) {
	duty, ok := idx.ext.obligations[string(obligation)]
	if !ok {
		return ObligationOpenAsk{}, fmt.Errorf("obligation %q is not open", obligation)
	}
	stored, ok := idx.receipts[receiptKey{duty.Op, "obligation_open"}]
	if !ok {
		return ObligationOpenAsk{}, fmt.Errorf("the admission of the duty %q is unknown", obligation)
	}
	var ask ObligationOpenAsk
	if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
		return ObligationOpenAsk{}, err
	}
	return ask, nil
}

// checkCancelledExpectation checks that a reference names the session
// expectation of the previously confirmed cancellation of the duty's
// thread: a terminal expectation whose record kind is run_cancelled.
func (idx *index) checkCancelledExpectation(obligation ObligationID, ref RecordRef, what string) error {
	info, err := idx.resolveRef(ref)
	if err != nil {
		return fmt.Errorf("%s: the cancellation reference: %w", what, err)
	}
	stored, ok := idx.receipts[receiptKey{ref.Op, ref.Step}]
	var expect SessionExpectAsk
	if !ok || info.Kind != "session_expect" || decodeCanonicalShape(stored.ask, &expect) != nil ||
		expect.Obligation != obligation || expect.Role != SessionRoleTerminal || expect.Kind != "run_cancelled" {
		return fmt.Errorf("%s names no expectation of the confirmed cancellation of the duty: %w", what, ErrRedirectConflict)
	}
	return nil
}

// checkBaselineOf checks that a reference names the obligation_open record
// of a duty.
func (idx *index) checkBaselineOf(obligation ObligationID, ref RecordRef, what string) error {
	info, err := idx.resolveRef(ref)
	if err != nil {
		return fmt.Errorf("%s: the admission baseline reference: %w", what, err)
	}
	if info.Kind != "obligation_open" {
		return fmt.Errorf("%s: the admission baseline reference names a %s record, not the obligation_open of the duty", what, info.Kind)
	}
	stored, ok := idx.receipts[receiptKey{ref.Op, ref.Step}]
	if !ok {
		return fmt.Errorf("%s: the admission baseline reference to operation %q step %q is unknown", what, ref.Op, ref.Step)
	}
	var ask ObligationOpenAsk
	if err := decodeCanonicalShape(stored.ask, &ask); err != nil || ask.Obligation != obligation {
		return fmt.Errorf("%s names the admission baseline of another duty: %w", what, ErrRedirectConflict)
	}
	return nil
}

// settledRunOf returns the run a confirmation settled: the run of the
// redirect's token, or the run of the decision's own target.
func (s redirectState) settledRunOf(confirmed RedirectConfirmedAsk) string {
	if confirmed.Origin == RedirectDecisionCancel {
		if decision, ok := s.decisionOf(confirmed.RedirectID, confirmed.DecisionID); ok {
			if target, err := DecodeSessionToken(decision.ask.ExactTarget); err == nil {
				return target.RunID
			}
		}
		return ""
	}
	if token, ok := s.tokens[confirmed.RedirectID]; ok {
		return token.ask.OriginalToken.RunID
	}
	return ""
}

// decisionOf finds one decision of a redirect.
func (s redirectState) decisionOf(redirectID, decisionID string) (redirectDecisionRecord, bool) {
	for _, decision := range s.decisions[redirectID] {
		if decision.ask.DecisionID == decisionID {
			return decision, true
		}
	}
	return redirectDecisionRecord{}, false
}

package fileversion

import "fmt"

// The terminal records of the capture lane: the record that closes the duty
// of an obligation and the record that publishes a manual save or the save of
// a switch source.

var captureTerminalRecordPlanners = map[string]operationPlanner{
	"obligation_finish": planOperation((*index).planObligationFinish),
	"boundary_saved":    planOperation((*index).planBoundarySaved),
}

// planObligationFinish closes the duty of an obligation in one frame. It
// installs the paired node, advances the ordinary binding and clears only
// the dirty versions that match.
//
// A duty a redirect froze closes only with the completion of that
// redirect: the frame names the confirmation the redirect reached, and
// the frame lifts the freeze. A frame without the completion releases
// nothing of a frozen duty, and neither does a Done or a late task.
func (idx *index) planObligationFinish(r record, ask *ObligationFinishAsk, out *ObligationFinishOut) (recordRefs, func(), error) {
	obligation, ok := idx.ext.obligations[string(ask.Obligation)]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("obligation %q is not open", ask.Obligation)
	}
	completion, err := idx.checkRedirectCompletion(ask, obligation)
	if err != nil {
		return recordRefs{}, nil, err
	}
	switch ask.Reason {
	case FinishSaved, FinishSetupNotEstablished, FinishCancelledReadOnlyResume, FinishExplicitDisposition, FinishSwitched:
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown finish reason %q", ask.Reason)
	}
	if ask.Reason == FinishSwitched && !obligation.Switched {
		return recordRefs{}, nil, fmt.Errorf("no switch commit moved the copy of the duty %q", ask.Obligation)
	}
	// A switched finish closes a run like a saved finish does: the duty
	// established its run and the run joined, and only its file side is
	// the switch frame instead of an end scan.
	if ask.Reason == FinishSwitched && (!obligation.Established || !obligation.Exited) {
		return recordRefs{}, nil, fmt.Errorf("a switched obligation has no established run or no joined run")
	}
	if ask.Reason == FinishSaved && !obligation.Established {
		return recordRefs{}, nil, fmt.Errorf("a saved obligation has no established run")
	}
	if ask.Reason == FinishSaved && !obligation.Exited {
		return recordRefs{}, nil, fmt.Errorf("a saved obligation has no joined run")
	}
	if ask.Reason == FinishSaved && ask.PairedImage != nil && ask.PairedImage.NodeID != 0 {
		line, ok := idx.lines[obligation.Version.LineID]
		if !ok {
			return recordRefs{}, nil, fmt.Errorf("the line %v of the duty does not exist", obligation.Version.LineID)
		}
		if !descendsFrom(idx, line.Head, ask.PairedImage.NodeID) {
			return recordRefs{}, nil, fmt.Errorf("the head %v of the line %v is not the chain of the opening %v",
				line.Head, line.ID, ask.PairedImage.NodeID)
		}
	}
	if ask.BindingEffect != nil {
		copyState, ok := idx.ext.copies[ask.BindingEffect.CopyID]
		if !ok {
			return recordRefs{}, nil, fmt.Errorf("the copy %q is not registered", ask.BindingEffect.CopyID)
		}
		if ask.BindingEffect.NewGeneration != copyState.Generation {
			return recordRefs{}, nil, fmt.Errorf("the generation %d does not follow %d",
				ask.BindingEffect.NewGeneration, copyState.Generation)
		}
		if ask.BindingEffect.NewV.NodeID != 0 && !idx.alive(ask.BindingEffect.NewV.NodeID) {
			return recordRefs{}, nil, fmt.Errorf("node %v is not alive", ask.BindingEffect.NewV.NodeID)
		}
	}
	if err := boundedList("the program receipts", len(ask.ProgramReceipts)); err != nil {
		return recordRefs{}, nil, err
	}
	if err := boundedList("the cleared versions", len(ask.ClearedVersions)); err != nil {
		return recordRefs{}, nil, err
	}
	for _, version := range ask.ClearedVersions {
		if !obligation.Dirty[version] {
			return recordRefs{}, nil, fmt.Errorf("version %d is not dirty", version)
		}
	}
	// A receipt of an older generation belongs to a duty that already
	// moved: it never commits and it never clears a dirty version.
	for _, receipt := range ask.ProgramReceipts {
		if receipt.Credential.Copy.CopyID != obligation.Copy.CopyID {
			return recordRefs{}, nil, fmt.Errorf("the program receipt of %q belongs to another copy",
				receipt.Credential.CredentialID)
		}
		if receipt.Credential.Copy.Generation != obligation.Copy.Generation {
			return recordRefs{}, nil, fmt.Errorf("the program receipt of %q names the generation %d, not %d",
				receipt.Credential.CredentialID, receipt.Credential.Copy.Generation,
				obligation.Copy.Generation)
		}
	}
	if out.Node != 0 && !idx.alive(out.Node) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", out.Node)
	}
	refs := recordRefs{
		Nodes:   compactNodes(out.Node, imageNode(ask.PairedImage)),
		Objects: observationRoots(ask.EndObservation),
	}
	return refs, func() {
		for _, version := range ask.ClearedVersions {
			delete(obligation.Dirty, version)
		}
		idx.clearVersions(obligation.Copy, ask.ClearedVersions)
		if ask.BindingEffect != nil {
			if copyState, ok := idx.ext.copies[ask.BindingEffect.CopyID]; ok {
				if out.Line != 0 {
					copyState.Line = out.Line
				}
				copyState.Node = out.Node
			}
			effect := ask.BindingEffect
			if effect.Thread.ThreadID != "" {
				idx.ext.threads[threadKey(effect.Thread)] = effect.ExpectedAfter
			}
		}
		obligation.Finished = true
		idx.releaseHolders("obligation_finish")
		// The scans of the duty are evidence of a duty in flight: the finish
		// frame roots the saved node, so the holders of its opening and end
		// scan give way with it instead of keeping the duty pending forever.
		idx.releaseHolder(string(ask.Obligation)+":opening", "scan_result")
		idx.releaseHolder(string(ask.Obligation)+":end", "scan_result")
		if completion != nil {
			idx.completeRedirect(*completion)
		}
		idx.addHolder(r.Op, "obligation_finish", r.Seq, refs, "the finished obligation holds its node")
	}, nil
}

// checkRedirectCompletion checks the completion a finish frame carries
// against the freeze that holds the duty, and a saved completion carries
// the opening, the end observation and the session proof the
// confirmation relied on, and it clears every dirty version the duty
// owes.
func (idx *index) checkRedirectCompletion(ask *ObligationFinishAsk, duty *obligationState) (*redirectFreezeRecord, error) {
	state := idx.redirectStateOf()
	freeze, confirmed, err := idx.checkRedirectCompletionOf(ask.Obligation, ask.Owner, ask.RedirectComplete, duty)
	if err != nil || freeze == nil {
		return freeze, err
	}
	switch confirmed.ask.Origin {
	case RedirectNatural, RedirectOriginalCancel, RedirectDecisionCancel:
		if ask.Reason != FinishSaved {
			return nil, fmt.Errorf("the redirect %q settled the run of the duty; the finish must be a saved finish, not %q: %w",
				freeze.ask.RedirectID, ask.Reason, ErrRedirectConflict)
		}
		if ask.OpeningRef == nil || ask.EndObservation == nil || ask.SessionProof == nil {
			return nil, fmt.Errorf("the saved completion of the redirect %q names no opening, no end observation or no session proof: %w",
				freeze.ask.RedirectID, ErrRedirectConflict)
		}
		if err := idx.checkSessionProofOf(confirmed.ask, state.settledRunOf(confirmed.ask), *ask.SessionProof, freeze.ask.RedirectID); err != nil {
			return nil, err
		}
		if len(ask.ClearedVersions) < len(duty.Dirty) {
			return nil, fmt.Errorf("the saved completion clears %d of the %d dirty versions the duty owes: %w",
				len(ask.ClearedVersions), len(duty.Dirty), ErrRedirectConflict)
		}
	case RedirectNeverEstablished:
		if ask.Reason != FinishSetupNotEstablished {
			return nil, fmt.Errorf("the redirect %q proved no run of the duty; the finish must be %q, not %q: %w",
				freeze.ask.RedirectID, FinishSetupNotEstablished, ask.Reason, ErrRedirectConflict)
		}
	case RedirectCancelledReadOnly:
		if ask.Reason != FinishCancelledReadOnlyResume {
			return nil, fmt.Errorf("the redirect %q cancelled a read-only resume; the finish must be %q, not %q: %w",
				freeze.ask.RedirectID, FinishCancelledReadOnlyResume, ask.Reason, ErrRedirectConflict)
		}
	}
	return freeze, nil
}

// checkRedirectCompletionOf checks the completion a frame that closes a
// duty carries against the freeze that holds it. A frozen duty must carry
// the completion of its redirect, the completion must name the
// confirmation that redirect reached at S, the confirmation must carry
// its proof, and the holder the frame names is the holder of the duty. An
// unfrozen duty carries none and completes nothing. The confirmation is
// returned with the freeze for the checks a saved finish adds.
func (idx *index) checkRedirectCompletionOf(obligation ObligationID, owner Owner, complete *RecordRef, duty *obligationState) (*redirectFreezeRecord, redirectConfirmedRecord, error) {
	state := idx.redirectStateOf()
	freeze, frozen := state.frozenDuty(obligation)
	if complete == nil {
		if !frozen {
			return nil, redirectConfirmedRecord{}, nil
		}
		return nil, redirectConfirmedRecord{}, fmt.Errorf("the duty %q is frozen by the redirect %q: the finish must carry its completion: %w",
			obligation, freeze.ask.RedirectID, ErrFrozen)
	}
	confirmed, ok := state.confirmedOf(*complete)
	if !ok || confirmed.ask.Stage != RedirectStageS {
		return nil, redirectConfirmedRecord{}, fmt.Errorf("the completion names no confirmation at stage S: %w", ErrRedirectConflict)
	}
	if confirmed.ask.TerminalRef == nil && confirmed.ask.NoStartProof == nil && confirmed.ask.ExitRef == nil {
		return nil, redirectConfirmedRecord{}, fmt.Errorf("the completion names a confirmation without proof: %w", ErrRedirectConflict)
	}
	if !frozen || confirmed.ask.RedirectID != freeze.ask.RedirectID {
		return nil, redirectConfirmedRecord{}, fmt.Errorf("the finish completes the redirect %q, while the duty %q is frozen by %q: %w",
			confirmed.ask.RedirectID, obligation, freeze.ask.RedirectID, ErrRedirectConflict)
	}
	if duty.Owner != owner {
		return nil, redirectConfirmedRecord{}, fmt.Errorf("the completion comes from the holder %q at the epoch %d, while the duty belongs to %q at %d: %w",
			owner.HolderID, owner.ClaimEpoch, duty.Owner.HolderID, duty.Owner.ClaimEpoch, ErrRedirectConflict)
	}
	return &freeze, confirmed, nil
}

// redirectCompletionOf names the completion a frame that closes the duty
// carries: the confirmation at S of the redirect that freezes the duty,
// and none for a duty that is not frozen. The planner of the frame checks
// it against the freeze.
func (idx *index) redirectCompletionOf(obligation ObligationID) (*RecordRef, error) {
	state := idx.redirectStateOf()
	freeze, frozen := state.frozenDuty(obligation)
	if !frozen {
		return nil, nil
	}
	confirmed, ok := state.confirmed[freeze.ask.RedirectID]
	if !ok || confirmed.ask.Stage != RedirectStageS {
		return nil, fmt.Errorf("the duty %q is frozen by the redirect %q and holds no confirmation at S: the directory cannot close it: %w",
			obligation, freeze.ask.RedirectID, ErrFrozen)
	}
	return &confirmed.ref, nil
}

// checkSessionProofOf checks that the session proof a saved completion
// carries is the evidence its confirmation relied on: the terminal
// expectation of a natural end or of a confirmed cancellation, or the
// run_cancelled record of the run the token or the decision settled.
func (idx *index) checkSessionProofOf(confirmed RedirectConfirmedAsk, settledRun string, proof SessionRef, redirectID string) error {
	if proof.Kind == "" || proof.RecordID == "" || proof.PayloadSHA256 == "" {
		return fmt.Errorf("the session proof of the completion of the redirect %q is incomplete: %w", redirectID, ErrRedirectConflict)
	}
	switch confirmed.Origin {
	case RedirectNatural, RedirectCancelledReadOnly:
		if confirmed.TerminalRef == nil {
			return fmt.Errorf("the confirmation of the redirect %q names no terminal: %w", redirectID, ErrRedirectConflict)
		}
		stored, ok := idx.receipts[receiptKey{confirmed.TerminalRef.Op, confirmed.TerminalRef.Step}]
		var expect SessionExpectAsk
		if !ok || decodeCanonicalShape(stored.ask, &expect) != nil {
			return fmt.Errorf("the terminal of the confirmation of the redirect %q is unknown: %w", redirectID, ErrRedirectConflict)
		}
		if proof.Kind != expect.Kind || proof.RecordID != expect.RecordID || proof.PayloadSHA256 != expect.PayloadSHA256 {
			return fmt.Errorf("the session proof names the %s record %q, while the confirmation relied on the %s record %q: %w",
				proof.Kind, proof.RecordID, expect.Kind, expect.RecordID, ErrRedirectConflict)
		}
	case RedirectOriginalCancel, RedirectDecisionCancel:
		if settledRun == "" || proof.Kind != "run_cancelled" || proof.RecordID != settledRun+"-cancel" {
			return fmt.Errorf("the session proof names the %s record %q, while the confirmation settled the run %q: %w",
				proof.Kind, proof.RecordID, settledRun, ErrRedirectConflict)
		}
	}
	return nil
}

// completeRedirect completes the redirect a finish frame closed: the
// stage is D, the freeze is lifted and the pins of the freeze are
// released under the holder key of its own record.
func (idx *index) completeRedirect(freeze redirectFreezeRecord) {
	if state, ok := idx.ext.redirects[freeze.ask.RedirectID]; ok {
		state.Stage, state.Frozen = RedirectStageD, false
	}
	idx.releaseHolder(freeze.ref.Op, "redirect_freeze")
}

// planBoundarySaved publishes a manual save or the save of a switch source.
// It is the only publisher of that boundary: a run start uses the scan
// result instead.
func (idx *index) planBoundarySaved(r record, ask *BoundarySavedAsk, out *BoundarySavedOut) (recordRefs, func(), error) {
	if _, ok := idx.ext.obligations[string(ask.Obligation)]; !ok {
		return recordRefs{}, nil, fmt.Errorf("obligation %q is not open", ask.Obligation)
	}
	if err := boundedList("the verified references", len(ask.VerifiedRefs)); err != nil {
		return recordRefs{}, nil, err
	}
	if err := boundedList("the cleared versions", len(ask.ClearedVersions)); err != nil {
		return recordRefs{}, nil, err
	}
	if err := boundedList("the scan windows", len(ask.ScanWindows)); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.Route == "sourceHead" || ask.RequestRef != nil {
		if ask.RequestRef == nil || ask.ExpectedHead == 0 || len(ask.ScanWindows) == 0 || ask.Image == nil {
			return recordRefs{}, nil, fmt.Errorf("the save of a switch source names its request, its head, its windows and its image")
		}
	}
	if out.Node != 0 && !idx.alive(out.Node) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", out.Node)
	}
	refs := recordRefs{
		Nodes:   compactNodes(out.Node, imageNode(ask.PairedImage), imageNode(ask.Image)),
		Objects: append(observationRoots(&ask.EndObservation), observationRoots(ask.Observation)...),
	}
	return refs, func() {
		idx.releaseHolders("boundary_saved")
		idx.addHolder(r.Op, "boundary_saved", r.Seq, refs, "the boundary save holds its node")
	}, nil
}

// intentKey identifies the intent of one write ordinal of one operation.
func intentKey(op string, ordinal uint64) string {
	return op + "\x00" + fmt.Sprint(ordinal)
}

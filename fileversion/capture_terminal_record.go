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
func (idx *index) planObligationFinish(r record, ask *ObligationFinishAsk, out *ObligationFinishOut) (recordRefs, func(), error) {
	obligation, ok := idx.ext.obligations[string(ask.Obligation)]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("obligation %q is not open", ask.Obligation)
	}
	switch ask.Reason {
	case FinishSaved, FinishSetupNotEstablished, FinishCancelledReadOnlyResume, FinishExplicitDisposition:
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown finish reason %q", ask.Reason)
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
		idx.addHolder(r.Op, "obligation_finish", r.Seq, refs, "the finished obligation holds its node")
	}, nil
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

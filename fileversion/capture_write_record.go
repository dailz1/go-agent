package fileversion

import (
	"fmt"
	"math"
	"slices"
	"time"
)

// The write lane holds the write service, the stop proof, the pending
// branch and the terminal records of a capture.

// captureWriteRecordPlanners maps the kinds of the write lane to their
// validation.
var captureWriteRecordPlanners = map[string]operationPlanner{
	"write_intent":        planOperation((*index).planWriteIntent),
	"actual_write":        planOperation((*index).planActualWrite),
	"stopped":             planOperation((*index).planStopped),
	"backup_line_pending": planOperation((*index).planBackupLinePending),
	"applied":             planOperation((*index).planApplied),
	"obligation_finish":   planOperation((*index).planObligationFinish),
	"boundary_saved":      planOperation((*index).planBoundarySaved),
}

// planWriteIntent pins the old and the candidate object before the live
// mutation. The intent itself claims no installation.
func (idx *index) planWriteIntent(r record, ask *WriteIntentAsk, _ *WriteIntentOut) (recordRefs, func(), error) {
	if err := idx.requireOwnerKind(string(ask.OwnerOp),
		"prepared", "write_plan", "restore_prepared", "dir_identity", "save_intent", "rehome_prepared"); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.Ordinal == 0 {
		return recordRefs{}, nil, fmt.Errorf("the write ordinal is zero")
	}
	if ask.Path == "" {
		return recordRefs{}, nil, fmt.Errorf("the write names no path")
	}
	switch ask.Action {
	case "create", "replace", "delete", "ensureParent":
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown write action %q", ask.Action)
	}
	key := intentKey(string(ask.OwnerOp), ask.Ordinal)
	if _, exists := idx.ext.intents[key]; exists {
		return recordRefs{}, nil, fmt.Errorf("write %d of operation %q is already recorded", ask.Ordinal, ask.OwnerOp)
	}
	if ask.PreviousVerifiedOrdinal != nil && *ask.PreviousVerifiedOrdinal >= ask.Ordinal {
		return recordRefs{}, nil, fmt.Errorf("the previous verified ordinal %d does not precede %d",
			*ask.PreviousVerifiedOrdinal, ask.Ordinal)
	}
	refs := recordRefs{
		Objects: append(fileStateRoots(&ask.ExpectedOld), fileStateRoots(&ask.CandidateNew)...),
	}
	if ask.TempRef != nil {
		refs.Reservations = append(refs.Reservations,
			reservationRef{Class: reservationStage, ID: ask.TempRef.Name})
	}
	return refs, func() {
		idx.ext.intents[key] = &intentState{
			Op:      string(ask.OwnerOp),
			Ordinal: ask.Ordinal,
			Path:    ask.Path,
			Action:  ask.Action,
		}
		idx.addHolder(r.Op, "write_intent", r.Seq, refs, "the intent holds its endpoints")
	}, nil
}

// planActualWrite is the one terminal receipt of a write intent. A verified
// write needs the matched old bytes, a successful mutation, an immediate
// verified readback and a durable directory.
func (idx *index) planActualWrite(r record, ask *ActualWriteAsk, _ *ActualWriteOut) (recordRefs, func(), error) {
	key := intentKey(string(ask.OwnerOp), ask.Ordinal)
	intent, ok := idx.ext.intents[key]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("write %d of operation %q has no intent", ask.Ordinal, ask.OwnerOp)
	}
	if intent.Verified {
		return recordRefs{}, nil, fmt.Errorf("write %d of operation %q already has a receipt", ask.Ordinal, ask.OwnerOp)
	}
	if intent.Path != ask.Path || intent.Action != ask.Action {
		return recordRefs{}, nil, fmt.Errorf("the receipt does not match the intent")
	}
	switch ask.Status {
	case "verified", "notWritten", "indeterminate":
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown write status %q", ask.Status)
	}
	if ask.Status == "verified" {
		if ask.CheckOld != "matched" || ask.MutationResult != "ok" ||
			ask.ReadbackResult != "verified" || ask.DirSyncResult != "ok" {
			return recordRefs{}, nil, fmt.Errorf("a verified write needs a matched comparison, a successful mutation, a verified readback and a durable directory")
		}
		if ask.Action == "delete" && (ask.NewF == nil || ask.NewF.Type != "absent") {
			return recordRefs{}, nil, fmt.Errorf("a verified delete leaves an absent file")
		}
		if ask.Action != "delete" && ask.NewF == nil {
			return recordRefs{}, nil, fmt.Errorf("a verified write names no new state")
		}
	}
	refs := recordRefs{
		Objects: append(fileStateRoots(&ask.OldF), fileStateRoots(ask.NewF)...),
	}
	return refs, func() {
		intent.Verified = ask.Status == "verified"
		idx.addHolder(r.Op, "actual_write", r.Seq, refs, "the receipt holds the proved endpoints")
	}, nil
}

// planStopped records the immutable stop evidence of an operation.
func (idx *index) planStopped(r record, ask *StoppedAsk, _ *StoppedOut) (recordRefs, func(), error) {
	if err := idx.requireOwnerKind(string(ask.OwnerOp),
		"prepared", "restore_prepared", "dir_identity", "obligation_open", "save_intent"); err != nil {
		return recordRefs{}, nil, err
	}
	switch ask.Proof.Disposition {
	case "neverStarted", "joined":
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown stop disposition %q", ask.Proof.Disposition)
	}
	if ask.Proof.Stop.OperationID != "" && ask.Proof.Stop.OperationID != ask.OwnerOp {
		return recordRefs{}, nil, fmt.Errorf("the stop proof belongs to another operation")
	}
	refs := recordRefs{}
	if ask.Proof.ReceiptBlob != "" {
		refs.Objects = append(refs.Objects, ask.Proof.ReceiptBlob)
	}
	return refs, func() {
		idx.addHolder(r.Op, "stopped", r.Seq, refs, "the stop proof holds its receipt")
	}, nil
}

// planBackupLinePending fixes the captured image, the observation and the
// save duty while everything still belongs to the old generation. It
// changes no public line, copy, thread or generation.
func (idx *index) planBackupLinePending(r record, ask *BackupLinePendingAsk, _ *BackupLinePendingOut) (recordRefs, func(), error) {
	if _, ok := idx.ext.obligations[string(ask.Obligation)]; !ok {
		return recordRefs{}, nil, fmt.Errorf("obligation %q is not open", ask.Obligation)
	}
	if err := idx.requireOwnerKind(string(ask.CaptureOp), "prepared", "restore_prepared"); err != nil {
		return recordRefs{}, nil, err
	}
	switch ask.OwnerKind {
	case "capture", "switch":
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown pending owner %q", ask.OwnerKind)
	}
	if ask.SpareLine == 0 {
		return recordRefs{}, nil, fmt.Errorf("the pending branch reserves no spare line")
	}
	// A rollback owns its branch through a switch preparation: its candidate
	// is still a private tree, so the record installs it as the pinned K on
	// the reserved spare line. A capture's K is a node already.
	var candidate *indexNodeState
	var line LineInfo
	if ask.OwnerKind == BackupOwnerSwitch {
		var err error
		if candidate, line, err = idx.rollbackCandidateOf(ask, r.Seq); err != nil {
			return recordRefs{}, nil, err
		}
	}
	refs := recordRefs{
		Nodes: compactNodes(ask.Head, ask.PreImage, ask.K),
		// An empty facts tree roots nothing: an empty name is not an object.
		Objects: append(observationRoots(&ask.Observed), rootHash(ask.ToolFactsTree)...),
		Reservations: []reservationRef{
			{Class: reservationSeat, ID: ask.Copy.CopyID},
		},
	}
	return refs, func() {
		if candidate != nil {
			idx.nodes[candidate.ID] = candidate
			idx.nextNode++
			idx.lines[line.ID] = line
			idx.names[line.Name] = line.ID
			idx.nextLine++
		}
		idx.addHolder(r.Op, "backup_line_pending", r.Seq, refs, "the pending branch holds its images")
	}, nil
}

// rollbackCandidateOf checks the candidate a rollback's pending record
// installs against the preparation that pinned it and builds the node and
// the line the record creates.
//
// The candidate is the pinned image of the preparation: the next node, a
// child of the saved source with the pinned tree, the donor as its origin
// and the rollback's description, installed as the head of the reserved
// spare line. The line is still the next allocation and nobody took its
// ID while the preparation held it.
func (idx *index) rollbackCandidateOf(ask *BackupLinePendingAsk, seq uint64) (*indexNodeState, LineInfo, error) {
	info, ok := idx.ext.records[recordKey(string(ask.CaptureOp), "restore_prepared")]
	if !ok {
		return nil, LineInfo{}, fmt.Errorf("operation %q is not a switch preparation", ask.CaptureOp)
	}
	var prepared RestorePreparedAsk
	var reserved RestorePreparedOut
	if err := idx.receiptInto(info.Op, info.Step, &prepared, &reserved); err != nil {
		return nil, LineInfo{}, err
	}
	c := ask.Candidate
	if c == nil || prepared.ResultI == nil {
		return nil, LineInfo{}, fmt.Errorf("the pending branch of a rollback names no candidate")
	}
	if c.Kind != "new" || c.NodeID != ask.K || ask.K != idx.nextNode || ask.K == math.MaxUint64 {
		return nil, LineInfo{}, fmt.Errorf("the candidate %v is not the next node %v", c.NodeID, idx.nextNode)
	}
	if c.Parent != prepared.P || ask.Head != prepared.P || ask.PreImage != prepared.P || ask.Copy != prepared.SourceC {
		return nil, LineInfo{}, fmt.Errorf("the candidate does not hang on the saved source of the preparation")
	}
	if ask.SpareLine != reserved.SpareLine || idx.nextLine != ask.SpareLine {
		return nil, LineInfo{}, fmt.Errorf("the spare line %v is not the reserved next allocation %v", ask.SpareLine, idx.nextLine)
	}
	if !validRecordHash(c.Tree) || c.Tree != prepared.ResultI.Tree {
		return nil, LineInfo{}, fmt.Errorf("the candidate does not hold the tree the preparation pinned")
	}
	if c.Origin == nil || prepared.ResultI.Origin == nil || c.Origin.NodeID != prepared.ResultI.Origin.NodeID ||
		!slices.Equal(c.Origin.Paths, prepared.ResultI.Origin.Paths) {
		return nil, LineInfo{}, fmt.Errorf("the candidate does not carry the origin the preparation pinned")
	}
	desc, err := captureDesc(c.DescriptionBy, c.DescriptionText)
	if err != nil {
		return nil, LineInfo{}, err
	}
	tree, err := parseHash(c.Tree)
	if err != nil {
		return nil, LineInfo{}, err
	}
	name := captureSpareLineName(ask.CaptureOp)
	if !validLineName(name) || idx.names[name] != 0 {
		return nil, LineInfo{}, fmt.Errorf("the spare line name %q is not free", name)
	}
	state := &indexNodeState{NodeInfo: NodeInfo{
		ID: ask.K, Parent: prepared.P, Line: ask.SpareLine, Named: c.Named,
		Created: time.Unix(0, timeNow().UnixNano()).UTC(),
	}}
	state.Origin = Origin{From: c.Origin.NodeID, Paths: slices.Clone(c.Origin.Paths)}
	state.root = tree
	state.addRevision(seq, desc)
	return state, LineInfo{ID: ask.SpareLine, Name: name, Head: ask.K}, nil
}

// planApplied lands one stopped and unapplied preparation. It installs the
// nodes, advances the selected line, updates the binding and performs the
// transfers in one frame.
func (idx *index) planApplied(r record, ask *AppliedAsk, out *AppliedOut) (recordRefs, func(), error) {
	if err := idx.requireOwnerKind(string(ask.CaptureOp), "prepared", "restore_prepared"); err != nil {
		return recordRefs{}, nil, err
	}
	// A fork owned by a switch preparation ends that switch: its pending
	// holders, its request and its write intents give way to the frame.
	var switchOps []string
	var requestOp string
	if info, ok := idx.ext.records[recordKey(string(ask.CaptureOp), "restore_prepared")]; ok {
		records, err := idx.readSwitchCommitRecords(RecordRef{Seq: info.Seq, Op: info.Op, Step: info.Step})
		if err != nil {
			return recordRefs{}, nil, err
		}
		switchOps, requestOp = idx.switchReleaseOps(records, nil, nil), records.requestOp
	}
	switch ask.Route {
	case "normal", "backup":
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown route %q", ask.Route)
	}
	if err := boundedList("the transfers", len(ask.Transfers)); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.Route == "backup" && (ask.SpareLine == nil || *ask.SpareLine == 0) {
		return recordRefs{}, nil, fmt.Errorf("the backup route names no spare line")
	}
	var chain appliedChain
	if ask.Route == "normal" {
		built, err := idx.appliedChainOf(r, ask, out)
		if err != nil {
			return recordRefs{}, nil, err
		}
		chain = built
	}
	if ask.Route == "backup" {
		built, err := idx.appliedForkChain(r, ask, out)
		if err != nil {
			return recordRefs{}, nil, err
		}
		chain = built
	}
	if out.Node != 0 && !idx.alive(out.Node) && !chain.installs(out.Node) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", out.Node)
	}
	if ask.BindingEffect != nil {
		if copyState, ok := idx.ext.copies[ask.BindingEffect.CopyID]; ok {
			want := copyState.Generation
			if ask.Route == "backup" {
				want++
			}
			if out.Generation != want {
				return recordRefs{}, nil, fmt.Errorf("the generation %d does not follow %d", out.Generation, want)
			}
		}
	}
	if ask.Route == "backup" {
		if ask.BindingEffect == nil {
			return recordRefs{}, nil, fmt.Errorf("the backup route names no binding")
		}
		copyState, ok := idx.ext.copies[ask.BindingEffect.CopyID]
		if !ok {
			return recordRefs{}, nil, fmt.Errorf("the copy %q is not registered", ask.BindingEffect.CopyID)
		}
		if err := checkForkTransfers(idx, ask, copyState, out.Generation); err != nil {
			return recordRefs{}, nil, err
		}
	}
	refs := recordRefs{
		Nodes: compactNodes(ask.Head, ask.PreImage, ask.K, ask.ToolImage.NodeID,
			ask.VisibleImage.NodeID, out.Node),
		Objects: append(append(append(append(observationRoots(&ask.Observed), nodeImageRoots(&ask.ToolImage)...),
			nodeImageRoots(&ask.VisibleImage)...), observationRoots(ask.BoundaryObservation)...),
			rootHash(ask.ToolFactsTree)...),
	}
	if prepared, ok := idx.preparedAskOf(ask.CaptureOp); ok {
		refs.Objects = append(refs.Objects, rootHash(prepared.PreImage.Tree)...)
	}
	return refs, func() {
		for _, node := range chain.nodes {
			idx.nodes[node.id] = node.state
		}
		idx.nextNode += NodeID(len(chain.nodes))
		if chain.head != 0 {
			line := idx.lines[chain.line]
			line.Head = chain.head
			idx.lines[chain.line] = line
		}
		if ask.BindingEffect != nil {
			copyState, ok := idx.ext.copies[ask.BindingEffect.CopyID]
			if ok {
				if ask.Route == "backup" {
					copyState.Generation = out.Generation
				}
				copyState.Line = out.Line
				copyState.Node = out.Node
			}
		}
		if ask.Route == "backup" {
			applyForkTransfers(idx, ask, out)
		}
		idx.ext.transfers = append(idx.ext.transfers, ask.Transfers...)
		idx.releaseHolders("applied")
		for _, op := range switchOps {
			idx.releaseHolder(op)
		}
		if stage := idx.ext.switches[requestOp]; stage != nil {
			stage.Stage = "committed"
		}
		idx.addHolder(r.Op, "applied", r.Seq, refs, "the applied result holds its evidence")
	}, nil
}

package fileversion

import "fmt"

// The load lane holds the pending load of a program, the exchange of the
// credential at the launch gate, the retirement of an attempt and the
// verified save that waits for its paired commit.

// programLoadRecordPlanners maps the kinds of the load lane to their
// validation.
var programLoadRecordPlanners = map[string]operationPlanner{
	"load_intent":    planOperation((*index).planLoadIntent),
	"program_start":  planOperation((*index).planProgramStart),
	"program_retire": planOperation((*index).planProgramRetire),
	"save_verified":  planOperation((*index).planSaveVerified),
	"program_loss":   planOperation((*index).planProgramLoss),
}

// planLoadIntent records a pending load. It pins both sides, the target
// tree and the restore resources while the binding stays the old one.
func (idx *index) planLoadIntent(r record, ask *LoadIntentAsk, _ *LoadIntentOut) (recordRefs, func(), error) {
	restore, err := idx.resolveRef(ask.RestoreRef)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if restore.Kind != "restore_prepared" {
		return recordRefs{}, nil, fmt.Errorf("the load owner is a %s record", restore.Kind)
	}
	if ask.TargetProgram.InstanceID == "" {
		return recordRefs{}, nil, fmt.Errorf("the load names no target program")
	}
	if ask.SourceProgram != nil && ask.SourceProgram.InstanceID == ask.TargetProgram.InstanceID {
		return recordRefs{}, nil, fmt.Errorf("the load reads and writes the same program")
	}
	if ask.TargetV.NodeID != 0 && !idx.alive(ask.TargetV.NodeID) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", ask.TargetV.NodeID)
	}
	if err := checkLoadCredential(idx, ask); err != nil {
		return recordRefs{}, nil, err
	}
	refs := recordRefs{
		Nodes:   compactNodes(ask.TargetV.NodeID, ask.SourceV.NodeID),
		Objects: rootHash(ask.ExpectedTree),
	}
	return refs, func() {
		idx.ext.credentials[ask.Credential.CredentialID] = string(ask.AttemptOp)
		idx.addHolder(r.Op, "load_intent", r.Seq, refs, "the pending load holds both sides")
	}, nil
}

// planProgramStart exchanges the credential at the launch gate of the
// adapter. The consumption is marked before any side effect of the program.
func (idx *index) planProgramStart(r record, ask *ProgramStartAsk, _ *ProgramStartOut) (recordRefs, func(), error) {
	if err := idx.requireOwnerKind(string(ask.AttemptOp), "save_intent", "load_intent"); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.CredentialID == "" || ask.ArmID == "" {
		return recordRefs{}, nil, fmt.Errorf("the start names no credential or arm")
	}
	switch ask.Action {
	case "save", "load":
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown program action %q", ask.Action)
	}
	return recordRefs{}, func() {
		idx.addHolder(r.Op, "program_start", r.Seq, recordRefs{}, "the started attempt holds no reference")
	}, nil
}

// planProgramRetire retires an unused credential, or an attempt that was
// consumed and whose proof was sealed and drained.
func (idx *index) planProgramRetire(r record, ask *ProgramRetireAsk, _ *ProgramRetireOut) (recordRefs, func(), error) {
	if err := idx.requireOwnerKind(string(ask.AttemptOp), "program_start"); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.Reason == "" {
		return recordRefs{}, nil, fmt.Errorf("the retirement names no reason")
	}
	return recordRefs{}, func() {
		idx.addHolder(r.Op, "program_retire", r.Seq, recordRefs{}, "the retired attempt holds no reference")
	}, nil
}

// planSaveVerified installs the verified tree and the receipts of a save.
// It publishes no node and clears no dirty version.
func (idx *index) planSaveVerified(r record, ask *SaveVerifiedAsk, _ *SaveVerifiedOut) (recordRefs, func(), error) {
	if err := idx.requireOwnerKind(string(ask.AttemptOp), "save_intent"); err != nil {
		return recordRefs{}, nil, err
	}
	if err := boundedList("the write receipts", len(ask.WriteReceiptRefs)); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.ReceiptBlob == "" || ask.ProgramTree == "" {
		return recordRefs{}, nil, fmt.Errorf("the verified save names no receipt or tree")
	}
	refs := recordRefs{
		Objects: append(rootHash(ask.ReceiptBlob), rootHash(ask.ProgramTree)...),
	}
	return refs, func() {
		idx.addHolder(r.Op, "save_verified", r.Seq, refs, "the verified save holds its tree")
	}, nil
}

// planProgramLoss records the loss the user accepted. The evidence is the
// content object the tree of the program points at.
func (idx *index) planProgramLoss(r record, ask *ProgramLossAsk, _ *ProgramLossOut) (recordRefs, func(), error) {
	if err := idx.requireOwnerKind(string(ask.AttemptOp), "save_verified", "load_intent"); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.Reason == "" || ask.DecisionID == "" {
		return recordRefs{}, nil, fmt.Errorf("the loss names no reason or decision")
	}
	refs := recordRefs{Objects: rootHash(ask.ContentRef)}
	return refs, func() {
		idx.addHolder(r.Op, "program_loss", r.Seq, refs, "the lost content waits for its release")
	}, nil
}

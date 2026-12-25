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
	if err := idx.checkOwnerRecordLive(restore); err != nil {
		return recordRefs{}, nil, err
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
	if err := idx.checkOwnerLive(string(ask.AttemptOp), "save_intent", "load_intent"); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.CredentialID == "" || ask.ArmID == "" {
		return recordRefs{}, nil, fmt.Errorf("the start names no credential or arm")
	}
	intent, err := idx.intentOf(string(ask.AttemptOp))
	if err != nil {
		return recordRefs{}, nil, err
	}
	// The credential of an attempt is the one its own intent issued: an
	// attempt never starts with the credential of another one.
	if ask.CredentialID != intent.credential.CredentialID {
		return recordRefs{}, nil, fmt.Errorf("the start names the credential %q, the intent issued %q: %w",
			ask.CredentialID, intent.credential.CredentialID, ErrProgramReceiptMismatch)
	}
	if intent.credential.OperationID != intent.attemptOp {
		return recordRefs{}, nil, fmt.Errorf("the credential %q names the attempt %q, the intent issued it for %q: %w",
			intent.credential.CredentialID, intent.credential.OperationID, intent.attemptOp,
			ErrProgramReceiptMismatch)
	}
	if intent.owner != ask.IssuedOwner {
		return recordRefs{}, nil, fmt.Errorf("the start names the holder %q, the intent was opened for %q: %w",
			ask.IssuedOwner.HolderID, intent.owner.HolderID, ErrInvalid)
	}
	if intent.copy != ask.Copy {
		return recordRefs{}, nil, fmt.Errorf("the start names the copy %q, the intent was opened for %q: %w",
			ask.Copy.CopyID, intent.copy.CopyID, ErrInvalid)
	}
	// The action of the start is the one the intent asked for.
	switch ask.Action {
	case "export", "inPlace":
		if intent.mode != ask.Action {
			return recordRefs{}, nil, fmt.Errorf("the start asks for %q, the intent is a %q save: %w",
				ask.Action, intent.mode, ErrInvalid)
		}
	case "load":
		if intent.mode != "load" {
			return recordRefs{}, nil, fmt.Errorf("the start asks for a load, the intent is a %q save: %w",
				intent.mode, ErrInvalid)
		}
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown program action %q", ask.Action)
	}
	// A credential is redeemed once. A second start, a replayed receipt
	// and a start after the retirement are all refused.
	if consumed, ok := idx.ext.consumed[ask.CredentialID]; ok {
		return recordRefs{}, nil, fmt.Errorf("the credential %q was redeemed by the attempt %q: %w",
			ask.CredentialID, consumed, ErrInvalid)
	}
	if retired, ok := idx.ext.retired[ask.CredentialID]; ok {
		return recordRefs{}, nil, fmt.Errorf("the credential %q was retired by the attempt %q: %w",
			ask.CredentialID, retired, ErrInvalid)
	}
	return recordRefs{}, func() {
		idx.ext.consumed[ask.CredentialID] = string(ask.AttemptOp)
		idx.addHolder(r.Op, "program_start", r.Seq, recordRefs{}, "the started attempt holds no reference")
	}, nil
}

// planProgramRetire retires an unused credential, or an attempt that was
// consumed and whose proof was sealed and drained.
func (idx *index) planProgramRetire(r record, ask *ProgramRetireAsk, _ *ProgramRetireOut) (recordRefs, func(), error) {
	if err := idx.requireOwnerKind(string(ask.AttemptOp), "program_start", "save_intent", "load_intent"); err != nil {
		return recordRefs{}, nil, err
	}
	switch ask.Reason {
	case programRetireNeverStarted, programRetireFailedStopped, programRetireSuperseded:
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown retirement reason %q", ask.Reason)
	}
	if ask.CredentialID == "" {
		return recordRefs{}, nil, fmt.Errorf("the retirement names no credential")
	}
	if retired, ok := idx.ext.retired[ask.CredentialID]; ok {
		return recordRefs{}, nil, fmt.Errorf("the credential %q was retired by the attempt %q: %w",
			ask.CredentialID, retired, ErrInvalid)
	}
	intent, err := idx.retirementIntent(string(ask.AttemptOp))
	if err != nil {
		return recordRefs{}, nil, err
	}
	// The retirement compares the credential with the one of the attempt
	// it retires.
	if intent.credential.CredentialID != ask.CredentialID {
		return recordRefs{}, nil, fmt.Errorf("the retirement names the credential %q, the attempt issued %q: %w",
			ask.CredentialID, intent.credential.CredentialID, ErrProgramReceiptMismatch)
	}
	consumed, redeemed := idx.ext.consumed[ask.CredentialID]
	if redeemed {
		// A consumed attempt retires only with a sealed and drained
		// proof: the writers of the program stopped and the write set
		// was drained.
		if ask.ProofRef == nil {
			return recordRefs{}, nil, fmt.Errorf("the redeemed attempt %q retires without a stop proof: %w",
				consumed, ErrStopUnconfirmed)
		}
		if err := idx.checkDrainedProof(*ask.ProofRef); err != nil {
			return recordRefs{}, nil, err
		}
	} else if ask.Reason == programRetireFailedStopped {
		return recordRefs{}, nil, fmt.Errorf("the attempt %q never ran, it cannot have failed stopped: %w",
			ask.CredentialID, ErrInvalid)
	}
	return recordRefs{}, func() {
		idx.ext.retired[ask.CredentialID] = string(ask.AttemptOp)
		idx.addHolder(r.Op, "program_retire", r.Seq, recordRefs{}, "the retired attempt holds no reference")
	}, nil
}

// retirementIntent returns the intent whose credential an attempt retires.
//
// A retirement names the operation that owns the attempt: the start that
// redeemed the credential, or the intent that issued it when the
// credential was never redeemed.
func (idx *index) retirementIntent(op string) (programIntent, error) {
	if r, ok := idx.receipts[receiptKey{op, "program_start"}]; ok {
		var ask ProgramStartAsk
		if err := decodeCanonicalShape(r.ask, &ask); err != nil {
			return programIntent{}, err
		}
		return idx.intentOf(string(ask.AttemptOp))
	}
	return idx.intentOf(op)
}

// checkDrainedProof checks the stop proof of a retired attempt.
//
// The proof must be a stop record whose writers were joined and whose
// seal names the drained write set. A proof of another kind, an unjoined
// disposition and a missing seal are all refused.
func (idx *index) checkDrainedProof(ref RecordRef) error {
	info, err := idx.resolveRef(ref)
	if err != nil {
		return fmt.Errorf("the stop proof is unknown: %w: %w", err, ErrStopUnconfirmed)
	}
	if info.Kind != "stopped" {
		return fmt.Errorf("the stop proof is a %s record: %w", info.Kind, ErrStopUnconfirmed)
	}
	r, ok := idx.receipts[receiptKey{ref.Op, ref.Step}]
	if !ok {
		return fmt.Errorf("the stop proof is unknown: %w", ErrStopUnconfirmed)
	}
	var ask StoppedAsk
	if err := decodeCanonicalShape(r.ask, &ask); err != nil {
		return err
	}
	if ask.Proof.Disposition != "joined" {
		return fmt.Errorf("the stop proof has the disposition %q: %w", ask.Proof.Disposition, ErrStopUnconfirmed)
	}
	if ask.Proof.SealID == "" {
		return fmt.Errorf("the stop proof names no seal: %w", ErrStopUnconfirmed)
	}
	return nil
}

// checkVerifiedWrite checks one write receipt of an in-place save.
//
// The receipt must be the receipt of a write that was verified: the
// comparison matched, the mutation succeeded, the installation was read
// back and the directory was synced.
func (idx *index) checkVerifiedWrite(ref RecordRef) error {
	info, err := idx.resolveRef(ref)
	if err != nil {
		return fmt.Errorf("the write receipt is unknown: %w: %w", err, ErrSaveUnconfirmed)
	}
	if info.Kind != "actual_write" {
		return fmt.Errorf("the write receipt is a %s record: %w", info.Kind, ErrSaveUnconfirmed)
	}
	r, ok := idx.receipts[receiptKey{ref.Op, ref.Step}]
	if !ok {
		return fmt.Errorf("the write receipt is unknown: %w", ErrSaveUnconfirmed)
	}
	var ask ActualWriteAsk
	if err := decodeCanonicalShape(r.ask, &ask); err != nil {
		return err
	}
	if ask.Status != "verified" {
		return fmt.Errorf("the write of %q is %q: %w", ask.Path, ask.Status, ErrSaveUnconfirmed)
	}
	return nil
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
	intent, err := idx.intentOf(string(ask.AttemptOp))
	if err != nil {
		return recordRefs{}, nil, err
	}
	// The verified save answers the attempt the intent issued, and the
	// holder that owns it.
	if !sameProgramIdentity(ask.Credential, intent.credential) {
		return recordRefs{}, nil, fmt.Errorf("the verified save names another attempt than the intent issued: %w",
			ErrProgramIdentityMismatch)
	}
	if ask.Owner != intent.owner {
		return recordRefs{}, nil, fmt.Errorf("the verified save names the holder %q, the intent was opened for %q: %w",
			ask.Owner.HolderID, intent.owner.HolderID, ErrInvalid)
	}
	// The writers of the program must be proven to have stopped.
	if err := idx.checkDrainedProof(ask.ProofRef); err != nil {
		return recordRefs{}, nil, err
	}
	// An in-place save is only verified when its approved paths were
	// written and verified one by one.
	if intent.mode == "inPlace" {
		if len(ask.WriteReceiptRefs) == 0 {
			return recordRefs{}, nil, fmt.Errorf("the in-place save has no verified write: %w", ErrSaveUnconfirmed)
		}
		for _, ref := range ask.WriteReceiptRefs {
			if err := idx.checkVerifiedWrite(ref); err != nil {
				return recordRefs{}, nil, err
			}
		}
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
	if err := idx.requireOwnerKind(string(ask.AttemptOp), "save_verified", "load_intent", "save_intent"); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.Reason == "" || ask.DecisionID == "" {
		return recordRefs{}, nil, fmt.Errorf("the loss names no reason or decision")
	}
	if err := boundedList("the abandoned versions", len(ask.Versions)); err != nil {
		return recordRefs{}, nil, err
	}
	if err := boundedList("the retained pre-images", len(ask.JRefs)); err != nil {
		return recordRefs{}, nil, err
	}
	if err := boundedList("the stop proofs", len(ask.StopRefs)); err != nil {
		return recordRefs{}, nil, err
	}
	program, ok := idx.programOfCredential(ask.CredentialID)
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("the credential %q was never issued", ask.CredentialID)
	}
	obligation, ok := idx.ext.obligations[string(ask.Obligation)]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("obligation %q is not open", ask.Obligation)
	}
	// The versions the decision abandons are the ones the program carried
	// and the duty still holds dirty.
	for _, version := range ask.Versions {
		if !obligation.Dirty[version] {
			return recordRefs{}, nil, fmt.Errorf("the version %d of the duty is not dirty", version)
		}
		if !program.Outstanding[version] {
			return recordRefs{}, nil, fmt.Errorf("the version %d of the program is not outstanding", version)
		}
	}
	// The writers of the program are proven to have stopped before
	// versions are abandoned.
	if len(ask.Versions) > 0 {
		if len(ask.StopRefs) == 0 {
			return recordRefs{}, nil, fmt.Errorf("the loss abandons %d versions without a stop proof: %w",
				len(ask.Versions), ErrStopUnconfirmed)
		}
		for _, ref := range ask.StopRefs {
			if err := idx.checkDrainedProof(ref); err != nil {
				return recordRefs{}, nil, err
			}
		}
	}
	refs := recordRefs{Objects: rootHash(ask.ContentRef)}
	return refs, func() {
		for _, version := range ask.Versions {
			program.Abandoned[version] = true
		}
		program.ResidentLoaded = false
		idx.addHolder(r.Op, "program_loss", r.Seq, refs, "the lost content waits for its release")
	}, nil
}

// programOfCredential returns the program a credential was issued for.
//
// The credential names one attempt of one program, so the program of the
// attempt is the program the loss is about.
func (idx *index) programOfCredential(credentialID string) (*programState, bool) {
	for key, r := range idx.receipts {
		switch key.step {
		case "save_intent":
			var ask SaveIntentAsk
			if err := decodeCanonicalShape(r.ask, &ask); err != nil {
				continue
			}
			if ask.Credential.CredentialID != credentialID {
				continue
			}
			program, ok := idx.ext.programs[ask.Program.InstanceID]
			return program, ok
		case "load_intent":
			var ask LoadIntentAsk
			if err := decodeCanonicalShape(r.ask, &ask); err != nil {
				continue
			}
			if ask.Credential.CredentialID != credentialID {
				continue
			}
			program, ok := idx.ext.programs[ask.TargetProgram.InstanceID]
			return program, ok
		}
	}
	return nil, false
}

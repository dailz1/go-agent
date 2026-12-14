package fileversion

import (
	"context"
	"fmt"
)

// The managed load of a resident program.
//
// A load moves a resident program from the source it holds to the target
// it must hold. Four facts hold on the path.
//
// The intent is durable before the program is asked to do anything. The
// load_intent record names the source, the target, the instance and the
// tree, it pins both sides with the target tree and the restore resources,
// and it leaves the binding where it is. A crash after the intent leaves
// both endpoints retrievable.
//
// The load is skipped only when the live status proves it. The intended
// instance must hold the intended engineering project, must hold the
// verified target tree, must hold no unsaved change, and the ledger must
// hold no dirt and no pending writer that contradicts it. Files on the
// disk that look like the target prove nothing, and the status of another
// instance is no proof at all.
//
// The credential is redeemed once, before the program loads. A second
// redemption, a replayed receipt and a start after the retirement are
// refused.
//
// The evidence of a load is what the committer installs: the echoed
// credential, the instance and the engineering project that were actually
// open, the content hash this side verified against the locally read
// target bytes, and the proof that the writers stopped. The binding, the
// generation, the load evidence and the notice are committed by the
// switch lane in one frame, and the target is published only after that
// frame.

// The methods a managed load can use.
const (
	// programLoadLoaded is a load that redeemed the credential and loaded
	// the target into the program.
	programLoadLoaded = "loaded"

	// programLoadAlreadyOpen is a load that skipped the call: the live
	// status proved that the intended instance already holds the target.
	programLoadAlreadyOpen = "alreadyOpen"
)

// programLoadAction is the action a load reports in its receipt.
const programLoadAction = "load"

// ManagedLoadRequest is one managed load of a resident program.
//
// The request names the duty that owns the load, the program that is
// loaded, the adapter that loads it and the restore preparation of the
// switch lane. The exact file plan of the switch travels with it, and the
// target bytes are read back from the store before the program is asked
// for anything.
type ManagedLoadRequest struct {
	// Obligation names the duty that owns the load.
	Obligation ObligationID

	// LoadOp names the load operation. It owns the intent of the attempt.
	LoadOp OperationID

	// ParentSwitchOp names the switch operation the load belongs to.
	ParentSwitchOp OperationID

	// AttemptOp names this attempt of the load. A new attempt needs a
	// new operation ID and a new credential.
	AttemptOp OperationID

	// Owner is the holder of the seat that loads.
	Owner Owner

	// Copy is the copy the load acts on. The binding stays on it until
	// the switch lane commits the new one.
	Copy CopyState

	// SourceV is the pinned version of the source.
	SourceV VersionRef

	// SourceProgram is the resident program of the source slot. It is
	// empty when the load targets that very program: the source slot and
	// the target slot are then the same instance.
	SourceProgram *Program

	// SourceHigh is the high water of the dirty versions of the source
	// slot.
	SourceHigh uint64

	// SourceSavedThrough is the mark the saves of the source slot
	// reached.
	SourceSavedThrough uint64

	// TargetC is the copy of the target.
	TargetC CopyState

	// TargetV is the version of the target.
	TargetV VersionRef

	// TargetProgram is the resident program that will hold the target.
	TargetProgram Program

	// ExpectedTree is the content hash the program must hold after the
	// load.
	ExpectedTree string

	// Plan is the exact file plan of the switch: one row per path of the
	// target, with the image the target holds.
	Plan []PlanRow

	// Writes are the durable receipts of the materialization. Every one
	// of them must be a verified write: the workspace file and its
	// directory chain are synced.
	Writes []RecordRef

	// Adapter is the program itself.
	Adapter ProgramAdapter

	// RestoreRef names the restore preparation of the switch lane. The
	// preparation carries the sealed plan and the program requirement
	// the load answers.
	RestoreRef RecordRef

	// Proof is the stop proof of the writers of the program.
	Proof RecordRef
}

// LoadEvidence is the verified result of one managed load.
//
// The evidence is what the committer installs in the binding frame: the
// credential the attempt redeemed, the method the load used, the content
// hash this side verified against the locally read target bytes and the
// revision of the instance state.
//
// The receipt or the live status is handed over as bytes. The committer
// publishes them with the frame that roots them, so the object the
// binding names is the object this side produced.
type LoadEvidence struct {
	// Load is the evidence the binding frame carries.
	Load ProgramLoad

	// Receipt is the receipt of the load. It is nil when the target was
	// already open.
	Receipt *LoadReceipt

	// Status is the live status that proved an already open target. It is
	// nil after a load.
	Status *ProgramStatus

	// Blob is the canonical bytes of the receipt or of the status. The
	// content ID of these bytes is Load.ReceiptOrStatusBlob.
	Blob []byte
}

// LoadProgram loads a resident program under the managed path.
//
// The intent of the attempt is committed before the program is asked
// anything: a crash after it leaves both endpoints retrievable, and the
// binding stays at the source until the switch lane commits the new one.
//
// The live status decides whether the load runs at all. It runs only when
// the status does not prove that the intended instance already holds the
// verified target tree without unsaved changes, and when the ledger holds
// no dirt and no pending writer that contradicts it.
//
// The receipt is checked against the locally read target bytes, and the
// evidence is handed to the committer: this side does not commit the
// binding.
func (s *Seat) LoadProgram(ctx context.Context, req ManagedLoadRequest) (LoadEvidence, error) {
	w := s.workspace
	if w == nil {
		return LoadEvidence{}, fmt.Errorf("fileversion: the seat holds no workspace: %w", ErrInvalid)
	}
	if req.Adapter == nil {
		return LoadEvidence{}, fmt.Errorf("fileversion: the load names no adapter: %w", ErrInvalid)
	}
	if req.LoadOp == "" || req.AttemptOp == "" {
		return LoadEvidence{}, fmt.Errorf("fileversion: the load names no attempt or no load operation: %w", ErrInvalid)
	}
	if req.TargetProgram.InstanceID == "" || req.TargetProgram.EngineeringProjectID == "" {
		return LoadEvidence{}, fmt.Errorf("fileversion: the load names no target program: %w", ErrInvalid)
	}
	if req.ExpectedTree == "" {
		return LoadEvidence{}, fmt.Errorf("fileversion: the load names no expected tree: %w", ErrInvalid)
	}
	// The intent is committed before the adapter sees anything.
	credential, intent, err := w.beginProgramLoad(ctx, req)
	if err != nil {
		return LoadEvidence{}, err
	}
	// The target bytes are read locally and the tree is rebuilt: the
	// program must report exactly this hash.
	tree, err := w.verifyLoadTarget(ctx, req)
	if err != nil {
		return LoadEvidence{}, err
	}
	// The live status is asked outside the project lock. A slow program
	// is never waited for under it.
	proven, status, err := w.proveLoadTarget(ctx, req, credential, tree)
	if err != nil {
		return LoadEvidence{}, err
	}
	if proven {
		return w.loadEvidence(ctx, req, credential, intent, programLoadAlreadyOpen, tree, nil, &status)
	}
	// The credential is redeemed once, before any side effect of the
	// program. A second redemption, a replayed receipt and a start after
	// the retirement are refused.
	started, err := s.StartProgram(ctx, ProgramStartRequest{
		Obligation: req.Obligation,
		IntentOp:   req.LoadOp,
		Credential: credential,
		Owner:      req.Owner,
		Copy:       req.Copy,
		Action:     programLoadAction,
		ArmID:      string(req.AttemptOp) + ":arm",
	})
	if err != nil {
		return LoadEvidence{}, err
	}
	if !started.Started {
		return LoadEvidence{}, fmt.Errorf("fileversion: the attempt %q was already redeemed: %w",
			req.AttemptOp, ErrInvalid)
	}
	receipt, err := req.Adapter.Load(ctx, LoadRequest{Credential: credential})
	if err != nil {
		return LoadEvidence{}, fmt.Errorf("fileversion: the program did not load: %w", err)
	}
	checked, err := checkLoadReceipt(receipt, credential, tree)
	if err != nil {
		return LoadEvidence{}, err
	}
	return w.loadEvidence(ctx, req, credential, intent, programLoadLoaded, tree, &checked, nil)
}

// beginProgramLoad commits the intent of one load.
//
// The intent is committed before the adapter gets its credential: the
// pinned source, the restore preparation and the target must agree, the
// source must hold no unresolved dirt, the writers must be stopped, and
// the workspace writes of the materialization must be durable. The
// credential names the intended instance and engineering project, the
// target node and the expected tree.
func (w *Workspace) beginProgramLoad(ctx context.Context, req ManagedLoadRequest) (ProgramCredential, RecordRef, error) {
	var credential ProgramCredential
	var intent RecordRef
	err := w.withProject(ctx, func(idx *index) error {
		duty, ok := idx.ext.obligations[string(req.Obligation)]
		if !ok {
			return fmt.Errorf("fileversion: the duty %q is not open: %w", req.Obligation, ErrNotFound)
		}
		if duty.RunNo == 0 {
			return fmt.Errorf("fileversion: the duty %q has no host run number: %w", req.Obligation, ErrInvalid)
		}
		state, ok := idx.ext.copies[req.Copy.CopyID]
		if !ok {
			return fmt.Errorf("fileversion: the copy %q is not registered: %w", req.Copy.CopyID, ErrNotFound)
		}
		if state.Generation != req.Copy.Generation {
			return fmt.Errorf("fileversion: the copy %q is at the generation %d, not %d: %w",
				req.Copy.CopyID, state.Generation, req.Copy.Generation, ErrProgramIdentityMismatch)
		}
		// The instance that will hold the target must be attached to the
		// copy the load acts on. A load never redirects a program into
		// another directory.
		target, ok := idx.ext.programs[req.TargetProgram.InstanceID]
		if !ok {
			return fmt.Errorf("fileversion: the program instance %q is not attached: %w",
				req.TargetProgram.InstanceID, ErrNotFound)
		}
		if target.EngineeringProjectID != req.TargetProgram.EngineeringProjectID {
			return fmt.Errorf("fileversion: the program instance %q holds the engineering project %q, not %q: %w",
				target.InstanceID, target.EngineeringProjectID, req.TargetProgram.EngineeringProjectID,
				ErrProgramIdentityMismatch)
		}
		if target.Copy.CopyID != req.Copy.CopyID {
			return fmt.Errorf("fileversion: the program instance %q holds the copy %q, not %q: %w",
				target.InstanceID, target.Copy.CopyID, req.Copy.CopyID, ErrProgramIdentityMismatch)
		}
		if req.TargetC.CopyID != req.Copy.CopyID {
			return fmt.Errorf("fileversion: the target holds the copy %q, the load acts on %q: %w",
				req.TargetC.CopyID, req.Copy.CopyID, ErrProgramIdentityMismatch)
		}
		// The source slot is compared separately from the target slot, so
		// a load of another engineering project cannot discard it.
		source := target
		if req.SourceProgram != nil {
			other, ok := idx.ext.programs[req.SourceProgram.InstanceID]
			if !ok {
				return fmt.Errorf("fileversion: the program instance %q is not attached: %w",
					req.SourceProgram.InstanceID, ErrNotFound)
			}
			if other.EngineeringProjectID != req.SourceProgram.EngineeringProjectID {
				return fmt.Errorf("fileversion: the program instance %q holds the engineering project %q, not %q: %w",
					other.InstanceID, other.EngineeringProjectID, req.SourceProgram.EngineeringProjectID,
					ErrProgramIdentityMismatch)
			}
			if other.InstanceID == target.InstanceID {
				return fmt.Errorf("fileversion: the load reads and writes the program %q: %w",
					other.InstanceID, ErrInvalid)
			}
			source = other
		}
		// The source must hold no unresolved dirt: the load replaces what
		// the program holds.
		if err := checkProgramDirt(source, req.SourceHigh, req.SourceSavedThrough); err != nil {
			return err
		}
		// The pinned source must be alive: the intent pins it.
		if req.SourceV.NodeID != 0 && !idx.alive(req.SourceV.NodeID) {
			return fmt.Errorf("fileversion: the source node %v is not alive: %w",
				req.SourceV.NodeID, ErrNotFound)
		}
		// The instance that receives the target must hold no dirt either.
		if err := checkProgramNoDirt(target); err != nil {
			return err
		}
		// The writers must be stopped before the program is asked to load.
		if err := idx.checkDrainedProof(req.Proof); err != nil {
			return err
		}
		// The preparation of the switch lane must require this load.
		if err := idx.checkLoadRequirement(req); err != nil {
			return err
		}
		// The workspace writes of the materialization must be durable: the
		// program loads the bytes the switch put there.
		if err := idx.checkLoadWrites(req); err != nil {
			return err
		}
		targetNode := req.TargetV.NodeID
		credential = ProgramCredential{
			CredentialID: string(req.AttemptOp) + ":credential",
			Project:      w.project,
			Copy:         req.Copy,
			HostRunNo:    duty.RunNo,
			OperationID:  req.AttemptOp,
			Program:      req.TargetProgram,
			DirtyVersion: 0,
			TargetNode:   &targetNode,
			ExpectedHash: req.ExpectedTree,
		}
		ask := &LoadIntentAsk{
			Project: w.project, Obligation: req.Obligation,
			ParentSwitchOp: req.ParentSwitchOp, AttemptOp: req.AttemptOp,
			Owner: req.Owner, Copy: req.Copy,
			SourceV:            req.SourceV,
			SourceProgram:      req.SourceProgram,
			SourceHigh:         req.SourceHigh,
			SourceSavedThrough: req.SourceSavedThrough,
			TargetC:            req.TargetC,
			TargetV:            req.TargetV,
			TargetProgram:      req.TargetProgram,
			ExpectedTree:       req.ExpectedTree,
			Credential:         credential,
			RestoreRef:         req.RestoreRef,
		}
		if _, err := w.appendProgramRecord(req.LoadOp, ask,
			&LoadIntentOut{AtUTCns: timeNow().UnixNano()}, nil); err != nil {
			return err
		}
		info, ok := idx.ext.records[recordKey(string(req.LoadOp), "load_intent")]
		if !ok {
			return fmt.Errorf("fileversion: the load intent of %q is not in the log: %w",
				req.LoadOp, ErrInvalid)
		}
		intent = RecordRef{Seq: info.Seq, Op: string(req.LoadOp), Step: "load_intent"}
		return nil
	})
	if err != nil {
		return ProgramCredential{}, RecordRef{}, err
	}
	return credential, intent, nil
}

// checkProgramDirt refuses a program that holds unresolved dirt.
//
// The load replaces what the program holds, so a version that no save
// reached is a version the load would discard. The interval the caller
// names must be the interval the program carries.
func checkProgramDirt(program *programState, high, savedThrough uint64) error {
	if program.High != high || program.SavedThrough != savedThrough {
		return fmt.Errorf("the program %q carries the versions %d to %d, not %d to %d: %w",
			program.InstanceID, program.SavedThrough, program.High, savedThrough, high,
			ErrDirtyVersionChanged)
	}
	return checkProgramNoDirt(program)
}

// checkProgramNoDirt refuses a program that holds unresolved dirt.
//
// A version that no save reached is a version the load would discard: the
// load replaces what the program holds. The check is read at the moment of
// the decision, not at the moment of the intent: the live status is asked
// outside the project lock, so a dirty version may be admitted while it is
// asked.
func checkProgramNoDirt(program *programState) error {
	if program.High != program.SavedThrough || len(program.Outstanding) > 0 {
		return fmt.Errorf("the program %q holds %d unresolved dirty versions: %w",
			program.InstanceID, len(program.Outstanding), ErrLoadUnconfirmed)
	}
	return nil
}

// checkLoadRequirement verifies that the preparation of the switch lane
// requires this load.
//
// The preparation names the program requirement: the operation that must
// have loaded the target, the target and the content hash it must hold.
// A preparation that requires another load does not authorize this one.
func (idx *index) checkLoadRequirement(req ManagedLoadRequest) error {
	info, err := idx.resolveRef(req.RestoreRef)
	if err != nil {
		return fmt.Errorf("fileversion: the restore preparation is unknown: %w: %w", err, ErrNotFound)
	}
	if info.Kind != "restore_prepared" {
		return fmt.Errorf("fileversion: the restore preparation is a %s record: %w", info.Kind, ErrInvalid)
	}
	r, ok := idx.receipts[receiptKey{req.RestoreRef.Op, req.RestoreRef.Step}]
	if !ok {
		return fmt.Errorf("fileversion: the restore preparation is unknown: %w", ErrNotFound)
	}
	var ask RestorePreparedAsk
	if err := decodeCanonicalShape(r.ask, &ask); err != nil {
		return err
	}
	if ask.ProgramRequirement == nil {
		return fmt.Errorf("fileversion: the preparation requires no program load: %w", ErrInvalid)
	}
	if ask.ProgramRequirement.OperationID != req.LoadOp {
		return fmt.Errorf("fileversion: the preparation requires the load %q, not %q: %w",
			ask.ProgramRequirement.OperationID, req.LoadOp, ErrProgramIdentityMismatch)
	}
	if ask.ProgramRequirement.Hash != req.ExpectedTree {
		return fmt.Errorf("fileversion: the preparation requires the hash %q, the load names %q: %w",
			ask.ProgramRequirement.Hash, req.ExpectedTree, ErrProgramReceiptMismatch)
	}
	if ask.ProgramRequirement.Target != req.TargetProgram.InstanceID &&
		ask.ProgramRequirement.Target != req.TargetProgram.EngineeringProjectID {
		return fmt.Errorf("fileversion: the preparation requires the target %q, the load names %q: %w",
			ask.ProgramRequirement.Target, req.TargetProgram.InstanceID, ErrProgramIdentityMismatch)
	}
	return nil
}

// checkLoadWrites verifies the durable receipts of the materialization.
//
// The program loads the bytes the switch put into the workspace. Every
// write of the materialization must be a verified write: the comparison
// matched, the mutation succeeded, the installation was read back and the
// directory chain was synced. A write that is not verified leaves the
// workspace unproven, and the load is refused.
func (idx *index) checkLoadWrites(req ManagedLoadRequest) error {
	if err := boundedList("the writes of the load", len(req.Writes)); err != nil {
		return err
	}
	for _, ref := range req.Writes {
		if err := idx.checkVerifiedWrite(ref); err != nil {
			return err
		}
	}
	return nil
}

// verifyLoadTarget reads the target bytes locally and rebuilds the tree.
//
// The program must hold exactly the bytes of the target. This side reads
// the file list of the target node out of the store, reads every content
// object back and rebuilds the tree of the files. The tree must be the
// expected hash of the intent, and the plan of the switch must describe
// exactly these files.
func (w *Workspace) verifyLoadTarget(ctx context.Context, req ManagedLoadRequest) (string, error) {
	entries, err := w.store.Manifest(ctx, req.TargetV.NodeID)
	if err != nil {
		return "", err
	}
	local := make([]ProgramFile, 0, len(entries))
	for _, entry := range entries {
		local = append(local, ProgramFile{
			Path:      entry.Path,
			Size:      entry.Size,
			Mode:      entry.Mode,
			ContentID: entry.Hash.String(),
		})
	}
	// The bytes are read back: a tree that names an object that is not
	// there proves nothing.
	for _, file := range local {
		data, err := w.captureBlob(file.ContentID)
		if err != nil {
			return "", err
		}
		if contentIDOf(data) != file.ContentID {
			return "", fmt.Errorf("fileversion: the content object %s does not match its bytes: %w",
				file.ContentID, ErrCorruptObject)
		}
	}
	objects, err := programTreeObjects(local)
	if err != nil {
		return "", err
	}
	tree := objects[0].Hash.String()
	if tree != req.ExpectedTree {
		return "", fmt.Errorf("fileversion: the target holds the tree %q, the load expects %q: %w",
			tree, req.ExpectedTree, ErrLoadUnconfirmed)
	}
	// The plan of the switch must describe exactly these files.
	planned, err := planTargetFiles(req.Plan)
	if err != nil {
		return "", err
	}
	plannedTree, err := ProgramFileTree(planned)
	if err != nil {
		return "", err
	}
	if plannedTree != tree {
		return "", fmt.Errorf("fileversion: the plan describes the tree %q, the target holds %q: %w",
			plannedTree, tree, ErrLoadUnconfirmed)
	}
	return tree, nil
}

// planTargetFiles returns the files the plan of a switch describes.
//
// A row whose desired image is a regular file is a file of the target. A
// row whose desired image is absent is a path the target does not hold.
func planTargetFiles(rows []PlanRow) ([]ProgramFile, error) {
	files := make([]ProgramFile, 0, len(rows))
	for _, row := range rows {
		if row.DesiredF == nil {
			return nil, fmt.Errorf("the plan names no desired image for %q: %w", row.Path, ErrInvalid)
		}
		desired := *row.DesiredF
		if desired.Type != fileTypeRegular {
			continue
		}
		if desired.Blob == nil || *desired.Blob == "" {
			return nil, fmt.Errorf("the planned file %q names no content: %w", row.Path, ErrInvalid)
		}
		files = append(files, ProgramFile{
			Path:      row.Path,
			Size:      desired.Size,
			Mode:      desired.Mode,
			ContentID: *desired.Blob,
		})
	}
	sortProgramFiles(files)
	return files, nil
}

// proveLoadTarget asks the live status of the instance and reports whether
// it proves that the target is already open.
//
// The status is asked outside the project lock: a slow program is never
// waited for under it. The status proves the target only when it answers
// the intended attempt, names the intended instance and engineering
// project, holds the verified target tree, holds no unsaved change, and
// the ledger holds no pending writer of the instance. Files on the disk
// that look like the target prove nothing, and the status of another
// instance is no proof at all.
func (w *Workspace) proveLoadTarget(ctx context.Context, req ManagedLoadRequest,
	credential ProgramCredential, tree string) (bool, ProgramStatus, error) {
	query := ProgramQuery{
		InstanceID:           req.TargetProgram.InstanceID,
		EngineeringProjectID: req.TargetProgram.EngineeringProjectID,
		AttemptOp:            req.AttemptOp,
		CredentialID:         credential.CredentialID,
	}
	status, err := req.Adapter.Status(ctx, query)
	if err != nil {
		return false, ProgramStatus{}, fmt.Errorf("fileversion: the program did not report its state: %w", err)
	}
	// The state of the answer must be one of the six the contract
	// defines. An answer in another state is a broken adapter.
	if err := CheckProgramStatus(status, ProgramQuery{}); err != nil {
		return false, status, fmt.Errorf("fileversion: the program reported the state %q: %w",
			status.State, err)
	}
	// The ledger is read again after the status: the status is asked
	// outside the project lock, so a dirty version or a writer may have
	// appeared in the meantime.
	//
	// The instance must hold no unresolved dirt at the moment of the
	// decision: the load replaces what the instance holds, and a version
	// that no save reached would be discarded. The ledger is the truth
	// here, not the status of the program.
	var pending string
	err = w.withProject(ctx, func(idx *index) error {
		pending, _ = idx.pendingProgramWriter(req.TargetProgram.InstanceID)
		program, ok := idx.ext.programs[req.TargetProgram.InstanceID]
		if !ok {
			return fmt.Errorf("fileversion: the program instance %q is not attached: %w",
				req.TargetProgram.InstanceID, ErrNotFound)
		}
		return checkProgramNoDirt(program)
	})
	if err != nil {
		return false, status, err
	}
	if status.OperationID != req.AttemptOp {
		return false, status, nil
	}
	if status.InstanceID != req.TargetProgram.InstanceID {
		return false, status, nil
	}
	if status.EngineeringProjectID != req.TargetProgram.EngineeringProjectID {
		return false, status, nil
	}
	if status.OpenedHash != tree {
		return false, status, nil
	}
	if status.HasUnsavedChanges {
		return false, status, nil
	}
	// The ledger must hold no pending writer of the instance: a writer
	// that is still running would change what the program holds.
	if pending != "" {
		return false, status, nil
	}
	return true, status, nil
}

// pendingProgramWriter returns the credential of an attempt of one program
// that was redeemed and never ended.
//
// A redeemed attempt holds the instance until it is verified or retired.
// While it is open it is a writer, and a load that would replace what the
// instance holds has to wait for it.
func (idx *index) pendingProgramWriter(instanceID string) (string, bool) {
	for credentialID := range idx.ext.credentials {
		attempt, ok := idx.attemptOf(credentialID)
		if !ok || !attempt.consumed || attempt.retired || attempt.verified != "" {
			continue
		}
		program, ok := idx.programOfCredential(credentialID)
		if !ok || program.InstanceID != instanceID {
			continue
		}
		return credentialID, true
	}
	return "", false
}

// checkLoadReceipt verifies the receipt of a load.
//
// The receipt must repeat the identity of the credential, name the
// instance and the engineering project the attempt drives, report that
// the load completed and hold the content hash this side verified against
// the locally read target bytes. A receipt of another attempt, a receipt
// of a failed load and a receipt that holds unsaved changes change
// nothing.
func checkLoadReceipt(receipt LoadReceipt, credential ProgramCredential, tree string) (LoadReceipt, error) {
	if receipt.Outcome != "complete" {
		return receipt, fmt.Errorf("fileversion: the program reported %q: %w", receipt.Outcome, ErrLoadUnconfirmed)
	}
	if receipt.Action != programLoadAction {
		return receipt, fmt.Errorf("fileversion: the receipt reports the action %q, the load is a %q: %w",
			receipt.Action, programLoadAction, ErrProgramReceiptMismatch)
	}
	if !sameProgramIdentity(receipt.Credential, credential) {
		return receipt, fmt.Errorf("fileversion: the receipt names another attempt than the credential: %w",
			ErrProgramIdentityMismatch)
	}
	if receipt.ActualInstanceID != credential.Program.InstanceID {
		return receipt, fmt.Errorf("fileversion: the receipt names the instance %q, not %q: %w",
			receipt.ActualInstanceID, credential.Program.InstanceID, ErrProgramIdentityMismatch)
	}
	if receipt.ActualEngineeringProjectID != credential.Program.EngineeringProjectID {
		return receipt, fmt.Errorf("fileversion: the receipt names the engineering project %q, not %q: %w",
			receipt.ActualEngineeringProjectID, credential.Program.EngineeringProjectID,
			ErrProgramIdentityMismatch)
	}
	if receipt.ActualDirtyVersion != credential.DirtyVersion {
		return receipt, fmt.Errorf("fileversion: the receipt carries the dirty version %d, not %d: %w",
			receipt.ActualDirtyVersion, credential.DirtyVersion, ErrDirtyVersionChanged)
	}
	if receipt.OpenedHash != tree {
		return receipt, fmt.Errorf("fileversion: the program holds the hash %q, the target holds %q: %w",
			receipt.OpenedHash, tree, ErrLoadUnconfirmed)
	}
	if receipt.HasUnsavedChanges {
		return receipt, fmt.Errorf("fileversion: the program holds unsaved changes: %w", ErrLoadUnconfirmed)
	}
	// The load must have ended. A load that still runs, that failed and
	// that the program lost are all states this side cannot believe.
	switch receipt.OperationState {
	case "", "complete", ProgramStateSealedComplete:
	default:
		return receipt, fmt.Errorf("fileversion: the load ended in the state %q: %w",
			receipt.OperationState, ErrLoadUnconfirmed)
	}
	return receipt, nil
}

// loadEvidence builds the evidence of one load.
//
// The writers must still be stopped when the evidence is built, and the
// bytes of the receipt or of the status are handed over so the committer
// can publish them with the frame that roots them. This side commits
// nothing: the binding, the generation and the load evidence belong to
// the switch lane.
func (w *Workspace) loadEvidence(ctx context.Context, req ManagedLoadRequest, credential ProgramCredential,
	intent RecordRef, method, tree string, receipt *LoadReceipt, status *ProgramStatus) (LoadEvidence, error) {
	err := w.withProject(ctx, func(idx *index) error {
		// The writers must be stopped when the load ends.
		return idx.checkDrainedProof(req.Proof)
	})
	if err != nil {
		return LoadEvidence{}, err
	}
	var blob []byte
	var encodeErr error
	if receipt != nil {
		blob, encodeErr = encodeCanonical(receipt)
	} else {
		blob, encodeErr = encodeCanonical(status)
	}
	if encodeErr != nil {
		return LoadEvidence{}, fmt.Errorf("fileversion: encode the report of the load: %w", encodeErr)
	}
	evidence := LoadEvidence{
		Load: ProgramLoad{
			IntentRef:             intent,
			Credential:            credential,
			Method:                method,
			ReceiptOrStatusBlob:   ContentID(blob),
			VerifiedTree:          tree,
			InstanceStateRevision: loadInstanceRevision(receipt, status),
		},
		Receipt: receipt,
		Status:  status,
		Blob:    blob,
	}
	return evidence, nil
}

// loadInstanceRevision returns the revision of the instance state the
// report carries.
func loadInstanceRevision(receipt *LoadReceipt, status *ProgramStatus) uint64 {
	if receipt != nil {
		return receipt.InstanceStateRevision
	}
	if status != nil {
		return status.InstanceStateRevision
	}
	return 0
}

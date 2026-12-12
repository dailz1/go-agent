package fileversion

import "fmt"

// The credentials of the program lane. A credential is an identity and
// never a bearer secret: it names one attempt of one program, and the
// host compares its fields before it hands it to an adapter.

// ProgramExpectation is what the credential of an attempt must name.
//
// The expectation carries the state the credential was issued against. A
// credential that names another project, another copy, another program or
// another attempt is refused, and so is one that carries another dirty
// version.
type ProgramExpectation struct {
	// Project is the project the attempt belongs to.
	Project string

	// Copy is the copy the attempt runs on, with the registration of its
	// root and its generation.
	Copy CopyState

	// Program is the program instance the attempt drives, with its
	// engineering project.
	Program Program

	// OperationID is the operation of the attempt.
	OperationID OperationID

	// DirtyVersion is the dirty version the attempt carries. It is zero
	// when the attempt carries none, and the check skips it then.
	DirtyVersion uint64

	// Action is "save" or "load". It decides what the credential adds: a
	// save names the exclusive export directory, a load names the target
	// node and the expected hash.
	Action string

	// ExportDirID is the exclusive export directory of a save.
	ExportDirID string

	// TargetNode is the target node of a load.
	TargetNode *NodeID

	// ExpectedHash is the expected content hash of a load.
	ExpectedHash string
}

// CheckProgramCredential verifies that one credential names the attempt
// it was issued for.
//
// The credential binds the project, the copy with the registration of its
// root and its generation, the host run, the operation of the attempt, the
// program instance with its engineering project and the dirty version. A
// save credential adds the exclusive export directory, a load credential
// adds the target node and the expected hash.
//
// An identity number is not a bearer secret: the check compares the
// fields, it does not authenticate the holder of the credential.
func CheckProgramCredential(cred ProgramCredential, expect ProgramExpectation) error {
	if cred.CredentialID == "" {
		return fmt.Errorf("the credential names no credential: %w", ErrInvalid)
	}
	if cred.HostRunNo == 0 {
		return fmt.Errorf("the credential names no host run: %w", ErrInvalid)
	}
	if cred.Project != expect.Project {
		return fmt.Errorf("the credential names the project %q, not %q: %w",
			cred.Project, expect.Project, ErrProgramIdentityMismatch)
	}
	if cred.Copy.CopyID != expect.Copy.CopyID ||
		cred.Copy.RegistrationID != expect.Copy.RegistrationID ||
		cred.Copy.Generation != expect.Copy.Generation {
		return fmt.Errorf("the credential names the copy %q at generation %d, not %q at %d: %w",
			cred.Copy.CopyID, cred.Copy.Generation, expect.Copy.CopyID, expect.Copy.Generation,
			ErrProgramIdentityMismatch)
	}
	if cred.Program != expect.Program {
		return fmt.Errorf("the credential names the program %q of the engineering project %q, not %q of %q: %w",
			cred.Program.InstanceID, cred.Program.EngineeringProjectID,
			expect.Program.InstanceID, expect.Program.EngineeringProjectID,
			ErrProgramIdentityMismatch)
	}
	if cred.OperationID != expect.OperationID {
		return fmt.Errorf("the credential names the operation %q, not %q: %w",
			cred.OperationID, expect.OperationID, ErrProgramReceiptMismatch)
	}
	if expect.DirtyVersion != 0 && cred.DirtyVersion != expect.DirtyVersion {
		return fmt.Errorf("the credential carries the dirty version %d, not %d: %w",
			cred.DirtyVersion, expect.DirtyVersion, ErrDirtyVersionChanged)
	}
	switch expect.Action {
	case "save":
		if cred.ExportDirID == "" {
			return fmt.Errorf("the save credential names no export directory: %w", ErrInvalid)
		}
		if cred.ExportDirID != expect.ExportDirID {
			return fmt.Errorf("the credential names the export directory %q, not %q: %w",
				cred.ExportDirID, expect.ExportDirID, ErrProgramIdentityMismatch)
		}
	case "load":
		if cred.TargetNode == nil {
			return fmt.Errorf("the load credential names no target node: %w", ErrInvalid)
		}
		if expect.TargetNode != nil && *cred.TargetNode != *expect.TargetNode {
			return fmt.Errorf("the credential names the target node %v, not %v: %w",
				*cred.TargetNode, *expect.TargetNode, ErrProgramIdentityMismatch)
		}
		if cred.ExpectedHash == "" {
			return fmt.Errorf("the load credential names no expected hash: %w", ErrInvalid)
		}
		if cred.ExpectedHash != expect.ExpectedHash {
			return fmt.Errorf("the credential names the expected hash %q, not %q: %w",
				cred.ExpectedHash, expect.ExpectedHash, ErrProgramReceiptMismatch)
		}
	}
	return nil
}

// checkCredentialRoot verifies that the registration the credential names
// is the registration the copy is registered with.
//
// The registration resolves the immutable root of the copy, and the
// generation is the one the copy is at.
func checkCredentialRoot(idx *index, cred ProgramCredential) error {
	registered, ok := idx.ext.copies[cred.Copy.CopyID]
	if !ok {
		return fmt.Errorf("the copy %q of the credential is not registered: %w",
			cred.Copy.CopyID, ErrProgramIdentityMismatch)
	}
	if registered.Registration.RegistrationID != cred.Copy.RegistrationID {
		return fmt.Errorf("the credential names the registration %q, not %q: %w",
			cred.Copy.RegistrationID, registered.Registration.RegistrationID, ErrProgramIdentityMismatch)
	}
	if registered.Generation != cred.Copy.Generation {
		return fmt.Errorf("the credential names the generation %d, not %d: %w",
			cred.Copy.Generation, registered.Generation, ErrProgramIdentityMismatch)
	}
	return nil
}

// checkCredentialIssued verifies that a credential is issued once.
//
// A credential identifies one attempt: the same credential ID is never
// issued twice, so a new authorized attempt needs a new child operation
// and a new credential.
func checkCredentialIssued(idx *index, cred ProgramCredential) error {
	if cred.CredentialID == "" {
		return fmt.Errorf("the credential names no credential: %w", ErrInvalid)
	}
	if issued, ok := idx.ext.credentials[cred.CredentialID]; ok {
		return fmt.Errorf("the credential %q is already issued for the attempt %q: %w",
			cred.CredentialID, issued, ErrInvalid)
	}
	return nil
}

// checkSaveCredential verifies the credential of a save intent against the
// intent it belongs to.
func checkSaveCredential(idx *index, ask *SaveIntentAsk) error {
	expect := ProgramExpectation{
		Project:      ask.Project,
		Copy:         ask.Copy,
		Program:      ask.Program,
		OperationID:  ask.AttemptOp,
		DirtyVersion: ask.High,
		Action:       "save",
		ExportDirID:  ask.Stage.StageID,
	}
	if err := CheckProgramCredential(ask.Credential, expect); err != nil {
		return err
	}
	if err := checkCredentialRoot(idx, ask.Credential); err != nil {
		return err
	}
	return checkCredentialIssued(idx, ask.Credential)
}

// checkLoadCredential verifies the credential of a load intent against the
// intent it belongs to.
func checkLoadCredential(idx *index, ask *LoadIntentAsk) error {
	expect := ProgramExpectation{
		Project:      ask.Project,
		Copy:         ask.Copy,
		Program:      ask.TargetProgram,
		OperationID:  ask.AttemptOp,
		Action:       "load",
		TargetNode:   &ask.TargetV.NodeID,
		ExpectedHash: ask.ExpectedTree,
	}
	if err := CheckProgramCredential(ask.Credential, expect); err != nil {
		return err
	}
	if err := checkCredentialRoot(idx, ask.Credential); err != nil {
		return err
	}
	return checkCredentialIssued(idx, ask.Credential)
}

// The reasons an attempt may be retired for.
//
// The set is closed: a credential that was never redeemed, an attempt
// whose writers stopped and were drained, and an attempt another attempt
// replaced. Nothing else retires an attempt.
const (
	// programRetireNeverStarted retires a credential that was never
	// redeemed. No program ran for it.
	programRetireNeverStarted = "neverStarted"

	// programRetireFailedStopped retires a consumed attempt whose
	// writers are proven to have stopped and to have been drained.
	programRetireFailedStopped = "failedStopped"

	// programRetireSuperseded retires an attempt that a later attempt
	// replaced.
	programRetireSuperseded = "superseded"
)

// programIntent is the part of a save or a load intent that the launch
// gate compares an attempt with.
type programIntent struct {
	// credential is the credential the intent issued.
	credential ProgramCredential

	// owner is the holder the intent was opened for.
	owner Owner

	// copy is the copy the intent acts on.
	copy CopyState

	// program is the program instance the intent drives.
	program Program

	// mode is "export", "inPlace" or "load".
	mode string

	// planSeal is the seal of the approved plan of an in-place save.
	planSeal *PlanSeal

	// attemptOp names the attempt the intent issued the credential for.
	attemptOp OperationID
}

// intentOf returns the intent one operation owns.
//
// The gate compares the credential of an attempt with the one the intent
// issued, and the owner, the copy and the program of the attempt with the
// ones the intent was opened for. An operation that owns no intent has no
// attempt.
func (idx *index) intentOf(op string) (programIntent, error) {
	if r, ok := idx.receipts[receiptKey{op, "save_intent"}]; ok {
		var ask SaveIntentAsk
		if err := decodeCanonicalShape(r.ask, &ask); err != nil {
			return programIntent{}, err
		}
		return programIntent{
			credential: ask.Credential,
			owner:      ask.Owner,
			copy:       ask.Copy,
			program:    ask.Program,
			mode:       ask.Mode,
			planSeal:   ask.PlanSeal,
			attemptOp:  ask.AttemptOp,
		}, nil
	}
	if r, ok := idx.receipts[receiptKey{op, "load_intent"}]; ok {
		var ask LoadIntentAsk
		if err := decodeCanonicalShape(r.ask, &ask); err != nil {
			return programIntent{}, err
		}
		return programIntent{
			credential: ask.Credential,
			owner:      ask.Owner,
			copy:       ask.Copy,
			program:    ask.TargetProgram,
			mode:       "load",
			attemptOp:  ask.AttemptOp,
		}, nil
	}
	return programIntent{}, fmt.Errorf("the operation %q owns no save or load intent: %w", op, ErrNotFound)
}

// sameProgramIdentity reports whether two credentials name the same
// attempt.
//
// The identity of a credential is its credential ID, its project, its copy
// with the registration of its root, the host run, the operation of the
// attempt, the program instance with its engineering project and the dirty
// version. The fields a load or a save adds are pinned by the intent that
// issued the credential, and they are compared there.
func sameProgramIdentity(a, b ProgramCredential) bool {
	return a.CredentialID == b.CredentialID &&
		a.Project == b.Project &&
		a.Copy == b.Copy &&
		a.HostRunNo == b.HostRunNo &&
		a.OperationID == b.OperationID &&
		a.Program == b.Program &&
		a.DirtyVersion == b.DirtyVersion
}

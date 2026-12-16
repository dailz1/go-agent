package fileversion

import (
	"context"
	"fmt"
)

// The program lane's adapter contract: the surface a resident modeling
// program offers the managed run, the states that surface answers in and
// the check that compares an answer with the question.

// ProgramAdapter is the contract of one resident program.
//
// The interface has exactly three methods. Status reports the live state
// of an instance or of an attempt and changes nothing. Save exports or
// replaces the resident state under a credential. Load opens the target
// of a credential in the program.
//
// A cooperating adapter redeems the credential at the actual launch of
// the program and serializes the mutations of the resident state, the
// delayed commands included. An adapter that edits the resident state on
// its own, or that saves it on its own, cannot be used by the managed
// path unless it joins the same dirty version and writer protocol.
//
// A successful call and a reported hash are no proof that the bytes
// reached the disk. The managed path reads the exported bytes back and
// rebuilds the tree before it believes a save.
//
// Task 37 and task 38 own the callers of this contract: the managed save
// and the managed load are the two operations that drive an adapter.
type ProgramAdapter interface {
	// Status reports the live state of an instance or of one attempt.
	Status(ctx context.Context, query ProgramQuery) (ProgramStatus, error)

	// Save exports or replaces the resident state under the credential.
	Save(ctx context.Context, req SaveRequest) (SaveReceipt, error)

	// Load opens the target of the credential in the program.
	Load(ctx context.Context, req LoadRequest) (LoadReceipt, error)
}

// The states a program instance or an attempt can be in.
const (
	// ProgramStateUnused is an attempt whose credential was never
	// redeemed. The program was never started for it.
	ProgramStateUnused = "unused"

	// ProgramStateRunning is an attempt that runs in the program now.
	ProgramStateRunning = "running"

	// ProgramStateQueued is an attempt that waits for the program. The
	// program serializes the resident mutations, so a second attempt
	// waits for the first one.
	ProgramStateQueued = "queued"

	// ProgramStateSealedComplete is an attempt that ended and completed.
	ProgramStateSealedComplete = "sealedComplete"

	// ProgramStateSealedFailed is an attempt that ended and failed.
	ProgramStateSealedFailed = "sealedFailed"

	// ProgramStateUnknown is an attempt whose state cannot be
	// established. The program was lost, or it never knew the attempt.
	ProgramStateUnknown = "unknown"
)

// ProgramQuery names the instance and the attempt whose state is asked
// for. It carries what the caller expects of the answer, so the answer
// can be checked against it.
//
// An empty field means the caller does not expect that fact, and the
// check skips it. It never means the fact is absent.
type ProgramQuery struct {
	// InstanceID names the program instance.
	InstanceID string

	// EngineeringProjectID is the engineering project the caller expects
	// the instance to hold.
	EngineeringProjectID string

	// AttemptOp names the attempt the state is asked for. It is empty
	// when the caller asks about the instance itself.
	AttemptOp OperationID

	// CredentialID names the credential the attempt redeemed.
	CredentialID string

	// DirtyVersion is the dirty version the caller expects. It is zero
	// when the caller does not track one.
	DirtyVersion uint64
}

// ProgramStatus is the live state of one program instance or attempt.
//
// The state is one of the six program states. The remaining fields are
// the facts a live status carries: the hash the instance has open, whether
// it holds unsaved changes, the state of the queried operation and the
// revision of the instance state.
type ProgramStatus struct {
	// InstanceID names the program instance the state belongs to.
	InstanceID string

	// EngineeringProjectID names the engineering project the instance
	// holds.
	EngineeringProjectID string

	// State is one of the six program states.
	State string

	// OpenedHash is the content hash the instance has open.
	OpenedHash string

	// HasUnsavedChanges reports whether the instance holds changes that
	// are not saved.
	HasUnsavedChanges bool

	// OperationState is the state of the queried operation.
	OperationState string

	// OperationID is the operation the state answers for.
	OperationID OperationID

	// DirtyVersion is the dirty version the instance carries.
	DirtyVersion uint64

	// InstanceStateRevision counts the changes of the instance state.
	InstanceStateRevision uint64
}

// SaveRequest is one save of a resident program.
//
// The credential authorizes the attempt. The mode tells the program
// whether it exports into a private area or replaces the managed files
// in place.
type SaveRequest struct {
	// Credential authorizes the attempt.
	Credential ProgramCredential

	// Mode is "export" for a private export or "inPlace" for a
	// qualified replacement.
	Mode string

	// ExportDir is the exclusive directory the program writes into. It
	// is outside the managed scope and outside the object store, and the
	// program may write nowhere else while it saves. It is empty for an
	// in-place save.
	ExportDir string

	// Paths are the approved paths of an in-place save with the
	// pre-image each one was captured at. The program serializes into
	// private temporaries and replaces a path through Replace.
	Paths []PreparedPath

	// Replace replaces one approved path through the write service. The
	// write compares the live bytes with the pinned pre-image at the
	// mutation point, so a path whose pre-image changed in the meantime
	// is refused and left untouched.
	Replace func(ctx context.Context, path string, data []byte, mode uint32) (WriteReceipt, error)
}

// PreparedPath is one approved path of an in-place save and the
// pre-image it was captured at.
type PreparedPath struct {
	// Path is the relative path of the file.
	Path string

	// J is the pre-image: the state the path held when it was read.
	J FileState

	// Read is the credential of the read. The write acts on it.
	Read ReadCredential

	// Row is the approved row of the path.
	Row PlanRow
}

// LoadRequest is one load of a resident program.
//
// The credential authorizes the attempt and names the target node and
// the expected content hash of the target.
type LoadRequest struct {
	// Credential authorizes the attempt.
	Credential ProgramCredential
}

// SaveReceipt is the report of one save.
//
// It is the shared program receipt: the credential that authorized the
// attempt, the action, the identities the program actually used, the
// outcome, the file list, the hash of that list and the stopping proof.
type SaveReceipt = ProgramReceipt

// LoadReceipt is the report of one load.
//
// It is the shared program receipt and the live state the load proved:
// the hash the program has open, whether it holds unsaved changes and
// the state of the load operation.
type LoadReceipt struct {
	// ProgramReceipt is the shared shape of a program receipt.
	ProgramReceipt

	// OpenedHash is the content hash the program has open.
	OpenedHash string

	// HasUnsavedChanges reports whether the program holds changes that
	// are not saved.
	HasUnsavedChanges bool

	// OperationState is the state of the load operation.
	OperationState string
}

// CheckProgramStatus verifies that the live status answers the question
// the caller asked.
//
// The check refuses a state outside the six the contract defines, a
// status that names another instance, another engineering project or
// another operation, and a status whose dirty version moved. The
// refusals are ErrProgramIdentityMismatch, ErrProgramReceiptMismatch and
// ErrDirtyVersionChanged.
//
// A status of an instance that has no attempt yet is the unused state;
// a status that cannot be established at all is the unknown state. Both
// are answers, and neither of them proves that the program holds the
// target.
//
// Task 38 owns the caller: the managed load compares the live status
// with the intent before it skips the load.
func CheckProgramStatus(status ProgramStatus, query ProgramQuery) error {
	switch status.State {
	case ProgramStateUnused, ProgramStateRunning, ProgramStateQueued,
		ProgramStateSealedComplete, ProgramStateSealedFailed, ProgramStateUnknown:
	default:
		return fmt.Errorf("the program state %q is none of the six states: %w", status.State, ErrInvalid)
	}
	if query.InstanceID != "" && status.InstanceID != query.InstanceID {
		return fmt.Errorf("the status names the instance %q, not %q: %w",
			status.InstanceID, query.InstanceID, ErrProgramIdentityMismatch)
	}
	if query.EngineeringProjectID != "" && status.EngineeringProjectID != query.EngineeringProjectID {
		return fmt.Errorf("the status holds the engineering project %q, not %q: %w",
			status.EngineeringProjectID, query.EngineeringProjectID, ErrProgramIdentityMismatch)
	}
	if query.AttemptOp != "" && status.OperationID != query.AttemptOp {
		return fmt.Errorf("the status answers the operation %q, not %q: %w",
			status.OperationID, query.AttemptOp, ErrProgramReceiptMismatch)
	}
	if query.DirtyVersion != 0 && status.DirtyVersion != query.DirtyVersion {
		return fmt.Errorf("the status carries the dirty version %d, not %d: %w",
			status.DirtyVersion, query.DirtyVersion, ErrDirtyVersionChanged)
	}
	return nil
}

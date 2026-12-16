package fileversion

// This file holds the durable records of a confined operation.
//
// The records stay apart. The arming says the command may have started.
// The producer seal says the tool and its writers stopped, and it
// carries how they stopped. The importable seal may only be written
// once the slot's content and its directory chain are synced. The
// decision carries an immutable identifier and the state it was made
// against, so a retry that arrives after the state has moved on does
// not authorize a new action.

import (
	"fmt"
)

// ArmRecord is the durable record that a launch may have started.
//
// It is written before the command may exec, so a payload that starts
// always leaves a record behind. It names the launch, the identity of
// the host that made it and the namespace the command lives in, so a
// successor can tell an old task from a new one.
type ArmRecord struct {
	// LaunchID names the launch.
	LaunchID string `json:"launchID"`

	// Operation is the operation the run belongs to.
	Operation OperationID `json:"operation"`

	// Seat names the seat the run belongs to.
	Seat string `json:"seat"`

	// Generation is the generation of the copy the run serves.
	Generation uint64 `json:"generation"`

	// Nonce is the launch nonce. It opens the gate and it
	// authenticates a reconnection.
	Nonce string `json:"nonce"`

	// HostTGID is the thread group of the host that made the launch.
	HostTGID int `json:"hostTGID"`

	// InitPID is the host process number of the namespace's init.
	InitPID int `json:"initPID"`

	// LaunchTick is the start time of the init in clock ticks.
	LaunchTick uint64 `json:"launchTick"`

	// BootID is the identifier of the boot the launch belongs to.
	BootID string `json:"bootID"`

	// NamespaceID is the inode of the command's PID namespace.
	NamespaceID uint64 `json:"namespaceID"`

	// SlotPath is the absolute path of the slot the run serves.
	SlotPath string `json:"slotPath"`

	// SlotDevice and SlotInode are the identity of the slot.
	SlotDevice uint64 `json:"slotDevice"`
	SlotInode  uint64 `json:"slotInode"`

	// CgroupPath is the exclusive leaf the run was enrolled in, when
	// it had one.
	CgroupPath string `json:"cgroupPath"`

	// ControlName is the path of the control endpoint of the launcher.
	// A successor that lost its handle reconnects there.
	ControlName string `json:"controlPath"`

	// WrittenUnix is when the record was written.
	WrittenUnix int64 `json:"writtenUnix"`
}

// Validate checks the arming against the scope it must belong to.
func (r ArmRecord) Validate(scope StageScope) error {
	if err := scope.Validate(); err != nil {
		return err
	}
	if r.LaunchID == "" || r.Nonce == "" {
		return fmt.Errorf("%w: the arming names no launch", ErrInvalid)
	}
	if r.Operation != scope.Operation {
		return fmt.Errorf("%w: the arming belongs to operation %s", ErrOperationMismatch, r.Operation)
	}
	if r.Generation != scope.Copy.Generation {
		return fmt.Errorf("%w: the arming was made at another generation", ErrGenerationChanged)
	}
	if r.InitPID <= 0 || r.LaunchTick == 0 || r.BootID == "" || r.NamespaceID == 0 {
		return fmt.Errorf("%w: the arming carries no identity of the init", ErrInvalid)
	}
	if r.SlotPath == "" || r.SlotDevice == 0 || r.SlotInode == 0 {
		return fmt.Errorf("%w: the arming carries no identity of the slot", ErrInvalid)
	}
	return nil
}

// WaitReceipt is the durable receipt of the launcher's wait. It is the
// only record that says how the run ended.
type WaitReceipt struct {
	// LaunchID names the launch the receipt belongs to.
	LaunchID string `json:"launchID"`

	// Operation is the operation the receipt belongs to.
	Operation OperationID `json:"operation"`

	// Nonce is the launch nonce the receipt is bound to.
	Nonce string `json:"nonce"`

	// InitPID is the host process number of the namespace's init.
	InitPID int `json:"initPID"`

	// LaunchTick is the start time of the init in clock ticks.
	LaunchTick uint64 `json:"launchTick"`

	// ExitCode is the code the run ended with, -1 when it was killed.
	ExitCode int `json:"exitCode"`

	// Signaled says the run was killed by a signal.
	Signaled bool `json:"signaled"`

	// Signal is the signal that killed the run.
	Signal int `json:"signal"`

	// Result is the producer's result: clean, limit or observation
	// lost.
	Result string `json:"result"`

	// WrittenUnix is when the receipt was written.
	WrittenUnix int64 `json:"writtenUnix"`
}

// Validate checks the receipt against the scope it must belong to.
func (r WaitReceipt) Validate(scope StageScope) error {
	if err := scope.Validate(); err != nil {
		return err
	}
	if r.LaunchID == "" || r.Nonce == "" {
		return fmt.Errorf("%w: the receipt names no launch", ErrInvalid)
	}
	if r.Operation != scope.Operation {
		return fmt.Errorf("%w: the receipt belongs to operation %s", ErrOperationMismatch, r.Operation)
	}
	switch r.Result {
	case ProducerResultClean, ProducerResultLimit, ProducerResultObservationLost:
	default:
		return fmt.Errorf("%w: unknown producer result %q", ErrInvalid, r.Result)
	}
	return nil
}

// SealRecord is the durable producer seal: the tool and its writers
// stopped, and how they stopped.
type SealRecord struct {
	// LaunchID names the launch the seal belongs to.
	LaunchID string `json:"launchID"`

	// Operation is the operation the seal belongs to.
	Operation OperationID `json:"operation"`

	// SealID names the sealed record.
	SealID string `json:"sealID"`

	// Result is the producer's result.
	Result string `json:"result"`

	// WrittenUnix is when the seal was written.
	WrittenUnix int64 `json:"writtenUnix"`
}

// Validate checks the seal against the scope it must belong to.
func (r SealRecord) Validate(scope StageScope) error {
	if err := scope.Validate(); err != nil {
		return err
	}
	if r.SealID == "" {
		return fmt.Errorf("%w: the seal names no seal", ErrInvalid)
	}
	if r.Operation != scope.Operation {
		return fmt.Errorf("%w: the seal belongs to operation %s", ErrOperationMismatch, r.Operation)
	}
	switch r.Result {
	case ProducerResultClean, ProducerResultLimit, ProducerResultObservationLost:
	default:
		return fmt.Errorf("%w: unknown producer result %q", ErrInvalid, r.Result)
	}
	return nil
}

// ImportableSeal is the durable record that the slot may be imported.
//
// It may only be written once the slot's content and its directory
// chain are synced. A record that names a slot that was not synced is
// refused.
type ImportableSeal struct {
	// Operation is the operation the seal belongs to.
	Operation OperationID `json:"operation"`

	// SealID names the producer seal the import is based on.
	SealID string `json:"sealID"`

	// SlotPath is the absolute path of the slot.
	SlotPath string `json:"slotPath"`

	// SlotDevice and SlotInode are the identity of the slot.
	SlotDevice uint64 `json:"slotDevice"`
	SlotInode  uint64 `json:"slotInode"`

	// Digest is the digest over the content of the slot, and Entries
	// is the number of files it holds. A slot whose content does not
	// match the digest is never imported as a success.
	Digest  string `json:"digest"`
	Entries int    `json:"entries"`

	// Synced says the content and the directory chain of the slot are
	// synced. It is always true in a record that exists.
	Synced bool `json:"synced"`

	// WrittenUnix is when the seal was written.
	WrittenUnix int64 `json:"writtenUnix"`
}

// Validate checks the seal against the scope it must belong to.
func (r ImportableSeal) Validate(scope StageScope) error {
	if err := scope.Validate(); err != nil {
		return err
	}
	if r.SealID == "" {
		return fmt.Errorf("%w: the importable seal names no seal", ErrInvalid)
	}
	if r.Operation != scope.Operation {
		return fmt.Errorf("%w: the importable seal belongs to operation %s", ErrOperationMismatch, r.Operation)
	}
	if r.SlotPath == "" || r.SlotDevice == 0 || r.SlotInode == 0 {
		return fmt.Errorf("%w: the importable seal carries no identity of the slot", ErrInvalid)
	}
	return nil
}

// TakeoverDecision is one explicit decision about a candidate.
//
// The identifier is immutable and the expected state is the state the
// decision was made against, so a retry that arrives after the state
// has moved on does not authorize a new action.
type TakeoverDecision struct {
	// DecisionID identifies the decision. It never changes.
	DecisionID string `json:"decisionID"`

	// ExpectedState is the state the decision was made against.
	ExpectedState string `json:"expectedState"`

	// Action names what the decision allows.
	Action string `json:"action"`

	// Operation is the operation the decision belongs to.
	Operation OperationID `json:"operation"`

	// WrittenUnix is when the decision was made.
	WrittenUnix int64 `json:"writtenUnix"`
}

// Authorizes reports whether the decision still applies to a state. A
// decision whose expected state has been passed does not authorize a
// new action.
func (d TakeoverDecision) Authorizes(state string) bool {
	return d.DecisionID != "" && d.ExpectedState != "" && d.ExpectedState == state
}

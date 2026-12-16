package fileversion

// This file holds the durable records of a confined operation and the
// ledger that keeps them.
//
// Every record is a file that is written whole: the bytes go to a
// temporary file, are synced, are renamed over the name, and the
// directory is synced. A record that is there is a record that survived
// a crash, and a record that cannot be read is an error and never an
// absent record.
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
	"os"
	"path/filepath"
)

// The durable states of one operation.
const (
	// StateNotStarted says the operation never armed a command.
	StateNotStarted = "notStarted"

	// StateArmed says the command may have started.
	StateArmed = "armed"

	// StateProducerSealed says the tool and its writers stopped.
	StateProducerSealed = "producerSealed"

	// StateOperationStopped says the write-back side finished its last
	// write ordinal.
	StateOperationStopped = "operationStopped"

	// StateImportableSeal says the slot is synced and sealed for an
	// import.
	StateImportableSeal = "importableSeal"

	// StateStopObserved says the run stopped but the slot is not
	// synced, so the candidate may be salvaged and never imported.
	StateStopObserved = "stoppedObserved"
)

// StageLedger is the durable directory of one operation. Every record
// of the operation is a file in it.
type StageLedger struct {
	// Dir is the absolute path of the ledger.
	Dir string

	// Scope is the scope the ledger serves.
	Scope StageScope
}

// NewStageLedger returns the ledger of one operation and makes sure the
// directory exists.
func NewStageLedger(dir string, scope StageScope) (*StageLedger, error) {
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	if dir == "" || !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("%w: the ledger needs an absolute path", ErrInvalid)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("the ledger %s cannot be created: %w", dir, err)
	}
	return &StageLedger{Dir: dir, Scope: scope}, nil
}

// WriteArm records the arming of a launch.
func (l *StageLedger) WriteArm(record ArmRecord) error {
	if err := record.Validate(l.Scope); err != nil {
		return err
	}
	return writeStageRecord(l.armPath(record.LaunchID), record)
}

// ReadArm reads the arming of a launch. A launch that was never armed
// is reported as absent.
func (l *StageLedger) ReadArm(launchID string) (ArmRecord, bool, error) {
	var record ArmRecord
	found, err := readStageRecord(l.armPath(launchID), &record)
	if err != nil || !found {
		return ArmRecord{}, found, err
	}
	return record, true, record.Validate(l.Scope)
}

// WriteReceipt records the wait receipt of a launch.
func (l *StageLedger) WriteReceipt(receipt WaitReceipt) error {
	if err := receipt.Validate(l.Scope); err != nil {
		return err
	}
	return writeStageRecord(l.receiptPath(receipt.LaunchID), receipt)
}

// ReadReceipt reads the wait receipt of a launch.
func (l *StageLedger) ReadReceipt(launchID string) (WaitReceipt, bool, error) {
	var receipt WaitReceipt
	found, err := readStageRecord(l.receiptPath(launchID), &receipt)
	if err != nil || !found {
		return WaitReceipt{}, found, err
	}
	return receipt, true, receipt.Validate(l.Scope)
}

// WriteSeal records the producer seal of a launch.
func (l *StageLedger) WriteSeal(seal SealRecord) error {
	if err := seal.Validate(l.Scope); err != nil {
		return err
	}
	return writeStageRecord(l.sealPath(seal.LaunchID), seal)
}

// ReadSeal reads the producer seal of a launch.
func (l *StageLedger) ReadSeal(launchID string) (SealRecord, bool, error) {
	var seal SealRecord
	found, err := readStageRecord(l.sealPath(launchID), &seal)
	if err != nil || !found {
		return SealRecord{}, found, err
	}
	return seal, true, seal.Validate(l.Scope)
}

// WriteImportableSeal records that the slot may be imported.
//
// The seal may only be written once the slot's content and its
// directory chain are synced, so the caller has to say so and the
// identity of the slot has to be the one that was synced.
func (l *StageLedger) WriteImportableSeal(seal ImportableSeal) error {
	if err := seal.Validate(l.Scope); err != nil {
		return err
	}
	if !seal.Synced {
		return fmt.Errorf("%w: the slot of the importable seal was not synced", ErrInvalid)
	}
	if seal.Digest == "" {
		return fmt.Errorf("%w: the importable seal carries no digest of the slot", ErrInvalid)
	}
	return writeStageRecord(l.importablePath(seal.SealID), seal)
}

// SealImportable syncs the slot and writes the importable seal.
//
// The seal may only be written once the content of the slot and its
// directory chain are synced, so the sync happens here and the record
// that says so is made afterwards. The digest of the content is checked
// against the one the caller expects, so a slot that lost its content
// is never sealed.
func (l *StageLedger) SealImportable(seal ImportableSeal, slot string, digest string) error {
	if err := seal.Validate(l.Scope); err != nil {
		return err
	}
	if err := syncStageSlot(slot); err != nil {
		return err
	}
	device, inode, err := stageSlotIdentityOf(slot)
	if err != nil {
		return err
	}
	if seal.SlotDevice != device || seal.SlotInode != inode {
		return fmt.Errorf("%w: the slot %s is not the one that was sealed", ErrRootChanged, slot)
	}
	current, entries, err := stageSlotDigest(slot)
	if err != nil {
		return err
	}
	if current != digest {
		return fmt.Errorf("%w: the slot %s holds %d entries and no longer holds the sealed content", ErrInvalid, slot, entries)
	}
	seal.Digest = current
	seal.Entries = entries
	seal.Synced = true
	return l.WriteImportableSeal(seal)
}

// ReadImportableSeal reads the importable seal of a seal identifier.
func (l *StageLedger) ReadImportableSeal(sealID string) (ImportableSeal, bool, error) {
	var seal ImportableSeal
	found, err := readStageRecord(l.importablePath(sealID), &seal)
	if err != nil || !found {
		return ImportableSeal{}, found, err
	}
	return seal, true, seal.Validate(l.Scope)
}

// WriteDecision records an explicit decision about a candidate.
func (l *StageLedger) WriteDecision(decision TakeoverDecision) error {
	if decision.DecisionID == "" || decision.ExpectedState == "" || decision.Action == "" {
		return fmt.Errorf("%w: a decision needs an identifier, a state and an action", ErrInvalid)
	}
	if decision.Operation != l.Scope.Operation {
		return fmt.Errorf("%w: the decision belongs to operation %s", ErrOperationMismatch, decision.Operation)
	}
	return writeStageRecord(l.decisionPath(decision.DecisionID), decision)
}

// ReadDecision reads an explicit decision.
func (l *StageLedger) ReadDecision(decisionID string) (TakeoverDecision, bool, error) {
	var decision TakeoverDecision
	found, err := readStageRecord(l.decisionPath(decisionID), &decision)
	if err != nil || !found {
		return TakeoverDecision{}, found, err
	}
	return decision, true, nil
}

// armPath is the path of the arming of a launch.
func (l *StageLedger) armPath(launchID string) string {
	return filepath.Join(l.Dir, launchID+".armed.json")
}

// receiptPath is the path of the wait receipt of a launch.
func (l *StageLedger) receiptPath(launchID string) string {
	return filepath.Join(l.Dir, launchID+".receipt.json")
}

// sealPath is the path of the producer seal of a launch.
func (l *StageLedger) sealPath(launchID string) string {
	return filepath.Join(l.Dir, launchID+".seal.json")
}

// importablePath is the path of the importable seal of a seal.
func (l *StageLedger) importablePath(sealID string) string {
	return filepath.Join(l.Dir, sealID+".importable.json")
}

// decisionPath is the path of a decision.
func (l *StageLedger) decisionPath(decisionID string) string {
	return filepath.Join(l.Dir, decisionID+".decision.json")
}

// writeStageRecord writes a record into the ledger. The bytes are
// written to a temporary file, synced, renamed over the name and the
// directory is synced, so a record that is there survived a crash.
func writeStageRecord(path string, payload any) error {
	encoded, err := encodeCanonical(payload)
	if err != nil {
		return fmt.Errorf("%w: the record cannot be encoded: %v", ErrInvalid, err)
	}
	directory := filepath.Dir(path)
	temporary, err := os.CreateTemp(directory, filepath.Base(path)+".tmp-")
	if err != nil {
		return fmt.Errorf("the temporary record cannot be created: %w", err)
	}
	name := temporary.Name()
	defer os.Remove(name)
	if _, err := temporary.Write(encoded); err != nil {
		temporary.Close()
		return fmt.Errorf("the record %s cannot be written: %w", path, err)
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return fmt.Errorf("the record %s cannot be synced: %w", path, err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("the record %s cannot be closed: %w", path, err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("the record %s cannot be published: %w", path, err)
	}
	return syncStageFile(directory)
}

// readStageRecord reads a record from the ledger. A record that is not
// there is reported as absent, and a record that is malformed is an
// error: it is never read as an absent record.
func readStageRecord(path string, payload any) (bool, error) {
	encoded, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("the record %s cannot be read: %w", path, err)
	}
	if err := decodeCanonical(encoded, payload); err != nil {
		return false, fmt.Errorf("%w: the record %s is malformed: %v", ErrInvalid, path, err)
	}
	return true, nil
}

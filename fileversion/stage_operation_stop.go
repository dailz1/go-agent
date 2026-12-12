package fileversion

import (
	"fmt"
)

// OperationStop is the whole-operation stop proof: the write-back side
// finished its last write ordinal. Only this proof permits the live
// post-scan, releasing the seat and cleaning up (R5). It is deliberately
// not the producer's seal: extraction needs the producer's seal alone,
// while the write-back must not wait for an extraction that needs a plan
// it has not produced yet.
type OperationStop struct {
	op             OperationID
	copyState      CopyState
	root           string
	generation     uint64
	disposition    string
	lastWriteOrder uint64
	sealID         string
	receiptBlob    string
}

// NewOperationStop binds a durable stop record to a scope. The record is
// the proof; the value is its checked form.
func NewOperationStop(scope StageScope, proof StopProof) (OperationStop, error) {
	if err := scope.Validate(); err != nil {
		return OperationStop{}, err
	}
	if proof.Stop.OperationID != scope.Operation {
		return OperationStop{}, fmt.Errorf("%w: the stop record belongs to operation %s", ErrOperationMismatch, proof.Stop.OperationID)
	}
	if proof.Stop.Copy.CopyID != scope.Copy.CopyID {
		return OperationStop{}, fmt.Errorf("%w: the stop record belongs to copy %s", ErrOperationMismatch, proof.Stop.Copy.CopyID)
	}
	switch proof.Disposition {
	case DispositionNeverStarted:
		if proof.LastWriteOrdinal != 0 {
			return OperationStop{}, fmt.Errorf("%w: an operation that never started has no write ordinal", ErrInvalid)
		}
	case DispositionJoined:
		if proof.LastWriteOrdinal == 0 {
			return OperationStop{}, fmt.Errorf("%w: a joined operation has a write ordinal", ErrInvalid)
		}
		if proof.ReceiptBlob == "" {
			return OperationStop{}, fmt.Errorf("%w: a joined operation names no receipt", ErrInvalid)
		}
	default:
		return OperationStop{}, fmt.Errorf("%w: unknown disposition %q", ErrInvalid, proof.Disposition)
	}
	if proof.SealID == "" {
		return OperationStop{}, fmt.Errorf("%w: the stop record names no seal", ErrInvalid)
	}
	return OperationStop{
		op:             scope.Operation,
		copyState:      scope.Copy,
		root:           scope.Root,
		generation:     scope.Copy.Generation,
		disposition:    proof.Disposition,
		lastWriteOrder: proof.LastWriteOrdinal,
		sealID:         proof.SealID,
		receiptBlob:    proof.ReceiptBlob,
	}, nil
}

// Disposition returns the synced disposition the stop carries.
func (o OperationStop) Disposition() string { return o.disposition }

// LastWriteOrdinal returns the last write ordinal the write-back side
// completed.
func (o OperationStop) LastWriteOrdinal() uint64 { return o.lastWriteOrder }

// SealID returns the identifier of the sealed record.
func (o OperationStop) SealID() string { return o.sealID }

// Validate checks the stop against the scope it must belong to. The
// zero stop confers nothing.
func (o OperationStop) Validate(scope StageScope) error {
	if o.op == "" || o.sealID == "" || o.disposition == "" {
		return fmt.Errorf("%w: the operation stop is empty", ErrInvalid)
	}
	if o.op != scope.Operation {
		return fmt.Errorf("%w: the operation stop belongs to operation %s", ErrOperationMismatch, o.op)
	}
	if o.copyState.CopyID != scope.Copy.CopyID {
		return fmt.Errorf("%w: the operation stop belongs to copy %s", ErrOperationMismatch, o.copyState.CopyID)
	}
	if o.generation != scope.Copy.Generation {
		return fmt.Errorf("%w: the operation stop was made at another generation", ErrGenerationChanged)
	}
	if o.root != scope.Root {
		return fmt.Errorf("%w: the operation stop belongs to another root", ErrOperationMismatch)
	}
	return nil
}

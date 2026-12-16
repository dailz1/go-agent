package fileversion

import (
	"fmt"
)

// The dispositions a staging area can end in. They match the capture
// vocabulary: an operation that never started a writer and an operation
// that joined the write-back.
const (
	// DispositionNeverStarted is the disposition of an operation that
	// never started a writer.
	DispositionNeverStarted = "neverStarted"

	// DispositionJoined is the disposition of an operation that joined
	// the write-back and finished its last write ordinal.
	DispositionJoined = "joined"
)

// Disposition is the synced final disposition of an operation. Cleanup
// accepts it only together with the whole-operation stop proof; the
// zero disposition releases nothing.
type Disposition struct {
	op             OperationID
	copyState      CopyState
	root           string
	kind           string
	sealID         string
	lastWriteOrder uint64
}

// NewDisposition records the final disposition of an operation.
func NewDisposition(scope StageScope, kind, sealID string, lastWriteOrder uint64) (Disposition, error) {
	if err := scope.Validate(); err != nil {
		return Disposition{}, err
	}
	switch kind {
	case DispositionNeverStarted:
		if lastWriteOrder != 0 {
			return Disposition{}, fmt.Errorf("%w: an operation that never started has no write ordinal", ErrInvalid)
		}
	case DispositionJoined:
		if lastWriteOrder == 0 {
			return Disposition{}, fmt.Errorf("%w: a joined operation has a write ordinal", ErrInvalid)
		}
	default:
		return Disposition{}, fmt.Errorf("%w: unknown disposition %q", ErrInvalid, kind)
	}
	if sealID == "" {
		return Disposition{}, fmt.Errorf("%w: the disposition names no seal", ErrInvalid)
	}
	return Disposition{
		op:             scope.Operation,
		copyState:      scope.Copy,
		root:           scope.Root,
		kind:           kind,
		sealID:         sealID,
		lastWriteOrder: lastWriteOrder,
	}, nil
}

// Validate checks the disposition against the scope it must belong to.
func (d Disposition) Validate(scope StageScope) error {
	if d.op == "" || d.kind == "" || d.sealID == "" {
		return fmt.Errorf("%w: the disposition is empty", ErrInvalid)
	}
	if d.op != scope.Operation {
		return fmt.Errorf("%w: the disposition belongs to operation %s", ErrOperationMismatch, d.op)
	}
	if d.copyState.CopyID != scope.Copy.CopyID {
		return fmt.Errorf("%w: the disposition belongs to copy %s", ErrOperationMismatch, d.copyState.CopyID)
	}
	if d.root != scope.Root {
		return fmt.Errorf("%w: the disposition belongs to another root", ErrOperationMismatch)
	}
	return nil
}

// The producer's exit results. They say how the staged run ended, not
// whether it succeeded.
const (
	// ProducerResultClean means the producer stopped without touching a
	// limit.
	ProducerResultClean = "clean"

	// ProducerResultLimit means the producer stopped after touching a
	// capacity limit.
	ProducerResultLimit = "limit"

	// ProducerResultObservationLost means the producer's observation of
	// its writers was lost, so nothing can be said about them.
	ProducerResultObservationLost = "observationLost"
)

// ProducerSeal is the producer's sealed proof that the staged command
// and its writers stopped. Only a producer seal permits extracting the
// net change (R5).
type ProducerSeal struct {
	op         OperationID
	copyState  CopyState
	root       string
	generation uint64
	result     string
	sealID     string
}

// NewProducerSeal records the producer's sealed proof of a stop.
func NewProducerSeal(scope StageScope, result, sealID string) (ProducerSeal, error) {
	if err := scope.Validate(); err != nil {
		return ProducerSeal{}, err
	}
	switch result {
	case ProducerResultClean, ProducerResultLimit, ProducerResultObservationLost:
	default:
		return ProducerSeal{}, fmt.Errorf("%w: unknown producer result %q", ErrInvalid, result)
	}
	if sealID == "" {
		return ProducerSeal{}, fmt.Errorf("%w: the producer seal names no seal", ErrInvalid)
	}
	return ProducerSeal{
		op:         scope.Operation,
		copyState:  scope.Copy,
		root:       scope.Root,
		generation: scope.Copy.Generation,
		result:     result,
		sealID:     sealID,
	}, nil
}

// Result returns how the staged run ended.
func (p ProducerSeal) Result() string { return p.result }

// SealID returns the identifier of the sealed record.
func (p ProducerSeal) SealID() string { return p.sealID }

// Validate checks the seal against the scope it must belong to. The
// zero seal confers nothing.
func (p ProducerSeal) Validate(scope StageScope) error {
	if p.op == "" || p.sealID == "" || p.result == "" {
		return fmt.Errorf("%w: the producer seal is empty", ErrInvalid)
	}
	if p.op != scope.Operation {
		return fmt.Errorf("%w: the producer seal belongs to operation %s", ErrOperationMismatch, p.op)
	}
	if p.copyState.CopyID != scope.Copy.CopyID {
		return fmt.Errorf("%w: the producer seal belongs to copy %s", ErrOperationMismatch, p.copyState.CopyID)
	}
	if p.generation != scope.Copy.Generation {
		return fmt.Errorf("%w: the producer seal was made at another generation", ErrGenerationChanged)
	}
	if p.root != scope.Root {
		return fmt.Errorf("%w: the producer seal belongs to another root", ErrOperationMismatch)
	}
	return nil
}

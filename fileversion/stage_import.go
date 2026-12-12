//go:build linux && amd64

package fileversion

// This file holds the write-back of a sealed stage.
//
// The write-back goes through the one write service: the intent and the
// candidate become durable first, the live bytes are compared with the
// committed old state at the mutation point, the installation is
// verified through the descriptor it was installed with and the receipt
// is the last thing that becomes durable.
//
// Every row is checked before any file is touched. A row whose live
// state is not the state the pre-image holds is a conflict, and the
// whole plan is refused: a shell that is approved for one change is not
// approved for whatever it discovered.
//
// The whole-operation stop proof is made after the last write ordinal
// became durable. Only that proof opens the live post-scan, the release
// of the seat and the cleanup; the producer seal alone opens the
// extraction.

import (
	"context"
	"fmt"
	"slices"
)

// StageImportRequest is one import of a sealed plan.
type StageImportRequest struct {
	// Seat is the seat the import runs under.
	Seat *Seat

	// Plan is the sealed plan the rows come from.
	Plan *Plan

	// Rows are the rows of the plan that may be imported. A row that
	// could not be checked against the live tree is not imported, and
	// it stays in the plan.
	Rows []PlanRow

	// Seal is the producer seal the plan was extracted from.
	Seal ProducerSeal

	// Grant is the copy-back grant for the exact plan.
	Grant Grant

	// Limits are the bounds of the import.
	Limits CaptureLimits

	// CandidateTree names the tree of the candidate objects of the plan.
	// The tree is a published object, so the stop proof can name it when
	// no write of the plan installed a content object of its own.
	CandidateTree string
}

// ImportOutcome is the outcome of one import of a sealed staged plan.
//
// The proof is the whole-operation stop proof of the operation: it is
// made after the last write ordinal became durable, and it is what opens
// the live post-read, the release of the seat and the cleanup.
type ImportOutcome struct {
	// Receipts are the receipts of the writes, in the order they were
	// made.
	Receipts []WriteReceipt

	// Proof is the whole-operation stop proof.
	Proof StopProof
}

// stageWriteStep is one write of the import: the creation of a missing
// ancestor directory or the change of a file.
type stageWriteStep struct {
	// ordinal is the position of the write in the operation.
	ordinal uint64

	// row is the approved row the write acts on.
	row PlanRow

	// parent says the write creates a missing ancestor directory.
	parent bool
}

// stageWriteSteps expands the rows of the plan into the writes of the
// import.
//
// The missing parents come first, and every one of them is a write of its
// own with its own ordinal: the directory chain of a new path is part of
// the plan, not a side effect of it.
func stageWriteSteps(rows []PlanRow) []stageWriteStep {
	steps := []stageWriteStep{}
	ordinal := uint64(0)
	for _, row := range rows {
		if slices.Contains(row.AllowedActions, "ensureParent") {
			ordinal++
			steps = append(steps, stageWriteStep{ordinal: ordinal, row: row, parent: true})
			continue
		}
		for _, parent := range row.AllowedNewParents {
			ordinal++
			steps = append(steps, stageWriteStep{
				ordinal: ordinal,
				row: PlanRow{
					Path: parent, AllowedActions: []string{"ensureParent"},
					AllowedNewParents: []string{parent},
					ExpectedF:         FileState{Type: fileTypeAbsent},
					DesiredF:          &FileState{Type: fileTypeDirectory, Mode: 0o755},
				},
				parent: true,
			})
		}
		ordinal++
		steps = append(steps, stageWriteStep{ordinal: ordinal, row: row})
	}
	return steps
}

// importStagePlan imports the rows of a sealed plan through the write
// service.
//
// The plan is checked against the live tree before the first write, and
// the rows are imported one at a time afterwards. A refused row stops the
// import and leaves the earlier rows in place: the successful prefix
// stays recoverable.
func (w *Workspace) importStagePlan(ctx context.Context, scope StageScope,
	req StageImportRequest) (ImportOutcome, error) {
	if req.Plan == nil {
		return ImportOutcome{}, fmt.Errorf("%w: the import has no plan", ErrInvalid)
	}
	if err := req.Plan.Validate(scope); err != nil {
		return ImportOutcome{}, err
	}
	if err := req.Seal.Validate(scope); err != nil {
		return ImportOutcome{}, err
	}
	if req.Seat == nil {
		return ImportOutcome{}, fmt.Errorf("%w: the import has no seat", ErrInvalid)
	}
	rows := req.Rows
	if rows == nil {
		rows = req.Plan.Rows()
	}
	if len(rows) == 0 {
		return ImportOutcome{}, fmt.Errorf("%w: the import has no rows", ErrInvalid)
	}
	operation := captureNodeOp(scope.Operation, "writeplan")
	steps := stageWriteSteps(rows)
	if err := w.preflightStageRows(ctx, req, scope, operation, steps); err != nil {
		return ImportOutcome{}, err
	}
	receipts, err := w.importStageSteps(ctx, req, scope, operation, steps)
	if err != nil {
		return ImportOutcome{Receipts: receipts}, err
	}
	ordinal := uint64(0)
	if len(steps) > 0 {
		ordinal = steps[len(steps)-1].ordinal
	}
	proof, err := stageStopProof(scope, req, receipts, ordinal)
	if err != nil {
		return ImportOutcome{Receipts: receipts}, err
	}
	return ImportOutcome{Receipts: receipts, Proof: proof}, nil
}

// preflightStageRows checks every write of the import against the live
// tree before a single file is touched.
//
// The live bytes of a path have to be the bytes the pre-image holds, and
// a path that has to be created has to be absent in the live tree as
// well. A write that was already made is skipped: its receipt is the
// answer of the service, and the live tree already holds its result.
//
// A step that fails the check is a conflict, and the whole plan is
// refused: a partial import of a plan nobody approved is not a result.
func (w *Workspace) preflightStageRows(ctx context.Context, req StageImportRequest,
	scope StageScope, operation OperationID, steps []stageWriteStep) error {
	for _, step := range steps {
		stored, found, err := w.WriteReceiptAt(ctx, operation, step.ordinal)
		if err != nil {
			return err
		}
		if found && stored.Verified() {
			continue
		}
		state, err := w.readLiveState(ctx, req.Seat, scope, step.row.Path)
		if err != nil {
			return err
		}
		if step.parent {
			switch state.Type {
			case fileTypeAbsent, fileTypeDirectory:
			default:
				return fmt.Errorf(
					"fileversion: the parent %q holds a %s: %w",
					step.row.Path, state.Type, ErrWriteConflict)
			}
			continue
		}
		if !sameFileState(state, step.row.ExpectedF) {
			return fmt.Errorf(
				"fileversion: the live state of %q is not the state the plan expects: %w",
				step.row.Path, ErrWriteConflict)
		}
	}
	return nil
}

// readLiveState reads the live state of one path.
func (w *Workspace) readLiveState(ctx context.Context, seat *Seat, scope StageScope, path string) (FileState, error) {
	read, err := w.ReadForUpdate(ctx, seat, UpdateRequest{Path: path, Copy: scope.Copy})
	if err != nil {
		return FileState{}, err
	}
	return read.Credential.State, nil
}

// importStageSteps imports the writes of the plan, one at a time.
func (w *Workspace) importStageSteps(ctx context.Context, req StageImportRequest, scope StageScope,
	operation OperationID, steps []stageWriteStep) ([]WriteReceipt, error) {
	receipts := []WriteReceipt{}
	for _, step := range steps {
		// A write that was already made is answered with its receipt:
		// the import never applies the same ordinal twice.
		stored, found, err := w.WriteReceiptAt(ctx, operation, step.ordinal)
		if err != nil {
			return receipts, err
		}
		if found && stored.Verified() {
			receipts = append(receipts, stored)
			continue
		}
		read, err := w.ReadForUpdate(ctx, req.Seat, UpdateRequest{
			Path: step.row.Path, Copy: scope.Copy,
		})
		if err != nil {
			return receipts, err
		}
		write := WriteRequest{
			Operation: operation,
			Ordinal:   step.ordinal,
			Row:       step.row,
			Read:      read.Credential,
			Grant:     req.Grant,
			Limits:    req.Limits,
		}
		if step.row.DesiredF != nil {
			write.Mode = step.row.DesiredF.Mode
		}
		var receipt WriteReceipt
		if step.parent {
			receipt, err = w.EnsureParent(ctx, req.Seat, write)
			if err != nil {
				return receipts, err
			}
			receipts = append(receipts, receipt)
			continue
		}
		switch {
		case step.row.DesiredF == nil || step.row.DesiredF.Type == fileTypeAbsent:
			receipt, err = w.Delete(ctx, req.Seat, write)
		case step.row.DesiredF.Blob == nil:
			return receipts, fmt.Errorf("fileversion: the row of %q names no content object: %w",
				step.row.Path, ErrInvalid)
		default:
			data, readErr := w.captureBlob(*step.row.DesiredF.Blob)
			if readErr != nil {
				return receipts, readErr
			}
			write.Data = data
			if step.row.ExpectedF.Type == fileTypeAbsent {
				receipt, err = w.Create(ctx, req.Seat, write)
			} else {
				receipt, err = w.Replace(ctx, req.Seat, write)
			}
		}
		if err != nil {
			return receipts, err
		}
		receipts = append(receipts, receipt)
	}
	return receipts, nil
}

// stageStopProof makes the whole-operation stop proof of an import.
//
// The proof is made after the last write ordinal became durable, so it
// says that the write-back side finished. The receipt blob names the
// content the last write installed, or the digest of the plan when the
// last write installed none.
func stageStopProof(scope StageScope, req StageImportRequest, receipts []WriteReceipt, ordinal uint64) (StopProof, error) {
	if len(receipts) == 0 || ordinal == 0 {
		return StopProof{}, fmt.Errorf("%w: the import wrote nothing, so it has no ordinal", ErrInvalid)
	}
	blob := ""
	for index := len(receipts) - 1; index >= 0; index-- {
		if receipts[index].New != nil && receipts[index].New.Blob != nil {
			blob = *receipts[index].New.Blob
			break
		}
	}
	if blob == "" {
		// A plan of control steps installs no content object of its
		// own, so the proof names the tree of the candidate objects: it
		// is a published object and it names the exact plan that was
		// imported. The proof never names a name that no object holds.
		blob = req.CandidateTree
	}
	if blob == "" {
		return StopProof{}, fmt.Errorf(
			"%w: the import names no receipt of the write-back", ErrInvalid)
	}
	return StopProof{
		Stop: StopEvidence{
			Method:          stopMethodInitReap,
			IssuerID:        "stage",
			InstanceID:      string(scope.Operation),
			ExecutionDomain: "stage",
			ArmID:           req.Seal.SealID(),
			OperationID:     scope.Operation,
			Copy:            scope.Copy,
		},
		Disposition:      DispositionJoined,
		SealID:           req.Seal.SealID(),
		LastWriteOrdinal: ordinal,
		ReceiptBlob:      blob,
	}, nil
}

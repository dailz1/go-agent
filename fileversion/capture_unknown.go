package fileversion

import (
	"context"
	"fmt"
	"slices"
)

// The unknown write set.
//
// A call whose write set is unknown runs in a confined staging area: the
// work happens once in the stage, the producer is sealed and joined
// before its output is read, the sealed stage is compared with the
// pre-image, and the whole net plan is validated before anything is
// imported. The import itself goes through the write service, one row at
// a time, on the original execution chain.
//
// A refused call, a cancelled call and a failed producer import nothing:
// a partial staged result is never taken over, and the uncertain output
// stays in the stage for the recovery.

// StageRunner is the part of a confined staging area the capture lane
// drives. The stage of this package satisfies it.
type StageRunner interface {
	// Run admits the command once and returns its outcome. The outcome
	// is not a stop credential.
	Run(ctx context.Context, cmd Command) (Outcome, error)

	// ProveStopped seals the producer and joins its writers.
	ProveStopped(ctx context.Context) (ProducerSeal, error)

	// ExtractPlan returns the net change of the sealed stage.
	ExtractPlan(ctx context.Context, seal ProducerSeal) (*Plan, error)

	// Cleanup releases the stage once the whole operation stopped.
	Cleanup(ctx context.Context, stop OperationStop, end Disposition) error
}

// CaptureImportRequest is the import of a sealed staged plan.
type CaptureImportRequest struct {
	// Seat is the seat the call runs under.
	Seat *Seat

	// Handle is what the Pre admitted.
	Handle CaptureHandle

	// Stage is the confined staging area the work runs in.
	Stage StageRunner

	// Command is the work the stage admits.
	Command Command

	// Grant is the host copy-back grant for the exact rows.
	Grant Grant

	// Limits are the bounds of the import.
	Limits CaptureLimits
}

// ImportStaged runs the work in the stage and imports the sealed plan.
//
// The work runs once. The producer is sealed and joined before its
// output is read, the net plan is validated against the pre-image and the
// bounds, and the rows are imported one at a time through the write
// service.
func (w *Workspace) ImportStaged(ctx context.Context, req CaptureImportRequest) ([]WriteReceipt, error) {
	handle := req.Handle
	if req.Stage == nil {
		return nil, fmt.Errorf("fileversion: the import has no staging area: %w", ErrInvalid)
	}
	if _, err := req.Stage.Run(ctx, req.Command); err != nil {
		return nil, fmt.Errorf("fileversion: run the work in the staging area: %w", err)
	}
	seal, err := req.Stage.ProveStopped(ctx)
	if err != nil {
		return nil, fmt.Errorf("fileversion: seal the producer: %w", err)
	}
	plan, err := req.Stage.ExtractPlan(ctx, seal)
	if err != nil {
		return nil, fmt.Errorf("fileversion: extract the net plan: %w", err)
	}
	if plan == nil {
		return nil, fmt.Errorf("fileversion: the staging area sealed no net plan: %w", ErrInvalid)
	}
	rows, blocked, err := w.validateStagedPlan(handle, *plan, req.Grant, req.Limits)
	if err != nil {
		return nil, err
	}
	if err := w.syncWritePlan(ctx, handle, seal, *plan, req.Grant, rows, blocked); err != nil {
		return nil, err
	}
	return w.importRows(ctx, req, rows)
}

// validateStagedPlan checks the sealed plan against the pre-image, the
// scope and the bounds.
//
// Every row has to be inside the scope and has to expect the state the
// pre-image holds. The grant has to cover the digest of the plan. A row
// that cannot be imported is not silently dropped: it is reported as
// blocked and stays in the plan.
func (w *Workspace) validateStagedPlan(handle CaptureHandle, plan Plan, grant Grant,
	limits CaptureLimits) ([]PlanRow, []string, error) {
	scope := StageScope{
		Operation: handle.Operation, Copy: handle.Copy,
		Root: w.registration.CanonicalPath,
	}
	if err := plan.Validate(scope); err != nil {
		return nil, nil, err
	}
	if grant.GrantID == "" {
		return nil, nil, fmt.Errorf("fileversion: the import has no copy-back grant: %w", ErrApprovalRequired)
	}
	if grant.PlanOrScopeDigest != plan.Digest() {
		return nil, nil, fmt.Errorf("fileversion: the grant does not cover the digest of the plan: %w", ErrApprovalStale)
	}
	rows := plan.Rows()
	if limits.MaxPaths > 0 && int64(len(rows)) > limits.MaxPaths {
		return nil, nil, fmt.Errorf("fileversion: the plan holds %d rows, past the bound of %d: %w",
			len(rows), limits.MaxPaths, ErrOutputLimit)
	}
	if limits.MaxWrites > 0 && int64(len(rows)) > limits.MaxWrites {
		return nil, nil, fmt.Errorf("fileversion: the plan holds %d rows, past the bound of %d writes: %w",
			len(rows), limits.MaxWrites, ErrOutputLimit)
	}
	states, err := w.captureStates(handle.PreTree, captureRowPaths(rows))
	if err != nil {
		return nil, nil, err
	}
	blocked := []string{}
	accepted := make([]PlanRow, 0, len(rows))
	for _, row := range rows {
		if !handle.Scope.InScope(row.Path) {
			blocked = append(blocked, row.Path)
			continue
		}
		state, ok := states[row.Path]
		if !ok {
			state = FileState{Type: fileTypeAbsent}
		}
		if !sameFileState(state, row.ExpectedF) {
			blocked = append(blocked, row.Path)
			continue
		}
		accepted = append(accepted, row)
	}
	slices.Sort(blocked)
	return accepted, blocked, nil
}

// syncWritePlan writes the record that opens the write service to the
// rows of the sealed plan.
//
// The record roots the tree of the candidate objects and the tree of the
// blocked paths. Both stay alive until the operation settles, so a
// sweep cannot take the candidate objects away between the seal and the
// first live write.
func (w *Workspace) syncWritePlan(ctx context.Context, handle CaptureHandle, seal ProducerSeal, plan Plan,
	grant Grant, rows []PlanRow, blocked []string) error {
	candidates := map[string]Entry{}
	for _, row := range rows {
		if row.DesiredF == nil || row.DesiredF.Blob == nil {
			continue
		}
		hash, err := parseHash(*row.DesiredF.Blob)
		if err != nil {
			return err
		}
		candidates[row.Path] = Entry{Hash: hash, Size: row.DesiredF.Size, Mode: row.DesiredF.Mode}
	}
	candidateTree, staged, err := w.captureObjectTree(candidates)
	if err != nil {
		return err
	}
	// The candidates of the plan are published with this record, so they
	// are rooted before the first live write and cannot be swept away
	// between the seal and the write.
	for hash, object := range plan.staged {
		staged[hash] = object
	}
	blockerTree := ""
	if len(blocked) > 0 {
		leaves := map[string]any{}
		for _, path := range blocked {
			leaves[path] = captureBlocker{Path: path, Reason: "blocked"}
		}
		tree, objects, err := w.captureTree(leaves)
		if err != nil {
			return err
		}
		blockerTree = tree
		for hash, object := range objects {
			staged[hash] = object
		}
	}
	ask := &WritePlanAsk{
		Project:       w.project,
		CaptureOp:     handle.Operation,
		Copy:          handle.Copy,
		StageSealID:   seal.SealID(),
		NetPlanSeal:   capturePlanSeal(plan),
		Grant:         grant,
		CandidateTree: candidateTree,
		BlockerTree:   blockerTree,
	}
	out := &WritePlanOut{AtUTCns: timeNow().UnixNano()}
	err = w.withProject(ctx, func(idx *index) error {
		return w.appendCaptureRecord(captureNodeOp(handle.Operation, "writeplan"), "write_plan", ask, out, staged)
	})
	return err
}

// importRows imports the rows of the sealed plan through the write
// service, one row at a time.
//
// The rows keep their order, and every row is a write of its own: a
// refused row stops the import and leaves the earlier rows in place.
func (w *Workspace) importRows(ctx context.Context, req CaptureImportRequest, rows []PlanRow) ([]WriteReceipt, error) {
	handle := req.Handle
	receipts := make([]WriteReceipt, 0, len(rows))
	for index, row := range rows {
		read, err := w.ReadForUpdate(ctx, req.Seat, UpdateRequest{Path: row.Path, Copy: handle.Copy})
		if err != nil {
			return receipts, err
		}
		write := WriteRequest{
			Operation: captureNodeOp(handle.Operation, "writeplan"),
			Ordinal:   uint64(index + 1),
			Row:       row,
			Read:      read.Credential,
			Grant:     req.Grant,
			Limits:    req.Limits,
		}
		if row.DesiredF != nil {
			write.Mode = row.DesiredF.Mode
		}
		if row.DesiredF == nil || row.DesiredF.Type == fileTypeAbsent {
			receipt, err := w.Delete(ctx, req.Seat, write)
			if err != nil {
				return receipts, err
			}
			receipts = append(receipts, receipt)
			continue
		}
		if row.DesiredF.Blob == nil {
			return receipts, fmt.Errorf("fileversion: the row of %q names no content object: %w",
				row.Path, ErrInvalid)
		}
		data, err := w.captureBlob(*row.DesiredF.Blob)
		if err != nil {
			return receipts, err
		}
		write.Data = data
		var receipt WriteReceipt
		if row.ExpectedF.Type == fileTypeAbsent {
			receipt, err = w.Create(ctx, req.Seat, write)
		} else {
			receipt, err = w.Replace(ctx, req.Seat, write)
		}
		if err != nil {
			return receipts, err
		}
		receipts = append(receipts, receipt)
	}
	return receipts, nil
}

// captureBlocker is one leaf of the tree of blocked paths.
type captureBlocker struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// captureRowPaths lists the paths of the rows of a plan.
func captureRowPaths(rows []PlanRow) []string {
	paths := make([]string, 0, len(rows))
	for _, row := range rows {
		paths = append(paths, row.Path)
	}
	slices.Sort(paths)
	return paths
}

// capturePlanSeal seals the rows of a plan.
func capturePlanSeal(plan Plan) PlanSeal {
	rows := plan.Rows()
	return PlanSeal{
		PlanID: plan.Digest(), PartCount: 1, RowCount: uint64(len(rows)), Digest: plan.Digest(),
	}
}

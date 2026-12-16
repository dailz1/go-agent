package host

// The recorded start conflict of the thread.

import (
	"context"
	"fmt"

	"github.com/dailz1/go-agent/fileversion"
)

// ResolveStartConflict records one decision about the recorded start
// conflict of the thread.
//
// The entry reads the ledger first: the conflict has to be open, its duty
// the open duty of the thread, and this session the holder of that duty.
// It then takes the write seat of the copy for the call and hands the
// decision to the version layer, which compares it with the recorded
// conflict and appends the conflict_decision record under the project
// lock. The seat is released once the record is durable.
//
// The entry executes nothing: it writes no managed file, it admits no
// prompt and it queues nothing. The lane of the decision starts through
// the handoff once the run and its writers exited, and a separate-directory
// choice leaves the conversation of the thread where it is.
func (s *Session) ResolveStartConflict(ctx context.Context, req ConflictDecision) (OperationStatus, error) {
	if err := s.checkOpen(); err != nil {
		return OperationStatus{}, err
	}
	if err := requireExplicitThread(req.Thread); err != nil {
		return OperationStatus{}, err
	}
	if req.ConflictID == "" {
		return OperationStatus{}, fmt.Errorf("fileversion/host: the decision names no conflict: %w", fileversion.ErrInvalid)
	}
	if !req.Operation.Valid() {
		return OperationStatus{}, fmt.Errorf("fileversion/host: the decision names no operation: %w", fileversion.ErrInvalid)
	}
	if req.Thread != s.thread {
		return OperationStatus{}, fmt.Errorf("fileversion/host: the decision names the thread %q, the session holds %q: %w",
			req.Thread, s.thread, fileversion.ErrInvalid)
	}
	var ledger fileversion.LedgerState
	if err := s.withProject(func() error {
		var err error
		ledger, err = s.ledger.ReadLedger(ctx)
		return err
	}); err != nil {
		return OperationStatus{}, err
	}
	var conflict *fileversion.ConflictSummary
	for i := range ledger.Conflicts {
		if ledger.Conflicts[i].ConflictID == req.ConflictID {
			conflict = &ledger.Conflicts[i]
		}
	}
	if conflict == nil {
		return OperationStatus{}, fmt.Errorf("fileversion/host: the conflict %q is not open: %w", req.ConflictID, fileversion.ErrNotFound)
	}
	var duty *fileversion.ObligationSummary
	for i := range ledger.Obligations {
		candidate := &ledger.Obligations[i]
		if candidate.Thread.StoreNamespace == s.store.Namespace && candidate.Thread.ThreadID == s.thread {
			duty = candidate
			break
		}
	}
	if duty == nil || duty.Obligation != conflict.Obligation {
		held := "none"
		if duty != nil {
			held = string(duty.Obligation)
		}
		return OperationStatus{}, fmt.Errorf("fileversion/host: the conflict %q belongs to the duty %q, the thread %q holds %s: %w",
			req.ConflictID, conflict.Obligation, req.Thread, held, fileversion.ErrInvalid)
	}
	if duty.Owner.HolderID != s.holderID {
		return OperationStatus{}, fmt.Errorf("fileversion/host: the duty %q belongs to the holder %q, this session holds %q: %w",
			duty.Obligation, duty.Owner.HolderID, s.holderID, fileversion.ErrInvalid)
	}
	var result fileversion.ConflictResolutionResult
	err := s.withProject(func() error {
		seat, err := s.workspace.Acquire(ctx, fileversion.AdmissionRequest{
			CopyID: s.copyID, Thread: s.threadRef(), Mode: "write",
		})
		if err != nil {
			return err
		}
		defer func() { _ = seat.Release(context.WithoutCancel(ctx)) }()
		result, err = seat.ResolveStartConflict(ctx, fileversion.ConflictResolution{
			Operation:            req.Operation,
			Seat:                 seat,
			Owner:                duty.Owner,
			Obligation:           duty.Obligation,
			ConflictID:           req.ConflictID,
			Copy:                 req.Copy,
			OriginalV:            req.OriginalV,
			ObservedHead:         req.ObservedHead,
			DecisionID:           req.DecisionID,
			Choice:               req.Choice,
			Selection:            req.Selection,
			SupersedesDecisionID: req.Supersedes,
			ExpectedDecision:     req.Expected,
		})
		return err
	})
	if err != nil {
		return OperationStatus{}, err
	}
	return OperationStatus{
		ID:   req.Operation,
		Kind: "conflict_decision",
		Done: result.Status == fileversion.ConflictCompleted,
	}, nil
}

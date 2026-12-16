package fileversion

import (
	"context"
	"fmt"
	"slices"
)

// The checks of the capture lane.
//
// The Pre checks run before a byte is read: the guard of the round, the
// policy, the stop capability, the bounds and the physical reservations.
// The recheck runs again under the project lock, where the copy, the
// generation, the obligation and the line head are compared with what the
// caller expected. The same-round guard of the host is the grant itself:
// it is bound to one request attempt and one set of copied arguments, and
// a grant of another round or other arguments is refused here.

// checkCapture checks the request against the ledger and the caller.
func (w *Workspace) checkCapture(ctx context.Context, req CaptureRequest, targets int) error {
	if req.Seat == nil {
		return fmt.Errorf("fileversion: the capture has no seat: %w", ErrInvalid)
	}
	if !req.Operation.Valid() {
		return fmt.Errorf("fileversion: the capture names no operation: %w", ErrInvalid)
	}
	if req.Obligation == "" {
		return fmt.Errorf("fileversion: the capture names no obligation: %w", ErrInvalid)
	}
	if req.Seat.CopyID() != req.Copy.CopyID {
		return fmt.Errorf("fileversion: the seat holds the copy %q, not %q: %w",
			req.Seat.CopyID(), req.Copy.CopyID, ErrInvalid)
	}
	if req.Seat.Identity() != w.rootID {
		return fmt.Errorf("fileversion: the seat does not hold this root: %w", ErrRootChanged)
	}
	if _, held := activeSeats.Load(seatKey{repo: w.store.info.id, copyID: req.Copy.CopyID}); !held {
		return fmt.Errorf("fileversion: the seat of the copy %q is not held: %w", req.Copy.CopyID, ErrInvalid)
	}
	if req.Limits.MaxPaths <= 0 {
		return fmt.Errorf("fileversion: the capture has no bound of paths: %w", ErrInvalid)
	}
	if int64(targets) > req.Limits.MaxPaths {
		return fmt.Errorf("fileversion: the call names %d paths, past the bound of %d: %w",
			targets, req.Limits.MaxPaths, ErrOutputLimit)
	}
	if err := checkCaptureGrant(req); err != nil {
		return err
	}
	if err := checkCapturePlan(req); err != nil {
		return err
	}
	return w.withProject(ctx, func(idx *index) error {
		return w.checkCaptureLedger(idx, req)
	})
}

// checkCapturePlan compares the request with the approved plan.
//
// The rows are recomputed into the digest the grant carries: a plan that
// is not the sealed one, or that does not hold the rows it announces, is
// refused before a byte is read.
func checkCapturePlan(req CaptureRequest) error {
	if req.UnknownSet {
		return nil
	}
	if digest := planPartDigest(req.Rows); digest != req.Plan.Digest {
		return fmt.Errorf("fileversion: the plan rows are not the sealed plan: %w", ErrApprovalStale)
	}
	if uint64(len(req.Rows)) != req.Plan.RowCount {
		return fmt.Errorf("fileversion: the plan announces %d rows, the request carries %d: %w",
			req.Plan.RowCount, len(req.Rows), ErrApprovalStale)
	}
	return nil
}

// captureApprovedPaths returns the paths the approved rows name.
//
// The rows are the approved parameters of the call: the lane reads these
// paths and the ancestors they need, and nothing else.
func captureApprovedPaths(rows []PlanRow) ([]string, error) {
	paths := make([]string, 0, len(rows))
	for _, row := range rows {
		paths = append(paths, row.Path)
	}
	paths, err := targetPaths(paths)
	if err != nil {
		return nil, err
	}
	slices.Sort(paths)
	return paths, nil
}

// checkCaptureTargets compares the requested paths with the approved plan.
//
// A path the approved rows do not name is refused before anything is
// read: the call may not touch a path the approval does not cover.
func checkCaptureTargets(targets, approved []string) error {
	for _, path := range targets {
		if !slices.Contains(approved, path) {
			return fmt.Errorf("fileversion: the path %q is not in the approved plan: %w",
				path, ErrApprovalStale)
		}
	}
	return nil
}

// checkCaptureGrant compares the grant with the call it was issued for.
//
// The request attempt, the copied arguments, the registration, the source
// copy, the source version and the recomputed plan all have to match. A
// grant of another round, another attempt or other arguments is refused
// before anything is read.
func checkCaptureGrant(req CaptureRequest) error {
	grant := req.Grant
	if grant.GrantID == "" {
		return fmt.Errorf("fileversion: the call has no grant: %w", ErrApprovalRequired)
	}
	if grant.Request != req.Call.Request {
		return fmt.Errorf("fileversion: the grant belongs to another attempt: %w", ErrApprovalStale)
	}
	if grant.ArgsSHA256 != req.Call.ArgsSHA256 || grant.ArgsByteLength != req.Call.ArgsByteLength {
		return fmt.Errorf("fileversion: the grant was issued for other arguments: %w", ErrApprovalStale)
	}
	if grant.RegistrationID != req.Call.RegistrationID {
		return fmt.Errorf("fileversion: the grant belongs to another registration: %w", ErrApprovalStale)
	}
	if grant.SourceC.CopyID != req.Copy.CopyID {
		return fmt.Errorf("fileversion: the grant belongs to the copy %q: %w",
			grant.SourceC.CopyID, ErrApprovalRequired)
	}
	if grant.SourceV != req.Base {
		return fmt.Errorf("fileversion: the grant was issued for another version: %w", ErrApprovalStale)
	}
	if grant.ExpiryUTCns > 0 && timeNow().UnixNano() > grant.ExpiryUTCns {
		return fmt.Errorf("fileversion: the grant expired: %w", ErrApprovalStale)
	}
	if req.UnknownSet {
		if grant.PlanOrScopeDigest != req.Scope.Hash {
			return fmt.Errorf("fileversion: the grant was issued for another scope: %w", ErrApprovalStale)
		}
		return nil
	}
	if grant.PlanOrScopeDigest != req.Plan.Digest {
		return fmt.Errorf("fileversion: the grant was issued for another plan: %w", ErrApprovalStale)
	}
	return nil
}

// checkCaptureLedger compares the request with the projection: the copy,
// its generation, the obligation, the stop evidence and the physical
// reservations.
func (w *Workspace) checkCaptureLedger(idx *index, req CaptureRequest) error {
	state, ok := idx.ext.copies[req.Copy.CopyID]
	if !ok {
		return fmt.Errorf("fileversion: the copy %q is not registered: %w", req.Copy.CopyID, ErrNotFound)
	}
	if state.Registration.RegistrationID != w.registration.RegistrationID {
		return fmt.Errorf("fileversion: the copy %q belongs to another root: %w", req.Copy.CopyID, ErrRootChanged)
	}
	if state.Generation != req.Copy.Generation {
		return fmt.Errorf("fileversion: the copy %q is at generation %d, the request names %d: %w",
			req.Copy.CopyID, state.Generation, req.Copy.Generation, ErrGenerationChanged)
	}
	obligation, ok := idx.ext.obligations[string(req.Obligation)]
	if !ok {
		return fmt.Errorf("fileversion: the obligation %q is not open: %w", req.Obligation, ErrNotFound)
	}
	if obligation.Copy.CopyID != req.Copy.CopyID {
		return fmt.Errorf("fileversion: the obligation %q belongs to another copy: %w", req.Obligation, ErrInvalid)
	}
	if req.Stop.OperationID != "" && req.Stop.OperationID != req.Operation {
		return fmt.Errorf("fileversion: the stop evidence belongs to operation %q: %w",
			req.Stop.OperationID, ErrOperationMismatch)
	}
	if req.Stop.Copy.CopyID != "" && req.Stop.Copy.CopyID != req.Copy.CopyID {
		return fmt.Errorf("fileversion: the stop evidence belongs to copy %q: %w",
			req.Stop.Copy.CopyID, ErrOperationMismatch)
	}
	for _, id := range req.ReservationIDs {
		reservation, ok := idx.ext.reservations[id]
		if !ok {
			return fmt.Errorf("fileversion: the reservation %q is not held: %w", id, ErrNotFound)
		}
		if reservation.Released {
			return fmt.Errorf("fileversion: the reservation %q was released: %w", id, ErrInvalid)
		}
	}
	return nil
}

// recheckAdmission compares the copy and the expected line head again,
// under the project lock, right before the preparation is written.
//
// A head that already moved is refused: the caller has to branch
// explicitly or rebind, and the pre-image is never published as the
// shared line head.
func (w *Workspace) recheckAdmission(idx *index, req CaptureRequest, head NodeID) error {
	if err := w.checkCaptureLedger(idx, req); err != nil {
		return err
	}
	if !idx.alive(head) {
		return fmt.Errorf("fileversion: node %v is not alive: %w", head, ErrNotFound)
	}
	line, ok := idx.lines[req.Base.LineID]
	if !ok {
		return fmt.Errorf("fileversion: the line %v: %w", req.Base.LineID, ErrNotFound)
	}
	if line.Head != head {
		return fmt.Errorf("fileversion: the line head is %v, not %v: an explicit branch or a rebind is required: %w",
			line.Head, head, ErrStartConflict)
	}
	return nil
}

// checkStopProof checks the stop proof of a Post.
//
// Only the whole-operation stop opens the live post-read. A proof that
// names another operation or another copy, or that carries no seal, is
// refused: a process that exited, an RPC that returned and a deadline
// that passed are not stop proofs.
func checkStopProof(handle CaptureHandle, proof StopProof) error {
	if proof.Stop.OperationID != "" && proof.Stop.OperationID != handle.Operation {
		return fmt.Errorf("fileversion: the stop proof belongs to operation %q: %w",
			proof.Stop.OperationID, ErrOperationMismatch)
	}
	if proof.Stop.Copy.CopyID != "" && proof.Stop.Copy.CopyID != handle.Copy.CopyID {
		return fmt.Errorf("fileversion: the stop proof belongs to copy %q: %w",
			proof.Stop.Copy.CopyID, ErrOperationMismatch)
	}
	switch proof.Disposition {
	case DispositionNeverStarted:
		if proof.LastWriteOrdinal != 0 {
			return fmt.Errorf("fileversion: an operation that never started has no write ordinal: %w", ErrInvalid)
		}
	case DispositionJoined:
		if proof.LastWriteOrdinal == 0 {
			return fmt.Errorf("fileversion: a joined operation has no write ordinal: %w", ErrInvalid)
		}
		if proof.ReceiptBlob == "" {
			return fmt.Errorf("fileversion: a joined operation names no receipt: %w", ErrInvalid)
		}
	default:
		return fmt.Errorf("fileversion: unknown stop disposition %q: %w", proof.Disposition, ErrInvalid)
	}
	if proof.SealID == "" {
		return fmt.Errorf("fileversion: the stop proof names no seal: %w", ErrInvalid)
	}
	return nil
}

// recordStop writes the durable stop evidence of an operation.
//
// The record is the proof; the value that reaches the Post is its
// checked form. A retry of the same operation and the same proof answers
// with the record that is already there.
func (w *Workspace) recordStop(ctx context.Context, handle CaptureHandle, proof StopProof) error {
	ask := &StoppedAsk{
		Project: w.project,
		OwnerOp: handle.Operation,
		Copy:    handle.Copy,
		Proof:   proof,
	}
	out := &StoppedOut{AtUTCns: timeNow().UnixNano()}
	err := w.withProject(ctx, func(idx *index) error {
		return w.appendCaptureRecord(captureNodeOp(handle.Operation, "stopped"), "stopped", ask, out, nil)
	})
	return err
}

// SealNeverStarted settles a call that was admitted but never ran.
//
// A call that is cancelled between the Pre and the Execute has no Post.
// The cleanup proves that it never started, records the stop evidence and
// settles the file operation without executing anything. A call whose
// launch is ambiguous is not settled this way: it stays pending.
func (w *Workspace) SealNeverStarted(ctx context.Context, handle CaptureHandle, proof StopProof) error {
	if proof.Disposition != DispositionNeverStarted {
		return fmt.Errorf("fileversion: the disposition %q does not prove a call that never started: %w",
			proof.Disposition, ErrInvalid)
	}
	if err := checkStopProof(handle, proof); err != nil {
		return err
	}
	return w.recordStop(ctx, handle, proof)
}

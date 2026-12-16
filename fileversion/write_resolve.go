package fileversion

import (
	"context"
	"fmt"
	"slices"
)

// The resolution of one write.
//
// The resolution compares the request with the ledger before anything is
// written: the copy and its current generation, the owner operation and
// its grant, the approved row and its actions, the read credential and the
// unspent bounds. The live tree is read afterwards, so a path that is a
// link, a special file or under a protected path is refused before a
// candidate is prepared.

// resolveWrite checks the request and reads everything the mutation needs.
// It runs before the candidate is prepared and before the intent is
// written, so a refused request leaves nothing behind.
func (w *Workspace) resolveWrite(ctx context.Context, seat *Seat, req WriteRequest, action string) (writePlan, error) {
	plan := writePlan{action: action, path: req.Row.Path, copy: req.Read.Copy}
	if seat == nil {
		return plan, fmt.Errorf("fileversion: the write has no seat: %w", ErrInvalid)
	}
	if err := validChangePath(req.Row.Path); err != nil {
		return plan, err
	}
	if req.Operation == "" || req.Ordinal == 0 {
		return plan, fmt.Errorf("fileversion: the write names no operation or no ordinal: %w", ErrInvalid)
	}
	if seat.CopyID() != req.Read.Copy.CopyID {
		return plan, fmt.Errorf("fileversion: the credential belongs to the copy %q, not to %q: %w",
			req.Read.Copy.CopyID, seat.CopyID(), ErrStaleRead)
	}
	if req.Read.Path != req.Row.Path {
		return plan, fmt.Errorf("fileversion: the credential names %q, not %q: %w",
			req.Read.Path, req.Row.Path, ErrStaleRead)
	}
	if !slices.Contains(req.Row.AllowedActions, action) {
		return plan, fmt.Errorf("fileversion: the approval of %q does not allow %q: %w",
			req.Row.Path, action, ErrApprovalStale)
	}
	plan.candidate = candidateState(action, req)
	plan.proposed = plan.candidate
	plan.proposed.Blob = nil
	err := w.withProject(ctx, func(idx *index) error {
		return w.resolveAgainstLedger(idx, seat, req, action, &plan)
	})
	if err != nil {
		return plan, err
	}
	if plan.done != nil {
		return plan, nil
	}
	return plan, w.resolveAgainstTree(&plan, req)
}

// checkWriteGrant checks that the write acts on a live authorization of
// its own copy.
func checkWriteGrant(req WriteRequest) error {
	if req.Grant.GrantID == "" {
		return fmt.Errorf("fileversion: the write has no grant: %w", ErrApprovalRequired)
	}
	if req.Grant.SourceC.CopyID != req.Read.Copy.CopyID {
		return fmt.Errorf("fileversion: the grant belongs to the copy %q: %w",
			req.Grant.SourceC.CopyID, ErrApprovalRequired)
	}
	if req.Grant.ExpiryUTCns > 0 && timeNow().UnixNano() > req.Grant.ExpiryUTCns {
		return fmt.Errorf("fileversion: the grant expired: %w", ErrApprovalStale)
	}
	return nil
}

// checkWriteBounds checks the unspent bounds of the operation and of the
// row. A deletion and a directory control step carry no new bytes.
func checkWriteBounds(req WriteRequest, action string) error {
	if req.Limits.MaxWrites > 0 && int64(req.Ordinal) > req.Limits.MaxWrites {
		return fmt.Errorf("fileversion: the write %d is past the bound of %d writes: %w",
			req.Ordinal, req.Limits.MaxWrites, ErrOutputLimit)
	}
	if action == writeActionDelete || action == writeActionEnsureParent {
		return nil
	}
	if req.Limits.MaxFileBytes > 0 && int64(len(req.Data)) > req.Limits.MaxFileBytes {
		return fmt.Errorf("fileversion: the new content is %d bytes, past the bound of %d: %w",
			len(req.Data), req.Limits.MaxFileBytes, ErrOutputLimit)
	}
	if req.Row.MaxNewBytes > 0 && int64(len(req.Data)) > req.Row.MaxNewBytes {
		return fmt.Errorf("fileversion: the new content is %d bytes, past the bound of %d of the row: %w",
			len(req.Data), req.Row.MaxNewBytes, ErrOutputLimit)
	}
	return nil
}

// resolveAgainstLedger compares the request with the projection: the copy
// and its generation, the owner operation and its grant, and the last
// verified write of the path.
func (w *Workspace) resolveAgainstLedger(idx *index, seat *Seat, req WriteRequest, action string, plan *writePlan) error {
	// The state the write expects: the approved row for the first write of
	// a path, the last verified state for the writes after it.
	previous, old, err := previousWrite(idx, req.Operation, req.Row.Path, req.Ordinal)
	if err != nil {
		return err
	}
	plan.previous = previous
	plan.old = old
	if previous == nil {
		plan.old = req.Row.ExpectedF
	}
	// A write is never applied twice. The intent of an earlier attempt at
	// the same ordinal answers the call, and an intent that asks for
	// another change is a mismatch.
	if stored, ok := intentAsk(idx, req.Operation, req.Ordinal); ok {
		if !sameIntent(stored, *plan, req) {
			return fmt.Errorf("fileversion: the write %d of %q asks for another change: %w",
				req.Ordinal, req.Operation, ErrOperationMismatch)
		}
		ask, found := receiptOf(idx, req.Operation, req.Ordinal)
		if !found {
			return fmt.Errorf("fileversion: the write %d of %q was started and did not finish: %w",
				req.Ordinal, req.Operation, ErrRecoveryRequired)
		}
		receipt := receiptFromAsk(ask)
		plan.done = &receipt
		return nil
	}
	if err := checkWriteGrant(req); err != nil {
		return err
	}
	if err := checkWriteBounds(req, action); err != nil {
		return err
	}
	state, ok := idx.ext.copies[seat.CopyID()]
	if !ok {
		return fmt.Errorf("fileversion: the copy %q is not registered: %w", seat.CopyID(), ErrNotFound)
	}
	if state.Registration.RegistrationID != w.registration.RegistrationID {
		return fmt.Errorf("fileversion: the copy %q belongs to another root: %w", seat.CopyID(), ErrRootChanged)
	}
	if seat.Identity() != w.rootID {
		return fmt.Errorf("fileversion: the seat does not hold this root: %w", ErrRootChanged)
	}
	if req.Read.Copy.Generation != state.Generation {
		return fmt.Errorf("fileversion: the copy %q is at generation %d, the credential names %d: %w",
			seat.CopyID(), state.Generation, req.Read.Copy.Generation, ErrStaleRead)
	}
	kind, err := ownerKind(idx, req.Operation)
	if err != nil {
		return err
	}
	if kind == "rehome_prepared" {
		if err := checkRelocationMarkerWrite(idx, req, *plan); err != nil {
			return err
		}
	}
	if err := checkOwnerGrant(idx, req.Operation, kind, req.Grant); err != nil {
		return err
	}
	blocked, err := blockedWrite(idx, req.Operation, req.Ordinal)
	if err != nil {
		return err
	}
	if blocked {
		return fmt.Errorf("fileversion: an earlier write of %q is indeterminate: %w",
			req.Operation, ErrRecoveryRequired)
	}
	if previous == nil {
		if req.Row.ReadID != "" && req.Row.ReadID != req.Read.ReadID {
			return fmt.Errorf("fileversion: the approval of %q was built from the read %q: %w",
				req.Row.Path, req.Row.ReadID, ErrApprovalStale)
		}
	}
	if !sameFileState(plan.old, req.Read.State) {
		return fmt.Errorf("fileversion: the credential does not stand for the state %q expects: %w",
			req.Row.Path, ErrStaleRead)
	}
	return checkDesiredState(req, plan)
}

// ownerKind returns the kind of the record that owns the write.
func ownerKind(idx *index, op OperationID) (string, error) {
	for _, kind := range []string{"prepared", "write_plan", "restore_prepared", "dir_identity", "save_intent", "rehome_prepared"} {
		if info, ok := idx.ext.records[recordKey(string(op), kind)]; ok {
			return info.Kind, nil
		}
	}
	return "", fmt.Errorf("fileversion: the operation %q holds no write lane record: %w", op, ErrApprovalRequired)
}

// checkOwnerGrant compares the grant of the write with the grant of the
// record that owns it. The switch lane carries its own consent and is not
// compared here.
func checkOwnerGrant(idx *index, op OperationID, kind string, grant Grant) error {
	owner, ok := ownerGrant(idx, op, kind)
	if !ok {
		return nil
	}
	if owner.GrantID != grant.GrantID {
		return fmt.Errorf("fileversion: the write acts on the grant %q, the operation holds %q: %w",
			grant.GrantID, owner.GrantID, ErrApprovalStale)
	}
	if owner.ArgsSHA256 != grant.ArgsSHA256 {
		return fmt.Errorf("fileversion: the write acts on other arguments than the operation holds: %w",
			ErrApprovalStale)
	}
	return nil
}

// ownerGrant returns the grant of the record that owns the write.
func ownerGrant(idx *index, op OperationID, kind string) (Grant, bool) {
	r, ok := idx.receipts[receiptKey{string(op), kind}]
	if !ok {
		return Grant{}, false
	}
	switch kind {
	case "prepared":
		var ask PreparedAsk
		if err := decodeCanonicalShape(r.ask, &ask); err != nil {
			return Grant{}, false
		}
		return ask.Grant, true
	case "write_plan":
		var ask WritePlanAsk
		if err := decodeCanonicalShape(r.ask, &ask); err != nil {
			return Grant{}, false
		}
		return ask.Grant, true
	}
	return Grant{}, false
}

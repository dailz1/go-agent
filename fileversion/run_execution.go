package fileversion

// The execution lane of the run.
//
// The establishment needs one of the three witnesses; the exit records the
// result of the joined invocation and releases no seat. A duty that never
// reached a run is closed with one of the two no-run reasons: it installs
// no node and leaves no save point.
//
// A successor takes a duty over on the same physical seat: the claim raises
// the epoch and retargets the completion authority.

import (
	"context"
	"fmt"
)

// ExecutionRecord records the establishment or the exit of one invocation.
type ExecutionRecord struct {
	// Operation is the host-issued operation ID of the record.
	Operation OperationID

	// Obligation names the duty the record belongs to.
	Obligation ObligationID

	// Kind is "established" or "exit".
	Kind string

	// Owner is the holder of the seat.
	Owner Owner

	// Start is the record reference of the opened obligation.
	Start RecordRef

	// Witness is the establishment witness: directRequest, exitToken or
	// confirmedDurableStart.
	Witness string

	// KernelRunID is the opaque identity of the one session record that
	// proves the invocation. The host never decodes its payload.
	KernelRunID string

	// ExitClass is the class of the joined invocation's exit.
	ExitClass string

	// ExitToken is the settlement token of the joined invocation.
	ExitToken string

	// FinalSentence is the last sentence of the joined invocation.
	FinalSentence string

	// Truncated reports that the joined invocation was cut short.
	Truncated bool

	// LastC is the copy state the joined invocation left behind.
	LastC CopyState
}

// ExecutionResult is what one execution record committed.
type ExecutionResult struct {
	// Established reports that the invocation entered the session.
	Established bool

	// Exited reports that the joined invocation was recorded.
	Exited bool
}

// RecordExecution records the establishment or the exit of one invocation.
//
// The establishment marks the opening publishable; it names one of the
// three witnesses and the opaque identity of the session record that proves
// the invocation. The exit records the result of the joined invocation; it
// releases no seat and asserts nothing about the writers outside the run.
func (w *Workspace) RecordExecution(ctx context.Context, req ExecutionRecord) (ExecutionResult, error) {
	if !req.Operation.Valid() {
		return ExecutionResult{}, fmt.Errorf("fileversion: the execution record names no operation: %w", ErrInvalid)
	}
	if req.Obligation == "" {
		return ExecutionResult{}, fmt.Errorf("fileversion: the execution record names no duty: %w", ErrInvalid)
	}
	var result ExecutionResult
	err := w.withProject(ctx, func(idx *index) error {
		switch req.Kind {
		case "established":
			ask := &RunEstablishedAsk{
				Project:     w.project,
				Obligation:  req.Obligation,
				StartRef:    req.Start,
				Witness:     req.Witness,
				KernelRunID: req.KernelRunID,
			}
			out := &RunEstablishedOut{AtUTCns: timeNow().UnixNano()}
			if _, _, err := w.appendRunRecord(req.Operation, "run_established", ask, out); err != nil {
				return err
			}
			result.Established = true
		case "exit":
			ask := &RunExitAsk{
				Project:       w.project,
				Obligation:    req.Obligation,
				Owner:         req.Owner,
				LastC:         req.LastC,
				ExitToken:     req.ExitToken,
				ExitClass:     req.ExitClass,
				FinalSentence: req.FinalSentence,
				Truncated:     req.Truncated,
			}
			out := &RunExitOut{AtUTCns: timeNow().UnixNano()}
			if _, _, err := w.appendRunRecord(req.Operation, "run_exit", ask, out); err != nil {
				return err
			}
			result.Exited = true
		default:
			return fmt.Errorf("fileversion: unknown execution record kind %q: %w", req.Kind, ErrInvalid)
		}
		return nil
	})
	if err != nil {
		return ExecutionResult{}, err
	}
	return result, nil
}

// CloseObligationRequest closes a duty that reached no run.
type CloseObligationRequest struct {
	// Operation is the host-issued operation ID of the record.
	Operation OperationID

	// Obligation names the duty the record closes.
	Obligation ObligationID

	// Owner is the holder of the seat.
	Owner Owner

	// LastC is the copy state the duty left behind.
	LastC CopyState

	// SaveOp is the operation ID of the save the duty owed.
	SaveOp OperationID

	// Reason is setupNotEstablished or cancelledReadOnlyResume.
	Reason string

	// SessionProof names the session record the host checked.
	SessionProof *SessionRef

	// Redirect completes the redirect that froze the duty. A frozen duty
	// closes only with it; an unfrozen duty carries none.
	Redirect *RedirectCompletion
}

// CloseObligation closes a duty that produced no save point.
//
// The two no-run reasons and the switched reason are the ones this call
// accepts: a duty that reached no run installed no node and left the tree
// as it was, and a duty whose round switched the copy has the switch
// commit as its file side.
func (w *Workspace) CloseObligation(ctx context.Context, req CloseObligationRequest) error {
	if !req.Operation.Valid() {
		return fmt.Errorf("fileversion: the closing record names no operation: %w", ErrInvalid)
	}
	switch req.Reason {
	case "setupNotEstablished", "cancelledReadOnlyResume", "switched":
	default:
		return fmt.Errorf("fileversion: unknown closing reason %q: %w", req.Reason, ErrInvalid)
	}
	err := w.withProject(ctx, func(idx *index) error {
		ask := &ObligationFinishAsk{
			Project:          w.project,
			Obligation:       req.Obligation,
			Owner:            req.Owner,
			LastC:            req.LastC,
			SaveOp:           req.SaveOp,
			Reason:           req.Reason,
			SessionProof:     req.SessionProof,
			RedirectComplete: redirectCompleteOf(req.Redirect),
		}
		askBytes, err := encodeCanonical(ask)
		if err != nil {
			return fmt.Errorf("fileversion: encode the closing ask: %w", err)
		}
		// The retry of a recorded closing answers with its receipt: the
		// duty is finished by then and the checks below would refuse it.
		if prior, err := idx.lookupReceipt(string(req.Operation), "obligation_finish", "obligation_finish", askBytes); err != nil {
			return err
		} else if prior.seq != 0 {
			return nil
		}
		obligation, open := idx.ext.obligations[string(req.Obligation)]
		if !open || obligation.Finished {
			return fmt.Errorf("fileversion: the duty %q is not open: %w", req.Obligation, ErrNotFound)
		}
		// The holder that holds the duty closes it: a stale holder of an
		// earlier epoch releases nothing, the same rule the savepoint and
		// the redirect completion apply.
		if obligation.Owner != req.Owner {
			return fmt.Errorf("fileversion: the duty %q belongs to the holder %q at the epoch %d: %w",
				req.Obligation, obligation.Owner.HolderID, obligation.Owner.ClaimEpoch, ErrInvalid)
		}
		out := &ObligationFinishOut{AtUTCns: timeNow().UnixNano()}
		_, _, err = w.appendRunRecord(req.Operation, "obligation_finish", ask, out)
		return err
	})
	return err
}

// OpeningOperation names the scan operation of one duty.
func OpeningOperation(obligation ObligationID) OperationID {
	return OperationID(string(obligation) + ":opening")
}

// SaveOperation names the save operation of one duty.
func SaveOperation(obligation ObligationID) OperationID {
	return OperationID(string(obligation) + ":save")
}

// ClaimObligationRequest hands the completion authority of one duty to the
// successor that owns the same physical seat.
type ClaimObligationRequest struct {
	// Operation is the host-issued operation ID of the record.
	Operation OperationID

	// Obligation names the duty the claim belongs to.
	Obligation ObligationID

	// Copy is the physical copy the successor sits on.
	Copy CopyState

	// PreviousOwner is the holder the duty belonged to.
	PreviousOwner Owner

	// NewOwner is the holder that takes the duty over.
	NewOwner Owner
}

// ClaimObligation takes one duty over on the same physical seat.
//
// The claim retargets the completion authority and raises the epoch; it
// neither adds nor releases a reference, and it asserts nothing about the
// writers of the previous holder.
func (w *Workspace) ClaimObligation(ctx context.Context, req ClaimObligationRequest) error {
	if !req.Operation.Valid() {
		return fmt.Errorf("fileversion: the claim names no operation: %w", ErrInvalid)
	}
	err := w.withProject(ctx, func(idx *index) error {
		ask := &ObligationClaimAsk{
			Project:       w.project,
			Obligation:    req.Obligation,
			Copy:          req.Copy,
			PreviousOwner: req.PreviousOwner,
			NewOwner:      req.NewOwner,
		}
		out := &ObligationClaimOut{AtUTCns: timeNow().UnixNano()}
		_, _, err := w.appendRunRecord(req.Operation, "obligation_claim", ask, out)
		return err
	})
	return err
}

// OpeningRecord is the committed opening of one duty.
type OpeningRecord struct {
	// Ref is the record reference of the committed opening.
	Ref RecordRef

	// Node is the committed node of the opening.
	Node NodeID

	// Line is the line the node belongs to.
	Line LineID

	// Window is the observation window of the attempt that settled.
	Window ScanWindow

	// Manual are the paths the opening changed outside the agent.
	Manual []string

	// Generation is the generation of the copy the opening ran against.
	Generation uint64
}

// CommittedOpening returns the opening one duty already committed.
//
// The takeover of a duty reuses the opening it published: the record of the
// scan is the one result every consumer of the duty reads.
func (w *Workspace) CommittedOpening(ctx context.Context, obligation ObligationID) (OpeningRecord, bool, error) {
	var out OpeningRecord
	found := false
	err := w.withProject(ctx, func(idx *index) error {
		receipt, ok := idx.receipts[receiptKey{string(OpeningOperation(obligation)), "scan_result"}]
		if !ok {
			return nil
		}
		var ask ScanResultAsk
		var result ScanResultOut
		if err := decodeAskInto(receipt.ask, &ask); err != nil {
			return err
		}
		if err := decodeOutInto(receipt.out, &result); err != nil {
			return err
		}
		if ask.Status != "ok" {
			return nil
		}
		manual, err := w.store.changedPaths(ask.BaseV.NodeID, result.Node)
		if err != nil {
			return err
		}
		out = OpeningRecord{
			Ref:        RecordRef{Seq: receipt.seq, Op: string(OpeningOperation(obligation)), Step: "scan_result"},
			Node:       result.Node,
			Line:       result.Line,
			Window:     result.Window,
			Manual:     manual,
			Generation: ask.Copy.Generation,
		}
		found = true
		return nil
	})
	if err != nil {
		return OpeningRecord{}, false, err
	}
	return out, found, nil
}

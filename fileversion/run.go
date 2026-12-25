package fileversion

// The run lane.
//
// A managed run has three records in the ledger: the obligation it opens,
// the establishment of its invocation and its exit. The obligation records
// the provisional setup, the admission baseline, the input, the current
// owner and the expected completion identity, and it allocates the host run
// number. The opening capture and the save carry distinct operation IDs.

import (
	"context"
	"encoding/json"
	"fmt"
)

// RunObligationRequest is the admission of one managed run.
type RunObligationRequest struct {
	// Operation is the host-issued operation ID of the duty. The record
	// carries it, so the retry of one admission writes the same record.
	Operation OperationID

	// Seat is the seat the admission runs under.
	Seat *Seat

	// Obligation names the duty.
	Obligation ObligationID

	// Thread is the durable thread the run belongs to.
	Thread ThreadRef

	// Copy is the physical copy the run acts on.
	Copy CopyState

	// Version is the admitted version: the baseline of the run.
	Version VersionRef

	// Owner is the holder of the seat.
	Owner Owner

	// Mode is what the run does with the copy.
	Mode string

	// ThreadHead is the line head the thread expected before the call.
	ThreadHead VersionRef

	// ResumedStart is the start record of a resumed invocation.
	ResumedStart *RecordRef

	// PrepareOp is the operation ID of the opening capture.
	PrepareOp OperationID

	// SaveOp is the operation ID of the save. It differs from PrepareOp.
	SaveOp OperationID

	// InputPrefix is the bounded prefix of the input of the run.
	InputPrefix string

	// InputTruncated reports that the input did not fit in the prefix.
	InputTruncated bool

	// InputSourceRun is the host run number the input came from.
	InputSourceRun *uint64
}

// RunObligation is the opened duty of one managed run.
type RunObligation struct {
	// Obligation names the duty.
	Obligation ObligationID

	// HostRunNo is the host run number the duty allocated.
	HostRunNo uint64

	// Start is the record reference of the opened obligation.
	Start RecordRef

	// Version is the admitted version of the duty.
	Version VersionRef

	// Owner is the holder of the seat.
	Owner Owner

	// Thread is the durable thread of the duty.
	Thread ThreadRef
}

// BeginRun opens the managed duty of one run.
//
// The seat, the copy and the generation are checked under the project lock
// before the record is written, and the host run number is allocated there
// too. The retry of one admission writes the same record and returns the
// same duty.
// checkThreadRecoverable refuses the admission of a run whose own work the
// recovery did not settle: a frozen redirect of its thread, or a pending
// holder about its copy. The run writes through the copy, so the copy's
// pending work blocks it; holders of other copies and other threads are
// their own lanes' business. The freeze is compared by the thread, never
// by the key of the freeze: a redirect is keyed by its own ID.
func (idx *index) checkThreadRecoverable(req RunObligationRequest) error {
	if idx.redirectStateOf().frozenThread(req.Thread) {
		return fmt.Errorf("fileversion: the thread %q is frozen by a redirect that did not complete: %w",
			req.Thread.ThreadID, ErrRecoveryRequired)
	}
	for key, holder := range idx.ext.holders {
		if terminalKindIsTerminal(holder.Kind) || holder.Kind == "obligation_open" {
			continue
		}
		if holderCopy(idx, key.Op, holder.Kind) == req.Copy.CopyID {
			return fmt.Errorf("fileversion: the copy %q holds the pending %s %q the recovery has not settled: %w",
				req.Copy.CopyID, holder.Kind, key.Op, ErrRecoveryRequired)
		}
	}
	return nil
}

// holderCopy names the copy a pending holder's record is about: the copy
// the ask carries, the source copy of a preparation, or the base copy of a
// request. A record that names no copy blocks none.
func holderCopy(idx *index, op, kind string) string {
	stored, ok := idx.receipts[receiptKey{op, kind}]
	if !ok {
		return ""
	}
	var shape struct {
		Copy    CopyState `json:"copy"`
		SourceC CopyState `json:"sourceC"`
		Base    struct {
			Copy CopyState `json:"copy"`
		} `json:"base"`
	}
	if json.Unmarshal(stored.ask, &shape) != nil {
		return ""
	}
	switch {
	case shape.Copy.CopyID != "":
		return shape.Copy.CopyID
	case shape.SourceC.CopyID != "":
		return shape.SourceC.CopyID
	}
	return shape.Base.Copy.CopyID
}

func (w *Workspace) BeginRun(ctx context.Context, req RunObligationRequest) (RunObligation, error) {
	if !req.Operation.Valid() {
		return RunObligation{}, fmt.Errorf("fileversion: the run admission names no operation: %w", ErrInvalid)
	}
	if req.Obligation == "" {
		return RunObligation{}, fmt.Errorf("fileversion: the run admission names no duty: %w", ErrInvalid)
	}
	if req.PrepareOp == req.SaveOp {
		return RunObligation{}, fmt.Errorf("fileversion: the opening capture and the save share one operation: %w", ErrInvalid)
	}
	if req.Copy.CopyID == "" {
		return RunObligation{}, fmt.Errorf("fileversion: the run admission names no copy: %w", ErrInvalid)
	}
	var out RunObligation
	err := w.withProject(ctx, func(idx *index) error {
		if err := idx.checkThreadRecoverable(req); err != nil {
			return err
		}
		if err := w.checkRunSeat(idx, req); err != nil {
			return err
		}
		if existing, ok := idx.ext.obligations[string(req.Obligation)]; ok && existing.Finished {
			return fmt.Errorf("fileversion: the duty %q is closed: %w", req.Obligation, ErrObligationClosed)
		}
		ask := &ObligationOpenAsk{
			Project:          w.project,
			Obligation:       req.Obligation,
			Thread:           req.Thread,
			Copy:             req.Copy,
			Version:          req.Version,
			Owner:            req.Owner,
			Mode:             req.Mode,
			ThreadHeadBefore: req.ThreadHead,
			ResumedStartRef:  req.ResumedStart,
			PrepareOp:        req.PrepareOp,
			SaveOp:           req.SaveOp,
			InputPrefix:      req.InputPrefix,
			InputTruncated:   req.InputTruncated,
			InputSourceRun:   req.InputSourceRun,
		}
		result := &ObligationOpenOut{
			AtUTCns:   timeNow().UnixNano(),
			NewRunNos: []uint64{idx.ext.nextRunNo + 1},
			HostRunNo: idx.ext.nextRunNo + 1,
		}
		committed, seq, err := w.appendRunRecord(req.Operation, "obligation_open", ask, result)
		if err != nil {
			return err
		}
		open, ok := committed.(*ObligationOpenOut)
		if !ok {
			return fmt.Errorf("fileversion: the run admission committed %T", committed)
		}
		out = RunObligation{
			Obligation: req.Obligation,
			HostRunNo:  open.HostRunNo,
			Start:      RecordRef{Seq: seq, Op: string(req.Operation), Step: "obligation_open"},
			Version:    req.Version,
			Owner:      req.Owner,
			Thread:     req.Thread,
		}
		return nil
	})
	if err != nil {
		return RunObligation{}, err
	}
	return out, nil
}

// checkRunSeat checks that the seat, the copy and the generation of one run
// admission still hold. The caller holds the project lock.
func (w *Workspace) checkRunSeat(idx *index, req RunObligationRequest) error {
	if req.Seat == nil {
		return fmt.Errorf("fileversion: the run admission has no seat: %w", ErrInvalid)
	}
	if req.Seat.copyID != req.Copy.CopyID {
		return fmt.Errorf("fileversion: the seat holds another copy: %w", ErrInvalid)
	}
	if req.Seat.identity != w.rootID {
		return fmt.Errorf("fileversion: the seat holds another root: %w", ErrRootChanged)
	}
	state, ok := idx.ext.copies[req.Copy.CopyID]
	if !ok {
		return fmt.Errorf("fileversion: copy %q is not registered: %w", req.Copy.CopyID, ErrInvalid)
	}
	if state.Registration.RegistrationID != req.Copy.RegistrationID {
		return fmt.Errorf("fileversion: copy %q belongs to another root: %w", req.Copy.CopyID, ErrRootChanged)
	}
	if state.Generation != req.Copy.Generation {
		return fmt.Errorf("fileversion: the generation of copy %q changed: %w", req.Copy.CopyID, ErrGenerationChanged)
	}
	return nil
}

// appendRunRecord writes one run-lane record under the project lock the
// caller holds and returns the committed result with the sequence number.
//
// The receipt makes the retry of one record idempotent: the committed
// result of the first attempt is returned, never a second one.
func (w *Workspace) appendRunRecord(op OperationID, kind string, ask RecordAsk, out RecordOut) (RecordOut, uint64, error) {
	if err := emptyAssignmentArrays(out); err != nil {
		return nil, 0, err
	}
	askBytes, err := encodeCanonical(ask)
	if err != nil {
		return nil, 0, fmt.Errorf("fileversion: encode the %s ask: %w", kind, err)
	}
	outBytes, err := encodeCanonical(out)
	if err != nil {
		return nil, 0, fmt.Errorf("fileversion: encode the %s result: %w", kind, err)
	}
	rec := record{
		Seq:  w.store.idx.seq + 1,
		Fmt:  logFormat,
		Op:   string(op),
		Step: kind,
		Kind: kind,
		Ask:  askBytes,
		Out:  outBytes,
	}
	prepared, err := prepareRecord(rec)
	if err != nil {
		return nil, 0, err
	}
	receipt, err := w.store.commitRecord(prepared, nil, nil)
	if err != nil {
		return nil, 0, err
	}
	result, ok := newOutValue(kind)
	if !ok {
		return nil, 0, fmt.Errorf("fileversion: unknown record kind %q: %w", kind, ErrUnsupportedFormat)
	}
	if err := DecodeOut(receipt.out, result); err != nil {
		return nil, 0, err
	}
	return result, receipt.seq, nil
}

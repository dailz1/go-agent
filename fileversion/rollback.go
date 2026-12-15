package fileversion

// The single-file rollback.
//
// A rollback takes one path p out of an older version S and puts it back
// into the working tree as it stands. The working tree is saved first as
// the source P, exactly as a switch saves it, so the hand edits of every
// other file are kept. The result N is a child of P whose tree changes
// exactly one entry: N.tree[q] = P.tree[q] for every q other than p, and
// N.tree[p] = S.tree[p], an absence included. N records where p came from:
// its origin is S with the one path, and its first description names the
// donor and the path. An entry that is already equal, an absence included,
// is a checked no-write that still makes N.
//
// The rollback runs the switch lanes of the plan, the application and the
// commit. The plan is the request record, the whole-source save and the
// sealed rows for p alone; after the save, p is looked up by its name path
// in P and in S and nothing else of the donor is read. The application
// derives the private candidate, checks the live p against the saved
// source and writes p through the common writer. The commit publishes N
// through the one switch_commit frame: the source line advances from P to
// N, the copy, its thread expectation and its duty move to N, and the
// generation grows once.
//
// A retry after a cut finds the request, the saved source and the
// preparation in the log and continues from there: the rows whose receipt
// is durable are not written again, a row that was not written is written
// now, and a frame that already landed answers the retry. The source is
// never scanned again to rebuild P, and the pinned candidate is never
// derived again from the p of today.
//
// A line that moved under the rollback refuses it before the request is
// recorded. A line that moves after the writes makes the rollback the
// loser of the race: its candidate is preserved as the backup branch,
// installed and pinned on the reserved spare line, and the fork's boundary
// scan and terminal frame publish the spare line, the binding and the
// generation, with the edits that landed after the race in a child of N.
// The receipt still names N; a failed boundary scan leaves N on its line.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"
)

// rollbackBeforeCommit is the seam between the application and the commit
// of a rollback. The tests use it to move the source line under a rollback
// whose writes already landed.
var rollbackBeforeCommit func()

// RollbackRequest is one request to roll a single file back from a donor.
//
// The request names the same facts a switch names: the seat and the copy
// it acts on, the thread and its expectation, the duty the rollback
// serves, the version the source shows and the scope of its scan. The
// donor is the older version S and the path is the one file p taken out of
// it.
type RollbackRequest struct {
	// Operation is the host-issued operation ID of the rollback.
	Operation OperationID

	// Seat is the seat the rollback runs under.
	Seat *Seat

	// Obligation names the duty the rollback serves.
	Obligation ObligationID

	// Owner is the holder of the seat.
	Owner Owner

	// Copy is the physical copy the rollback acts on.
	Copy CopyState

	// Thread is the durable thread the rollback belongs to.
	Thread ThreadRef

	// Expect is the thread's expectation of the copy, when the caller has
	// one.
	Expect *Expectation

	// Base is the committed version the source shows. It has to be the head
	// of its line: a copy bound to a fixed node of the past creates an
	// explicit new line before it rolls a file back.
	Base VersionRef

	// Donor is the version p is taken from.
	Donor VersionRef

	// Path is the one file the rollback puts back.
	Path string

	// FrontEnd names who asked for the rollback: a model or the owner.
	FrontEnd string

	// Rules are the scope rules of the full scan of the source.
	Rules Scope

	// Never are the absolute paths the scan must never read.
	Never []string

	// Program is the last completed program component carried along by the
	// scan.
	Program *ProgramComponent

	// SaveOp names the save operation of the duty. It owns the source
	// save.
	SaveOp OperationID
}

// RollbackApproval is the approval of one rollback and the resources it
// runs under.
//
// The consent and the grant name the exact plan the front end showed: the
// saved source, the donor, the path and the seal of the rows. The capacity
// and the limits bound the writes, and the load and the proof belong to a
// copy that holds a resident program. The guard is the direct request of
// the reply that asked for a model rollback.
type RollbackApproval struct {
	// Consent is the approval of the plan.
	Consent Consent

	// Grant authorizes the writes of the rollback.
	Grant Grant

	// Capacity holds the reservations of the rollback.
	Capacity *CapacityManager

	// Limits are the bounds of the writes.
	Limits CaptureLimits

	// Load is the resident program the rollback loads after the write.
	Load *ManagedLoadRequest

	// Proof is the stop proof of the writers of the resident program.
	Proof *StopProof

	// Guard is the last direct request of a model rollback.
	Guard *RequestAttempt
}

// checkGuard verifies the direct request of a model rollback before
// anything is applied: the write grant the materialization consumes, the
// grant and the call of the consent and the guard all name the same
// request, and the consent's grant is the consumed grant. Nothing is
// copied: an approval that names no request, or another one than its
// guard, is refused.
func (approval *RollbackApproval) checkGuard() error {
	guard := approval.Guard
	if guard == nil {
		if approval.Consent.Principal == "model" {
			return fmt.Errorf("fileversion: the model rollback carries no direct request: %w", ErrApprovalRequired)
		}
		return nil
	}
	grant := approval.Consent.ModelGrant
	if grant == nil || approval.Consent.Call == nil {
		return fmt.Errorf("fileversion: the model rollback carries a guard but its consent names no grant or no call: %w", ErrApprovalRequired)
	}
	called := approval.Consent.Call.Request
	if guard.HostRunNo == 0 || guard.Attempt == 0 || approval.Grant.Request != *guard || grant.Request != *guard ||
		called != *guard || grant.GrantID != approval.Grant.GrantID {
		return fmt.Errorf("fileversion: the direct request of the rollback (round %d, attempt %d) is not the one the write grant (round %d, attempt %d, grant %q), the consent's grant (round %d, attempt %d, grant %q) and the call (round %d, attempt %d) name: %w",
			guard.Round, guard.Attempt, approval.Grant.Request.Round, approval.Grant.Request.Attempt, approval.Grant.GrantID,
			grant.Request.Round, grant.Request.Attempt, grant.GrantID, called.Round, called.Attempt, ErrInvalid)
	}
	return nil
}

// RollbackResult is the receipt of a rollback.
//
// The receipt names the result N, the saved source P it hangs on, the
// donor S the path came from and the path itself, together with what the
// commit installed: the line, the node, the generation and the notice.
// The description is the initial description of N.
type RollbackResult struct {
	SwitchCommitResult

	// Source is the saved source P, the parent of the result.
	Source NodeID

	// Donor is the version the path came from.
	Donor NodeID

	// Path is the one path the rollback changed.
	Path string

	// Description is the initial description of the result node.
	Description string

	// Writes are the receipts of the verified writes, in order. An entry
	// that was already equal produced none.
	Writes []WriteReceipt

	// Resumed reports that an earlier attempt of the operation had already
	// written p: this call verified it and committed the same candidate.
	Resumed bool

	// Forked reports that the rollback lost its line after its writes and
	// was published on the reserved spare line: ResultNode is the candidate
	// N, Node is the candidate or the boundary child that hangs on it, and
	// Line is the spare line.
	Forked bool
}

// RollbackFile rolls one file back from a donor.
//
// The request is checked and the plan of the rollback is made first: the
// switch request record, the whole-source save and the sealed rows for p.
// The front end then approves that plan through approve, and the
// application and the commit run under the approval. A retry of the same
// operation finds its plan in the log and continues.
//
// The source line has to be writable: the copy shows the head of its line.
// A line that moved before the request refuses the rollback before
// anything is recorded; a line that moves after the writes refuses the
// commit and keeps the candidate pinned.
func (s *Seat) RollbackFile(ctx context.Context, req RollbackRequest,
	approve func(SwitchPlan) (RollbackApproval, error)) (RollbackResult, error) {
	w := s.workspace
	if w == nil {
		return RollbackResult{}, fmt.Errorf("fileversion: the seat holds no workspace: %w", ErrInvalid)
	}
	if !req.Operation.Valid() {
		return RollbackResult{}, fmt.Errorf("fileversion: the rollback names no operation: %w", ErrInvalid)
	}
	if req.Obligation == "" {
		return RollbackResult{}, fmt.Errorf("fileversion: the rollback names no duty: %w", ErrInvalid)
	}
	if err := s.checkLive(req.Seat, req.Copy.CopyID); err != nil {
		return RollbackResult{}, err
	}
	if req.Base.NodeID == 0 {
		return RollbackResult{}, fmt.Errorf("fileversion: the rollback names no source version: %w", ErrInvalid)
	}
	if req.Donor.NodeID == 0 {
		return RollbackResult{}, fmt.Errorf("fileversion: the rollback names no donor: %w", ErrInvalid)
	}
	if req.FrontEnd != "ui" && req.FrontEnd != "model" {
		return RollbackResult{}, fmt.Errorf("fileversion: the front end %q is unknown: %w", req.FrontEnd, ErrInvalid)
	}
	if err := validChangePath(req.Path); err != nil {
		return RollbackResult{}, fmt.Errorf("fileversion: the rollback names an unusable path: %w", ErrInvalid)
	}
	if approve == nil {
		return RollbackResult{}, fmt.Errorf("fileversion: the rollback has no approval front end: %w", ErrApprovalRequired)
	}
	// The source line has to be writable: the rollback appends its result
	// to the line the copy shows. A copy on a fixed node of the past is
	// told to create an explicit new line first, before a request record
	// pins anything. A retry continues the plan it already has: its source
	// save moved the head to the saved source, and the commit compares it.
	planned, err := w.rollbackPlanned(ctx, req.Operation)
	if err != nil {
		return RollbackResult{}, err
	}
	if !planned {
		head, err := w.LineHead(ctx, req.Base.LineID)
		if err != nil {
			return RollbackResult{}, err
		}
		if head != req.Base.NodeID {
			return RollbackResult{}, fmt.Errorf("fileversion: the copy shows the node %v, the head of the line %v is %v: "+
				"create an explicit new line before the rollback: %w", req.Base.NodeID, req.Base.LineID, head, ErrLineAdvanced)
		}
	}
	scope, err := w.FrozenScope(req.Rules, req.Never)
	if err != nil {
		return RollbackResult{}, err
	}
	if scope.Excluded(req.Path) || !scope.InScope(req.Path) {
		return RollbackResult{}, fmt.Errorf("fileversion: the path %q is outside the frozen scope of the rollback: %w",
			req.Path, ErrUnsupportedPathType)
	}
	// The donor has to hold a regular file or nothing at p, by its name
	// path. A directory is neither: the rollback puts one file back and
	// removes one file.
	if _, kind, err := w.treeEntryAt(ctx, req.Donor.NodeID, req.Path); err != nil {
		return RollbackResult{}, err
	} else if kind == treeEntryDirectory {
		return RollbackResult{}, fmt.Errorf("fileversion: the donor %v holds a directory at %q: %w",
			req.Donor.NodeID, req.Path, ErrUnsupportedPathType)
	}
	plan, err := s.PlanSwitch(ctx, req.switchRequest())
	if err != nil {
		return RollbackResult{}, err
	}
	// The boundary save is durable. The saved source is looked up the same
	// way: the live p is checked against its entry before anything is
	// written, and a directory there is refused the same way.
	sourceEntry, sourceKind, err := w.treeEntryAt(ctx, plan.Source, req.Path)
	if err != nil {
		return RollbackResult{}, err
	}
	if sourceKind == treeEntryDirectory {
		return RollbackResult{}, fmt.Errorf("fileversion: the saved source %v holds a directory at %q: %w",
			plan.Source, req.Path, ErrUnsupportedPathType)
	}
	approval, err := approve(plan)
	if err != nil {
		return RollbackResult{}, err
	}
	// The direct request of a model rollback is proved before anything
	// is applied: the write grant, the consent's grant and call and the
	// guard name the same request under the same grant.
	if err := approval.checkGuard(); err != nil {
		return RollbackResult{}, err
	}
	apply := SwitchApplyRequest{
		Seat: s, Plan: plan, Grant: approval.Grant, Consent: approval.Consent,
		Capacity: approval.Capacity, Limits: approval.Limits, Load: approval.Load, Proof: approval.Proof,
	}
	outcome, resumed, err := w.rollbackApply(ctx, apply, sourceEntry, sourceKind)
	if err != nil {
		return RollbackResult{}, err
	}
	if resumed {
		// A fork that already published answers the retry from its frame.
		if result, published, err := w.rollbackForkResult(ctx, plan); published || err != nil {
			return result, err
		}
	}
	if rollbackBeforeCommit != nil {
		rollbackBeforeCommit()
	}
	committed, err := s.CommitSwitch(ctx, SwitchCommitRequest{
		Seat: s, Plan: plan, Apply: outcome, Consent: approval.Consent, Writes: outcome.Writes,
		Load: outcome.Load, Guard: approval.Guard,
	})
	if err != nil {
		if errors.Is(err, ErrLineAdvanced) {
			return w.rollbackLateFork(ctx, s, plan, apply, outcome)
		}
		return RollbackResult{}, err
	}
	return RollbackResult{
		SwitchCommitResult: committed,
		Source:             plan.Source,
		Donor:              plan.Target.NodeID,
		Path:               req.Path,
		Description:        rollbackDescription(plan.Target.NodeID, req.Path),
		Writes:             outcome.Writes,
		Resumed:            resumed,
	}, nil
}

// switchRequest is the switch request of a rollback: a single-file
// selection on the donor, appended to the source line.
func (req RollbackRequest) switchRequest() SwitchRequest {
	return SwitchRequest{
		Operation:  req.Operation,
		Seat:       req.Seat,
		Obligation: req.Obligation,
		Owner:      req.Owner,
		Copy:       req.Copy,
		Thread:     req.Thread,
		Expect:     req.Expect,
		Base:       req.Base,
		Selection: Selection{
			Action: switchActionSingleFile, Route: switchRouteAppendSource,
			TargetV: req.Donor, Path: req.Path,
		},
		FrontEnd: req.FrontEnd,
		Rules:    req.Rules,
		Never:    req.Never,
		Program:  req.Program,
		SaveOp:   req.SaveOp,
	}
}

// rollbackPlanned reports whether an operation already has its request
// record in the log.
func (w *Workspace) rollbackPlanned(ctx context.Context, op OperationID) (bool, error) {
	planned := false
	err := w.store.withReadIndex(ctx, func(idx *index) error {
		_, planned = idx.ext.records[recordKey(string(op), "switch_request")]
		return nil
	})
	return planned, err
}

// rollbackApply applies the plan of a rollback.
//
// Without a preparation the live p is checked against the saved source P
// first, then the switch application runs: it derives the private candidate
// with its description, checks every row before the first write and
// materializes p through the writer. A preparation of this operation that
// is already durable is continued instead: the rows whose receipt is
// durable answer from the log, a row that was not written yet is written
// now through the common writer, and a frame that already landed is not
// sought again. The result of the writes is checked against the plan while
// the saved source is still the head of its line; a line that moved leads
// to the fork, whose own boundary scan reads the site.
func (w *Workspace) rollbackApply(ctx context.Context, apply SwitchApplyRequest,
	sourceEntry Entry, sourceKind string) (SwitchApplyOutcome, bool, error) {
	plan := apply.Plan
	prepared, found, err := w.rollbackPrepared(ctx, plan)
	if err != nil {
		return SwitchApplyOutcome{}, false, err
	}
	if !found {
		if err := w.checkRollbackSite(ctx, apply.Seat, plan, sourceEntry, sourceKind); err != nil {
			return SwitchApplyOutcome{}, false, err
		}
		outcome, err := apply.Seat.ApplySwitch(ctx, apply)
		return outcome, false, err
	}
	outcome := SwitchApplyOutcome{
		Prepared: true, PreparedRef: prepared, Rows: plan.Rows, Generation: plan.Generation,
	}
	if committed, err := w.rollbackCommitted(ctx, plan.Operation); err != nil || committed {
		// The frame landed before the cut: the commit lane answers the
		// retry from its record.
		return outcome, true, err
	}
	target, err := w.switchTargetEntries(ctx, plan)
	if err != nil {
		return SwitchApplyOutcome{}, false, err
	}
	rows, err := w.switchRowsFromPlan(ctx, plan, target)
	if err != nil {
		return SwitchApplyOutcome{}, false, err
	}
	writes, err := w.rollbackResume(ctx, apply, rows, sourceEntry, sourceKind)
	if err != nil {
		return SwitchApplyOutcome{}, false, err
	}
	outcome.Writes = writes
	if head, err := w.LineHead(ctx, plan.SourceV.LineID); err != nil {
		return SwitchApplyOutcome{}, false, err
	} else if head == plan.Source {
		if err := w.checkSwitchResult(ctx, apply, rows); err != nil {
			return SwitchApplyOutcome{}, false, err
		}
	}
	if err := w.rollbackLoad(ctx, apply, &outcome); err != nil {
		return SwitchApplyOutcome{}, false, err
	}
	return outcome, true, nil
}

// rollbackCommitted reports whether the commit of a rollback landed.
func (w *Workspace) rollbackCommitted(ctx context.Context, op OperationID) (bool, error) {
	committed := false
	err := w.store.withReadIndex(ctx, func(idx *index) error {
		_, committed = idx.ext.records[recordKey(string(switchCommitOp(op)), "switch_commit")]
		return nil
	})
	return committed, err
}

// rollbackResume continues a preparation whose writes may have landed.
//
// Every row that changes the site is answered by its durable receipt. A
// row without a receipt was not written: the live state has to be the
// state the plan expects, and the write runs now with the bytes and the
// mode the row names. A receipt that is not verified stops the resume: the
// write needs the recovery of its own.
func (w *Workspace) rollbackResume(ctx context.Context, apply SwitchApplyRequest, rows []switchRow,
	sourceEntry Entry, sourceKind string) ([]WriteReceipt, error) {
	op := switchPrepareOp(apply.Plan.Operation)
	var writes []WriteReceipt
	for i, row := range rows {
		if row.action == "" {
			continue
		}
		ordinal := uint64(i + 1)
		receipt, found, err := w.WriteReceiptAt(ctx, op, ordinal)
		if err != nil {
			return nil, err
		}
		if found {
			if !receipt.Verified() {
				return nil, fmt.Errorf("fileversion: the write %d of %q is %q: %w", ordinal, op, receipt.Status, ErrRecoveryRequired)
			}
			writes = append(writes, receipt)
			continue
		}
		if row.path == apply.Plan.Selection.Path {
			// The file of the rollback was not written yet: the live p is
			// compared with the saved source P one more time.
			if err := w.checkRollbackSite(ctx, apply.Seat, apply.Plan, sourceEntry, sourceKind); err != nil {
				return nil, err
			}
		}
		read, err := w.switchRead(ctx, apply, row)
		if err != nil {
			return nil, err
		}
		request := WriteRequest{
			Operation: op, Ordinal: ordinal, Row: row.row, Read: read,
			Grant: apply.Grant, Limits: apply.Limits, Data: row.data, Mode: row.mode,
		}
		var written WriteReceipt
		switch row.action {
		case writeActionCreate:
			written, err = w.Create(ctx, apply.Seat, request)
		case writeActionReplace:
			written, err = w.Replace(ctx, apply.Seat, request)
		case writeActionDelete:
			written, err = w.Delete(ctx, apply.Seat, request)
		case writeActionEnsureParent:
			written, err = w.EnsureParent(ctx, apply.Seat, request)
		default:
			err = fmt.Errorf("fileversion: the row of %q takes no action: %w", row.path, ErrInvalid)
		}
		if written.Operation != "" {
			writes = append(writes, written)
		}
		if err != nil {
			return writes, err
		}
	}
	return writes, nil
}

// rollbackLoad loads the resident program of a copy whose rollback resumed.
func (w *Workspace) rollbackLoad(ctx context.Context, apply SwitchApplyRequest, outcome *SwitchApplyOutcome) error {
	if apply.Load == nil {
		return nil
	}
	load := *apply.Load
	load.RestoreRef = outcome.PreparedRef
	load.Writes = writeReceiptRefs(switchPrepareOp(apply.Plan.Operation), outcome.Writes)
	if apply.Proof != nil {
		proof, err := w.commitSwitchStop(ctx, apply, *apply.Proof)
		if err != nil {
			return err
		}
		load.Proof = proof
	}
	evidence, err := apply.Seat.LoadProgram(ctx, load)
	if err != nil {
		return err
	}
	outcome.Load = &evidence
	return nil
}

// rollbackPrepared returns the preparation of a rollback that an earlier
// attempt of the operation committed.
//
// The preparation has to be the one of this plan: the saved source, the
// donor and the selection it names are the plan's, and its private
// candidate hangs on the saved source with the donor and the one path as
// its origin. The candidate is read as it was pinned; it is never derived
// again.
func (w *Workspace) rollbackPrepared(ctx context.Context, plan SwitchPlan) (RecordRef, bool, error) {
	op := switchPrepareOp(plan.Operation)
	var ref RecordRef
	found := false
	err := w.store.withReadIndex(ctx, func(idx *index) error {
		info, ok := idx.ext.records[recordKey(string(op), "restore_prepared")]
		if !ok {
			return nil
		}
		stored, ok := idx.receipts[receiptKey{info.Op, info.Step}]
		if !ok {
			return fmt.Errorf("fileversion: the preparation of %q is not in the log: %w", plan.Operation, ErrCorruptLog)
		}
		var ask RestorePreparedAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			return err
		}
		if ask.P != plan.Source || ask.TargetV != plan.Target || ask.ResultI == nil || ask.ResultI.Kind != "new" ||
			ask.ResultI.Parent != plan.Source || ask.ResultI.Origin == nil || ask.ResultI.Origin.NodeID != plan.Target.NodeID ||
			!slices.Equal(ask.ResultI.Origin.Paths, []string{plan.Selection.Path}) {
			return fmt.Errorf("fileversion: the preparation of %q names another source, donor or candidate than the plan: %w",
				plan.Operation, ErrOperationMismatch)
		}
		want, err := encodeCanonical(ask.Selection)
		if err != nil {
			return err
		}
		got, err := encodeCanonical(plan.Selection)
		if err != nil {
			return err
		}
		if string(want) != string(got) {
			return fmt.Errorf("fileversion: the preparation of %q answers another selection than the plan: %w",
				plan.Operation, ErrOperationMismatch)
		}
		ref = RecordRef{Seq: info.Seq, Op: info.Op, Step: info.Step}
		found = true
		return nil
	})
	if err != nil {
		return RecordRef{}, false, err
	}
	return ref, found, nil
}

// checkRollbackSite compares the live p with the saved source P.
//
// Right after the boundary save the live file is the file the save read,
// unless p left the scope of the scan or changed under the plan. The live
// state has to be P[p]: the same object, size and mode, or the same
// witnessed absence when the source holds nothing at p. An absence is the
// witness a creation needs.
func (w *Workspace) checkRollbackSite(ctx context.Context, seat *Seat, plan SwitchPlan,
	sourceEntry Entry, sourceKind string) error {
	p := plan.Selection.Path
	read, err := w.ReadForUpdate(ctx, seat, UpdateRequest{Path: p, Copy: plan.Copy})
	if err != nil {
		return err
	}
	live := read.Credential.State
	if sourceKind == treeEntryAbsent {
		if live.Type != fileTypeAbsent {
			return fmt.Errorf("fileversion: the path %q is present on the site and absent from the saved source: %w",
				p, ErrStaleRead)
		}
		return nil
	}
	blob := sourceEntry.Hash.String()
	want := FileState{Type: fileTypeRegular, Blob: &blob, Size: sourceEntry.Size, Mode: sourceEntry.Mode}
	if !sameFileState(live, want) {
		return fmt.Errorf("fileversion: the path %q on the site is not the entry the saved source holds: %w",
			p, ErrStaleRead)
	}
	return nil
}

// rollbackLateFork publishes the candidate of a rollback that lost its line.
//
// The writes landed and another copy advanced the source line, so the
// commit refused. The candidate is preserved as the losing copy's exact
// result: it is installed once as the after-image K on the reserved spare
// line and pinned by the pending branch record of the fork; the separate
// boundary scan then reads the site against K, and the terminal frame of
// the fork publishes the spare line, the binding of the copy and the
// generation, with the edits that landed after the race in a child of K.
// The receipt names K. A retry repeats the scan and the frame alone: a
// failed scan leaves K on its reserved line, the winner untouched and the
// copy where it was.
func (w *Workspace) rollbackLateFork(ctx context.Context, s *Seat, plan SwitchPlan, apply SwitchApplyRequest,
	outcome SwitchApplyOutcome) (RollbackResult, error) {
	if result, published, err := w.rollbackForkResult(ctx, plan); published || err != nil {
		return result, err
	}
	op := switchPrepareOp(plan.Operation)
	pending, found, err := w.rollbackPendingBranch(ctx, op)
	if err != nil {
		return RollbackResult{}, err
	}
	if !found {
		if pending, err = w.rollbackPinCandidate(ctx, plan); err != nil {
			return RollbackResult{}, err
		}
	}
	notice, err := w.rollbackForkNotice(ctx, plan, apply, outcome, pending.SpareLine)
	if err != nil {
		return RollbackResult{}, err
	}
	_, err = w.ForkLateConflict(ctx, LateForkRequest{
		Seat: s, CaptureOp: op, Copy: plan.Copy, Scope: plan.Scope, Outcome: "completed", Notice: notice,
	})
	if err != nil {
		return RollbackResult{}, fmt.Errorf("fileversion: the rollback %q lost the line %v after its writes: "+
			"the candidate %v stays on the reserved line %v: %w", plan.Operation, plan.SourceV.LineID, pending.K, pending.SpareLine, err)
	}
	result, _, err := w.rollbackForkResult(ctx, plan)
	if err != nil {
		return RollbackResult{}, err
	}
	result.Writes = outcome.Writes
	return result, nil
}

// rollbackForkNotice renders the notice a UI rollback queues with the
// binding of its fork: the facts of the binding the frame lands, rendered
// once here and checked again by the frame against the copy and the writes.
// A model rollback queues none and gets the same facts for its result.
func (w *Workspace) rollbackForkNotice(ctx context.Context, plan SwitchPlan, apply SwitchApplyRequest,
	outcome SwitchApplyOutcome, spare LineID) (*OutboxItem, error) {
	facts := &OutboxItem{
		OperationID: plan.Operation, Thread: plan.Thread, CopyID: plan.Copy.CopyID,
		Generation: plan.Generation + 1, OldLine: plan.SourceV.LineID, NewLine: spare,
		TargetNode: plan.Target.NodeID, ChangedCount: int64(len(outcome.Writes)), TemplateVersion: switchNoticeTemplate,
	}
	err := w.store.withReadIndex(ctx, func(idx *index) error {
		copyState, ok := idx.ext.copies[plan.Copy.CopyID]
		if !ok {
			return fmt.Errorf("fileversion: the copy %q is not registered: %w", plan.Copy.CopyID, ErrNotFound)
		}
		facts.OldLine = copyState.Line
		text, err := renderSwitchNotice(w.project, copyState.Code, facts)
		if err != nil {
			return err
		}
		facts.ExactText = text
		return nil
	})
	if err != nil {
		return nil, err
	}
	if apply.Consent.Principal != switchPrincipalUI {
		return nil, nil
	}
	facts.NotificationID = string(ChildOperationID(plan.Operation, "ui-notice", 0))
	facts.IdempotencyKey = switchNoticeKey(w.project, plan.Thread, facts.NotificationID)
	return facts, nil
}

// rollbackForkResult returns the fork of a rollback whose terminal frame
// landed: the receipt names the installed candidate K, and the copy shows
// K or the boundary child that hangs on it, on the reserved line at the
// generation the frame grew.
func (w *Workspace) rollbackForkResult(ctx context.Context, plan SwitchPlan) (RollbackResult, bool, error) {
	op := switchPrepareOp(plan.Operation)
	var result RollbackResult
	found := false
	err := w.store.withReadIndex(ctx, func(idx *index) error {
		info, ok := idx.ext.records[recordKey(string(op)+":applied", "applied")]
		if !ok {
			return nil
		}
		var out AppliedOut
		if err := decodeCanonicalShape(idx.receipts[receiptKey{info.Op, info.Step}].out, &out); err != nil {
			return err
		}
		pending, ok := idx.pendingForkOf(op)
		if !ok {
			return fmt.Errorf("fileversion: the fork of %q published no candidate: %w", plan.Operation, ErrCorruptLog)
		}
		result = RollbackResult{
			SwitchCommitResult: SwitchCommitResult{
				Commit:     RecordRef{Seq: info.Seq, Op: info.Op, Step: info.Step},
				Generation: out.Generation, Line: out.Line, Node: out.Node,
				ResultNode: pending.K, Attachment: switchAttachHead,
			},
			Source:      plan.Source,
			Donor:       plan.Target.NodeID,
			Path:        plan.Selection.Path,
			Description: rollbackDescription(plan.Target.NodeID, plan.Selection.Path),
			Resumed:     true,
			Forked:      true,
		}
		found = true
		return nil
	})
	if err != nil {
		return RollbackResult{}, false, err
	}
	return result, found, nil
}

// rollbackPendingBranch returns the branch a rollback operation pinned.
func (w *Workspace) rollbackPendingBranch(ctx context.Context, op OperationID) (pendingFork, bool, error) {
	var pending pendingFork
	found := false
	err := w.withProject(ctx, func(idx *index) error {
		pending, found = idx.pendingForkOf(op)
		return nil
	})
	return pending, found, err
}

// rollbackPinCandidate installs the private candidate of a preparation as
// the after-image of a pending branch.
//
// The candidate is the one the preparation pinned: the saved source with the
// selected path replaced, the donor as its origin and the rollback's
// description. The pending record installs it as the next node on the
// reserved spare line and pins it, the saved source and the observation,
// under the operation of the preparation. Nothing is derived from the p
// of today.
func (w *Workspace) rollbackPinCandidate(ctx context.Context, plan SwitchPlan) (pendingFork, error) {
	op := switchPrepareOp(plan.Operation)
	var pending pendingFork
	err := w.withProject(ctx, func(idx *index) error {
		info, ok := idx.ext.records[recordKey(string(op), "restore_prepared")]
		if !ok {
			return fmt.Errorf("fileversion: the rollback %q has no preparation: %w", plan.Operation, ErrNotFound)
		}
		var prepared RestorePreparedAsk
		var reserved RestorePreparedOut
		if err := idx.receiptInto(info.Op, info.Step, &prepared, &reserved); err != nil {
			return err
		}
		if prepared.ResultI == nil || prepared.ResultI.Kind != "new" || prepared.ResultI.Parent != prepared.P {
			return fmt.Errorf("fileversion: the preparation of %q installs no candidate on the saved source: %w",
				plan.Operation, ErrInvalid)
		}
		if idx.nextNode == math.MaxUint64 {
			return fmt.Errorf("fileversion: the node numbers are exhausted: %w", ErrInvalid)
		}
		candidate := *prepared.ResultI
		candidate.NodeID = idx.nextNode
		ask := &BackupLinePendingAsk{
			Project:    w.project,
			Obligation: plan.Obligation,
			CaptureOp:  op,
			Copy:       plan.Copy,
			Head:       prepared.P,
			PreImage:   prepared.P,
			SpareLine:  reserved.SpareLine,
			K:          candidate.NodeID,
			Observed: Observation{
				BaseTree: plan.SourceTree, ResultTree: candidate.Tree,
				ClassificationTree: candidate.Tree, Window: plan.Window,
			},
			SaveOp:     plan.SaveOp,
			PostWindow: plan.Window,
			OwnerKind:  BackupOwnerSwitch,
			Candidate:  &candidate,
		}
		out := &BackupLinePendingOut{AtUTCns: timeNow().UnixNano()}
		if _, err := w.appendSwitchRecord(OperationID(string(op)+":pending"), ask, out, nil); err != nil {
			return err
		}
		pending = pendingFork{
			Obligation: ask.Obligation, CaptureOp: op, Copy: ask.Copy, Head: ask.Head, PreImage: ask.PreImage,
			SpareLine: ask.SpareLine, K: ask.K, Observed: ask.Observed, SaveOp: ask.SaveOp, PostWindow: ask.PostWindow,
		}
		return nil
	})
	return pending, err
}

// rollbackDescription renders the initial description of a rollback
// result: the donor by its decimal node number and the path, within the
// bound every description keeps. The path is shown whole when it fits;
// when it does not, the display alone is shortened and the origin keeps
// the whole path.
func rollbackDescription(donor NodeID, p string) string {
	prefix := fmt.Sprintf("从 v%d 取回 ", donor)
	return prefix + rollbackDisplayPath(p, maxDescriptionCodePoints-utf8.RuneCountInString(prefix))
}

// rollbackDisplayPath fits a path into budget code points for the display.
// The whole path is kept when it fits. Otherwise the middle components go
// first: the first two and the last stay, with an ellipsis between. What
// is still too long is cut from the tail by whole code points, and an
// ellipsis closes it.
func rollbackDisplayPath(p string, budget int) string {
	if utf8.RuneCountInString(p) <= budget {
		return p
	}
	parts := strings.Split(p, "/")
	display := p
	if len(parts) > 3 {
		display = strings.Join(parts[:2], "/") + "/…/" + parts[len(parts)-1]
	}
	if utf8.RuneCountInString(display) <= budget {
		return display
	}
	runes := []rune(display)
	cut := budget - 1
	if cut > len(runes) {
		cut = len(runes)
	}
	return string(runes[:cut]) + "…"
}

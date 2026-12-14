package fileversion

// The single-file rollback.
//
// A rollback takes one path p out of an older version S and puts it back
// into the working tree as it stands. The working tree is saved first as
// the source P, exactly as a switch saves it, so the hand edits of every
// other file are kept. The result N is a child of P whose tree changes
// exactly one entry: N.tree[q] = P.tree[q] for every q other than p, and
// N.tree[p] = S.tree[p], an absence included. N records where p came from:
// its origin is S with the one path.
//
// The rollback runs the switch lanes of the plan, the application and the
// commit. The plan is the request record, the whole-source save and the
// sealed rows for p alone. The application derives the private candidate,
// checks the live p against the saved source and writes p through the
// common writer; an entry that is already equal is a checked no-write that
// still produces the result node. The commit publishes N through the one
// switch_commit frame: the source line advances from P to N, the copy, its
// thread expectation and its duty move to N, and the generation grows once.
//
// A retry after a cut finds the request, the saved source and the
// preparation in the log and continues from there. The rows whose receipt
// is durable are not written again, a row that was not written is written
// now, and only p is checked against the result. The source is never
// scanned again to rebuild P, and the pinned candidate is never derived
// again from the p of today.
//
// A line that moved under the rollback refuses it. Before the request is
// recorded the refusal asks for a renewed confirmation. After the writes
// the commit refuses and the preparation keeps P, S and the private N
// pinned: the winner of the line stays where it is and the candidate stays
// retrievable by its operation.

import (
	"context"
	"errors"
	"fmt"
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
	if _, kind, err := w.rollbackEntry(ctx, req.Donor.NodeID, req.Path); err != nil {
		return RollbackResult{}, err
	} else if kind == rollbackEntryDirectory {
		return RollbackResult{}, fmt.Errorf("fileversion: the donor %v holds a directory at %q: %w",
			req.Donor.NodeID, req.Path, ErrUnsupportedPathType)
	}
	plan, err := s.PlanSwitch(ctx, req.switchRequest())
	if err != nil {
		return RollbackResult{}, w.rollbackPlanError(ctx, req, err)
	}
	// The boundary save is durable. The saved source is looked up the same
	// way: the live p is checked against its entry before anything is
	// written, and a directory there is refused the same way.
	sourceEntry, sourceKind, err := w.rollbackEntry(ctx, plan.Source, req.Path)
	if err != nil {
		return RollbackResult{}, err
	}
	if sourceKind == rollbackEntryDirectory {
		return RollbackResult{}, fmt.Errorf("fileversion: the saved source %v holds a directory at %q: %w",
			plan.Source, req.Path, ErrUnsupportedPathType)
	}
	approval, err := approve(plan)
	if err != nil {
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
	if rollbackBeforeCommit != nil {
		rollbackBeforeCommit()
	}
	committed, err := s.CommitSwitch(ctx, SwitchCommitRequest{
		Seat: s, Plan: plan, Apply: outcome, Consent: approval.Consent, Writes: outcome.Writes,
		Load: outcome.Load, Guard: approval.Guard,
	})
	if err != nil {
		if errors.Is(err, ErrLineAdvanced) {
			return RollbackResult{}, w.rollbackLostLine(plan, err)
		}
		return RollbackResult{}, err
	}
	description := rollbackDescription(plan.Target.NodeID, req.Path)
	if err := w.Describe(ctx, rollbackDescribeOp(req.Operation), committed.Node, ByAuto, description); err != nil {
		return RollbackResult{}, fmt.Errorf("fileversion: describe the result of the rollback: %w", err)
	}
	return RollbackResult{
		SwitchCommitResult: committed,
		Source:             plan.Source,
		Donor:              plan.Target.NodeID,
		Path:               req.Path,
		Description:        description,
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

// rollbackPlanError names the plan failure a caller can act on.
//
// A plan without rows means the donor and the saved source both hold
// nothing at p: there is no entry to take back. The plan refuses such a
// rollback after its source save, so the refusal is read back from the
// saved source instead of leaving the caller with a plan that has no rows.
func (w *Workspace) rollbackPlanError(ctx context.Context, req RollbackRequest, err error) error {
	if !errors.Is(err, ErrInvalid) {
		return err
	}
	if _, kind, lookupErr := w.rollbackEntry(ctx, req.Donor.NodeID, req.Path); lookupErr != nil || kind != rollbackEntryAbsent {
		return err
	}
	source, saveErr := w.rollbackSavedSource(ctx, req.Operation)
	if saveErr != nil {
		return err
	}
	if _, kind, lookupErr := w.rollbackEntry(ctx, source, req.Path); lookupErr != nil || kind != rollbackEntryAbsent {
		return err
	}
	return fmt.Errorf("fileversion: the donor %v and the saved source %v hold nothing at %q: nothing to take back: %w",
		req.Donor.NodeID, source, req.Path, ErrInvalid)
}

// rollbackLostLine names the refusal of a rollback whose writes landed
// and whose line moved under them: the winner of the line is where it is,
// and the preparation keeps the saved source, the donor and the private
// candidate pinned under the operation. Nothing is rebuilt.
func (w *Workspace) rollbackLostLine(plan SwitchPlan, cause error) error {
	if cause == nil {
		cause = fmt.Errorf("fileversion: the saved source %v is not the head of the line %v: %w",
			plan.Source, plan.SourceV.LineID, ErrLineAdvanced)
	}
	return fmt.Errorf("fileversion: the rollback %q lost the line %v after its writes: "+
		"the candidate stays pinned by its preparation: %w", plan.Operation, plan.SourceV.LineID, cause)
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

// rollbackSavedSource returns the node of the source save of an operation.
func (w *Workspace) rollbackSavedSource(ctx context.Context, op OperationID) (NodeID, error) {
	var out BoundarySavedOut
	err := w.store.withReadIndex(ctx, func(idx *index) error {
		info, ok := idx.ext.records[recordKey(string(op)+":source", "boundary_saved")]
		if !ok {
			return fmt.Errorf("fileversion: the rollback %q has no source save: %w", op, ErrNotFound)
		}
		return decodeCanonicalShape(idx.receipts[receiptKey{info.Op, info.Step}].out, &out)
	})
	if err != nil {
		return 0, err
	}
	return out.Node, nil
}

// rollbackApply applies the plan of a rollback.
//
// A preparation of this operation that is already durable is continued:
// the rows whose receipt is durable answer from the log, a row that was
// not written yet is written now through the common writer, and p is
// checked against the result. Without a preparation the live p is checked
// against the saved source P first, then the switch application runs: it
// derives the private candidate, checks every row before the first write
// and materializes p through the writer.
func (w *Workspace) rollbackApply(ctx context.Context, apply SwitchApplyRequest,
	sourceEntry Entry, sourceKind string) (SwitchApplyOutcome, bool, error) {
	prepared, found, err := w.rollbackPrepared(ctx, apply.Plan)
	if err != nil {
		return SwitchApplyOutcome{}, false, err
	}
	if !found {
		if err := w.checkRollbackSite(ctx, apply.Seat, apply.Plan, sourceEntry, sourceKind); err != nil {
			return SwitchApplyOutcome{}, false, err
		}
		outcome, err := apply.Seat.ApplySwitch(ctx, apply)
		return outcome, false, err
	}
	// The resume continues a preparation whose source was the head of its
	// line. A line that moved since then refuses it before the site is
	// read: the candidate cannot land, and nothing is derived from the p
	// of today.
	if head, err := w.LineHead(ctx, apply.Plan.SourceV.LineID); err != nil {
		return SwitchApplyOutcome{}, false, err
	} else if head != apply.Plan.Source {
		return SwitchApplyOutcome{}, false, w.rollbackLostLine(apply.Plan, nil)
	}
	rows := rollbackRows(apply.Plan)
	writes, err := w.rollbackResume(ctx, apply, rows, sourceEntry, sourceKind)
	if err != nil {
		return SwitchApplyOutcome{}, false, err
	}
	if err := w.checkSwitchResult(ctx, apply, rows); err != nil {
		return SwitchApplyOutcome{}, false, err
	}
	outcome := SwitchApplyOutcome{
		Prepared: true, PreparedRef: prepared, Rows: apply.Plan.Rows, Writes: writes,
		Generation: apply.Plan.Generation,
	}
	if err := w.rollbackLoad(ctx, apply, &outcome); err != nil {
		return SwitchApplyOutcome{}, false, err
	}
	return outcome, true, nil
}

// rollbackRows are the rows of a plan as the switch application sees them:
// the action of each row is the one its approval names.
func rollbackRows(plan SwitchPlan) []switchRow {
	rows := make([]switchRow, 0, len(plan.Rows))
	for _, approved := range plan.Rows {
		action := ""
		if len(approved.AllowedActions) > 0 {
			action = approved.AllowedActions[0]
		}
		rows = append(rows, switchRow{path: approved.Path, action: action, row: approved})
	}
	return rows
}

// rollbackResume continues a preparation whose writes may have landed.
//
// Every row that changes the site is answered by its durable receipt. A
// row without a receipt was not written: the live state has to be the
// state the plan expects, and the write runs now. A receipt that is not
// verified stops the resume: the write needs the recovery of its own.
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
	if sourceKind == rollbackEntryAbsent {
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

// The kinds of entry a tree holds at one path.
const (
	rollbackEntryRegular   = "regular"
	rollbackEntryDirectory = "directory"
	rollbackEntryAbsent    = "absent"
)

// rollbackEntry looks one path up in the tree of a node by its name path:
// component by component, a directory where a directory is needed and the
// file entry at the end. The answer is the file entry, a directory, or
// nothing: a path under a missing directory, under a file, or a name the
// last directory does not hold.
func (w *Workspace) rollbackEntry(ctx context.Context, node NodeID, p string) (Entry, string, error) {
	parts := strings.Split(p, "/")
	var entry Entry
	kind := rollbackEntryAbsent
	err := w.withProject(ctx, func(idx *index) error {
		state := idx.nodes[node]
		if state == nil || state.deleted {
			return fmt.Errorf("fileversion: node %v: %w", node, ErrNotFound)
		}
		read := w.store.treeReader(nil)
		current := state.root
		for i, name := range parts {
			dir, err := read.load(current)
			if err != nil {
				return err
			}
			if i < len(parts)-1 {
				at, ok := searchTree(dir, name, true)
				if !ok {
					return nil
				}
				current = dir[at].Hash
				continue
			}
			if at, ok := searchTree(dir, name, false); ok {
				entry, kind = dir[at].Entry, rollbackEntryRegular
				return nil
			}
			if _, ok := searchTree(dir, name, true); ok {
				kind = rollbackEntryDirectory
			}
			return nil
		}
		return nil
	})
	if err != nil {
		return Entry{}, "", fmt.Errorf("fileversion: look up %q in the node %v: %w", p, node, err)
	}
	return entry, kind, nil
}

// rollbackDescribeOp names the operation of the description of a rollback.
func rollbackDescribeOp(op OperationID) OperationID { return op + ":describe" }

// rollbackDescription renders the initial description of a rollback
// result: the donor by its decimal node number and the path, within the
// bound every description keeps. A path that does not fit is shortened
// for the display alone; the origin keeps the whole path.
func rollbackDescription(donor NodeID, p string) string {
	prefix := fmt.Sprintf("从 v%d 取回 ", donor)
	return prefix + rollbackDisplayPath(p, maxDescriptionCodePoints-utf8.RuneCountInString(prefix))
}

// rollbackDisplayPath shortens a path to at most budget code points for
// the display. The middle components go first: the first two and the last
// stay, with an ellipsis between. What is still too long is cut from the
// tail by whole code points, and an ellipsis closes it.
func rollbackDisplayPath(p string, budget int) string {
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

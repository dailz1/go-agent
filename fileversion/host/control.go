package host

// The interface operations of the session and the one switch service both
// approval front ends share.
//
// The owner drives the copy through explicit actions: a switch, a
// single-file rollback, a directory branch in its two phases, the
// cancellation of a branch, a relocation and a start-conflict decision
// (conflict.go). Every one of them is an idle operation: the session
// admits it only when no run owns the session, nothing is owed and the
// recovery is over. The operation then takes the write seat of the copy,
// opens a duty of its own, and runs the same lanes the model switch runs:
// the admission and the source save of the plan, the whole-plan preflight
// of the application and the materialization through the write service,
// and the commit frame that lands the binding, the generation and the
// notice.
//
// The approval front end of the owner is the confirm callback: the lane
// shows it the exact plan it made and the callback returns the owner's
// decision. The plan is shown after it was made and before anything is
// applied, so the decision the owner gives always names the source, the
// target and the rows that are about to run; a plan that changed is a
// plan the owner has not seen, and the version layer refuses a consent
// that names another one.
//
// The model front end lives in tools_switch.go. Both front ends call the
// same switchLane: the model lane borrows the seat and the duty of the
// running turn, the interface lane takes a seat and opens a duty and
// gives both back when the operation is over.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dailz1/go-agent/fileversion"
)

// The bounds of the writes of a switch, a rollback and a materialization.
// The lanes of the version layer bound every write of an operation
// through them: the bytes of one file, the bytes of the whole
// materialization, the recovery space that protects the old content and
// the number of paths the plan may act on.
const (
	switchMaxFileBytes  int64 = 16 << 20
	switchMaxTotalBytes int64 = 256 << 20
	switchMaxPaths      int64 = 4096
)

// switchApproval is what one approval front end decided about one
// planned operation: the consent that names the plan, the grant that
// authorizes its writes and, for a model front end, the direct request
// the commit binds the generation to.
type switchApproval struct {
	Consent fileversion.Consent
	Grant   fileversion.Grant
	Guard   *fileversion.RequestAttempt
}

// switchConfirm is the approval front end of one planned operation. It
// receives the plan the lane made and returns the approval that names
// it, or an error that refuses the operation before anything is applied.
type switchConfirm func(plan fileversion.SwitchPlan) (switchApproval, error)

// SwitchPreview is the plan of a switch as the owner sees it before the
// decision. The paths are escaped: they are the words of the project.
type SwitchPreview struct {
	// Operation names the switch.
	Operation fileversion.OperationID

	// Copy is the physical copy and Generation the generation the switch
	// starts from.
	Copy       string
	Generation uint64

	// Source is the saved source the switch keeps and Target the version
	// it shows afterwards.
	Source fileversion.VersionRef
	Target fileversion.VersionRef

	// SourceTree is the tree of the saved source and Seal the digest of
	// the rows the decision has to name.
	SourceTree string
	Seal       string

	// Selection is the action, the route and the path the switch takes.
	Selection fileversion.Selection

	// Rows are the paths the switch acts on, one per row, escaped.
	Rows []string

	// HandEdits are the paths the source save found changed, escaped.
	HandEdits []string
}

// SwitchConfirm is the owner's decision about one planned switch or
// rollback. An empty decision refuses the operation.
type SwitchConfirm func(preview SwitchPreview) (decision string, err error)

// BranchPreview is the plan of a directory branch as the owner sees it
// before the decision.
type BranchPreview struct {
	// Operation names the branch.
	Operation fileversion.OperationID

	// Copy is the source copy and Generation its generation.
	Copy       string
	Generation uint64

	// Source is the saved source, Target the version the new copy shows.
	Source fileversion.VersionRef
	Target fileversion.VersionRef

	// SourceTree is the tree of the saved source and Seal the digest of
	// the rows the decision has to name.
	SourceTree string
	Seal       string

	// LineName is the new independent line, NewCopyID the new copy and
	// NewThread the thread key reserved for it.
	LineName  string
	NewCopyID string
	NewThread fileversion.ThreadRef

	// Destination is where the new copy will live.
	Destination string

	// Rows are the paths the materialization writes, escaped.
	Rows []string
}

// BranchConfirm is the owner's decision about one planned branch. An
// empty decision refuses the branch.
type BranchConfirm func(preview BranchPreview) (decision string, err error)

// SwitchCommand is one explicit switch of the copy the session drives.
//
// The command names what the owner wants: the version the copy shows
// afterwards and how it gets there. The confirm callback sees the plan
// the lane made for it and names the decision that approves it.
type SwitchCommand struct {
	// Operation is the host-issued operation ID of the switch. A retry
	// of the same operation continues the plan it committed.
	Operation fileversion.OperationID

	// Target is the version the copy shows after the switch.
	Target fileversion.VersionRef

	// Action is whole, singleFile or directory. An empty action is whole.
	Action string

	// Path is the one path a singleFile or directory action acts on.
	Path string

	// Route is history, lineHead or newLine. An empty route is history:
	// the copy binds the fixed node and moves no line.
	Route string

	// NewLineName is the name of the new line a newLine route installs.
	// An empty name gets the default of the version layer.
	NewLineName string
}

// RollbackCommand is one explicit single-file rollback of the copy.
type RollbackCommand struct {
	// Operation is the host-issued operation ID of the rollback.
	Operation fileversion.OperationID

	// Donor is the older version the path is taken from.
	Donor fileversion.VersionRef

	// Path is the one file the rollback puts back.
	Path string
}

// BranchCommand is one explicit directory branch in its first phase.
type BranchCommand struct {
	// Operation is the host-issued operation ID of the branch. The
	// materialization and the cancellation name it back.
	Operation fileversion.OperationID

	// Target is the exact live target the new copy shows.
	Target fileversion.VersionRef

	// NewLineName is the name of the new independent line. An empty name
	// gets the default of the version layer.
	NewLineName string

	// NewThread is the thread key reserved for the new copy.
	NewThread fileversion.ThreadRef

	// NewCopyID is the identifier of the new copy. An empty ID gets the
	// default of the version layer.
	NewCopyID string

	// Leaf is the requested safe leaf name of the destination. An empty
	// leaf gets the default of the version layer.
	Leaf string

	// BranchesDir is the directory the destination lives in. An empty
	// directory is the sibling .branches/ of the workspace.
	BranchesDir string
}

// CancelBranchCommand is the explicit cancellation of a registered
// branch before its copy is published.
type CancelBranchCommand struct {
	// Intent is the operation the intent was written under.
	Intent fileversion.OperationID

	// DecisionID identifies the cancellation.
	DecisionID string

	// Reason says why.
	Reason string
}

// idleLaneMode is the mode of the duty an interface operation opens: a
// duty that never establishes a run and closes when the operation is over.
const idleLaneMode = "interface"

// The seams of the lane at the version layer. A test substitutes a
// failure to observe how the front ends classify it, or observes a call.
var (
	// planSwitch plans a switch at the seat.
	planSwitch = func(ctx context.Context, seat *fileversion.Seat, req fileversion.SwitchRequest) (fileversion.SwitchPlan, error) {
		return seat.PlanSwitch(ctx, req)
	}
	// applySwitch applies a planned switch at the seat.
	applySwitch = func(ctx context.Context, seat *fileversion.Seat, req fileversion.SwitchApplyRequest) (fileversion.SwitchApplyOutcome, error) {
		return seat.ApplySwitch(ctx, req)
	}
	// commitSwitch commits an applied switch at the seat.
	commitSwitch = func(ctx context.Context, seat *fileversion.Seat, req fileversion.SwitchCommitRequest) (fileversion.SwitchCommitResult, error) {
		return seat.CommitSwitch(ctx, req)
	}
	// rollbackFile rolls one file back at the seat.
	rollbackFile = func(ctx context.Context, seat *fileversion.Seat, req fileversion.RollbackRequest,
		approve func(fileversion.SwitchPlan) (fileversion.RollbackApproval, error)) (fileversion.RollbackResult, error) {
		return seat.RollbackFile(ctx, req, approve)
	}
	// planBranch plans the first phase of a branch at the seat.
	planBranch = func(ctx context.Context, seat *fileversion.Seat, req fileversion.BranchRequest) (fileversion.BranchIntent, error) {
		return seat.PlanBranch(ctx, req)
	}
	// cancelBranch withdraws or cancels an operation of the branch lane.
	cancelBranch = func(ctx context.Context, w *fileversion.Workspace, req fileversion.BranchCancel) (fileversion.RecordRef, error) {
		return w.CancelBranch(ctx, req)
	}
	// handoffBranch hands a registered branch over to its second phase.
	handoffBranch = func(ctx context.Context, w *fileversion.Workspace, req fileversion.BranchHandoff) (fileversion.RecordRef, error) {
		return w.HandoffBranch(ctx, req)
	}
	// closeObligation closes the duty of an interface operation.
	closeObligation = func(ctx context.Context, w *fileversion.Workspace, req fileversion.CloseObligationRequest) error {
		return w.CloseObligation(ctx, req)
	}
)

// requireIdle refuses an interface operation while the session is not
// idle: a run owns the session, the session owes a prepared record or
// the recovery is not over. A duty of the copy that did not finish is
// refused by the admission of the version layer itself.
func (s *Session) requireIdle() error {
	if err := s.checkOpen(); err != nil {
		return err
	}
	if s.recoveringNow() {
		return errRecovering()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.work != 0 {
		return fmt.Errorf("fileversion/host: a run owns the session: %w", fileversion.ErrBusy)
	}
	if s.owedCaptures != 0 {
		return fmt.Errorf("fileversion/host: the session owes %d prepared records: %w",
			s.owedCaptures, fileversion.ErrBusy)
	}
	return nil
}

// switchLane is one switch operation: the seat, the duty and the facts
// both approval front ends share.
//
// The lane borrows the seat and the duty of the running turn for a model
// switch, and takes a seat and opens a duty for an interface operation.
// The lanes of the version layer run under it: the plan saves the source
// and seals the rows, the application checks every row before the first
// write and materializes them through the write service, and the commit
// lands the binding, the generation and the notice in one frame.
type switchLane struct {
	session *Session
	seat    *fileversion.Seat
	duty    fileversion.RunObligation
	expect  fileversion.Expectation
	base    fileversion.VersionRef
	copy    fileversion.CopyState
	owner   fileversion.Owner

	// idle reports that the lane took its own seat and duty and gives
	// both back when it closes.
	idle bool
}

// runSwitchLane is the lane of a model switch: the seat, the duty and the
// admitted version of the running turn.
func (s *Session) runSwitchLane(r *Run) (*switchLane, error) {
	r.mu.Lock()
	seat, duty, base := r.seat, r.obligation, r.base
	r.mu.Unlock()
	if seat == nil || duty.Obligation == "" {
		return nil, fmt.Errorf("fileversion/host: the run holds no seat or no duty: %w", ErrNotWired)
	}
	expectation, err := s.threadExpectation(context.Background())
	if err != nil {
		return nil, err
	}
	state, err := s.copyState(context.Background())
	if err != nil {
		return nil, err
	}
	return &switchLane{
		session: s, seat: seat, duty: duty, expect: expectation, base: base,
		copy: state, owner: duty.Owner,
	}, nil
}

// idleSwitchLane is the lane of an interface operation: it takes the
// write seat of the copy and opens a duty that never establishes a run.
//
// The seat is checked against the expectation of the thread the way a run
// checks it, and the duty is opened under the operation the caller named.
// The lane closes with close; a lane that fails to open leaves nothing
// behind.
func (s *Session) idleSwitchLane(ctx context.Context, op fileversion.OperationID) (*switchLane, error) {
	if !op.Valid() {
		return nil, fmt.Errorf("fileversion/host: the operation names no identifier: %w", fileversion.ErrInvalid)
	}
	if err := s.requireIdle(); err != nil {
		return nil, err
	}
	expectation, err := s.threadExpectation(ctx)
	if err != nil {
		return nil, err
	}
	state, err := s.copyState(ctx)
	if err != nil {
		return nil, err
	}
	base, err := s.admittedVersion(ctx)
	if err != nil {
		return nil, err
	}
	owner := fileversion.Owner{HolderID: s.holderID, ClaimEpoch: 1}
	lane := &switchLane{
		session: s, expect: expectation, base: base, copy: state, owner: owner, idle: true,
	}
	err = s.withProject(func() error {
		seat, err := s.workspace.Acquire(ctx, fileversion.AdmissionRequest{
			CopyID: s.copyID, Thread: s.threadRef(), Expect: &expectation, Mode: "write",
		})
		if err != nil {
			return err
		}
		lane.seat = seat
		lane.duty, err = s.workspace.BeginRun(ctx, fileversion.RunObligationRequest{
			Operation:   fileversion.OperationID(string(op) + ":duty"),
			Seat:        seat,
			Obligation:  fileversion.ObligationID(string(op) + ":duty"),
			Thread:      s.threadRef(),
			Copy:        state,
			Version:     base,
			Owner:       owner,
			Mode:        idleLaneMode,
			ThreadHead:  base,
			PrepareOp:   fileversion.OpeningOperation(fileversion.ObligationID(string(op) + ":duty")),
			SaveOp:      fileversion.SaveOperation(fileversion.ObligationID(string(op) + ":duty")),
			InputPrefix: string(op),
		})
		if err != nil {
			_ = seat.Release(context.WithoutCancel(ctx))
			lane.seat = nil
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return lane, nil
}

// close gives the seat and the duty of an interface lane back.
//
// The duty never established a run, so it closes as a setup that was not
// established. The closing runs after the operation: a switch that
// committed moved the duty to the new generation, and the copy the record
// names is the copy the ledger holds now. The seat is given back after the
// record is durable.
func (l *switchLane) close(ctx context.Context) error {
	if !l.idle {
		return nil
	}
	work := context.WithoutCancel(ctx)
	var failure error
	err := l.session.withProject(func() error {
		state, err := l.session.copyStateLocked(work)
		if err != nil {
			return err
		}
		return closeObligation(work, l.session.workspace, fileversion.CloseObligationRequest{
			Operation:  fileversion.OperationID(string(l.duty.Obligation) + ":close"),
			Obligation: l.duty.Obligation,
			Owner:      l.duty.Owner,
			LastC:      state,
			SaveOp:     fileversion.SaveOperation(l.duty.Obligation),
			Reason:     fileversion.FinishSetupNotEstablished,
		})
	})
	if err != nil {
		failure = fmt.Errorf("fileversion/host: the duty of the interface operation did not close: %w", err)
	}
	if l.seat != nil {
		if err := l.seat.Release(work); err != nil && failure == nil {
			failure = fmt.Errorf("fileversion/host: the seat of the interface operation was not released: %w", err)
		}
		l.seat = nil
	}
	return failure
}

// request builds the request of a switch the lane runs.
func (l *switchLane) request(op fileversion.OperationID, selection fileversion.Selection, frontEnd string) fileversion.SwitchRequest {
	expect := l.expect
	return fileversion.SwitchRequest{
		Operation:  op,
		Seat:       l.seat,
		Obligation: l.duty.Obligation,
		Owner:      l.duty.Owner,
		Copy:       l.copy,
		Thread:     l.session.threadRef(),
		Expect:     &expect,
		Base:       l.base,
		Selection:  selection,
		FrontEnd:   frontEnd,
		Rules:      l.session.scopeRules(),
		Never:      l.session.neverPaths(),
		SaveOp:     fileversion.SaveOperation(l.duty.Obligation),
	}
}

// facts builds the consent and the grant that name one planned switch.
//
// Every fact comes from the plan: the saved source, the target, the
// scope, the selection and the seal of the rows. The principal, the
// decision and the direct request are the front end's, and they are
// filled in by the caller. A consent built here names exactly one plan,
// and the application refuses it for another.
func (l *switchLane) facts(plan fileversion.SwitchPlan) (switchApproval, error) {
	digest, err := fileversion.SelectionDigest(plan.Selection)
	if err != nil {
		return switchApproval{}, err
	}
	expires := timeNow().Add(l.session.approvalTTLOf()).UnixNano()
	target := plan.Target.NodeID
	return switchApproval{
		Consent: fileversion.Consent{
			ActorT:          plan.Thread,
			SourceR:         l.session.registration,
			SourceC:         plan.Copy,
			SourceV:         plan.SourceV,
			SourceTree:      plan.SourceTree,
			TargetV:         plan.Target,
			SelectionDigest: digest,
			ScopeHash:       plan.ScopeHash,
			SealDigest:      plan.Seal.Digest,
			ExpiresUTCns:    expires,
		},
		Grant: fileversion.Grant{
			GrantID:           "grant-" + string(plan.Operation),
			RegistrationID:    plan.Copy.RegistrationID,
			ArgsByteLength:    0,
			SourceC:           plan.Copy,
			SourceV:           plan.SourceV,
			TargetNode:        &target,
			PlanOrScopeDigest: plan.Seal.Digest,
			ExpiryUTCns:       expires,
		},
	}, nil
}

// interfaceApproval is the approval front end of the owner: the preview
// of the plan goes to the confirm callback and the decision that comes
// back is the consent. An empty decision or an error refuses the switch.
func (l *switchLane) interfaceApproval(confirm SwitchConfirm) switchConfirm {
	return func(plan fileversion.SwitchPlan) (switchApproval, error) {
		approval, err := l.facts(plan)
		if err != nil {
			return switchApproval{}, err
		}
		if confirm == nil {
			return switchApproval{}, fmt.Errorf("fileversion/host: the interface switch has no confirm callback: %w", fileversion.ErrApprovalRequired)
		}
		decision, err := confirm(switchPreviewOf(plan))
		if err != nil {
			return switchApproval{}, err
		}
		if decision == "" {
			return switchApproval{}, fmt.Errorf("fileversion/host: the owner refused the switch %q: %w", plan.Operation, ErrGrantMissing)
		}
		approval.Consent.Principal = "ui"
		approval.Consent.DecisionID = decision
		return approval, nil
	}
}

// switchPreviewOf renders a plan as the owner sees it.
func switchPreviewOf(plan fileversion.SwitchPlan) SwitchPreview {
	preview := SwitchPreview{
		Operation:  plan.Operation,
		Copy:       plan.Copy.CopyID,
		Generation: plan.Generation,
		Source:     plan.SourceV,
		Target:     plan.Target,
		SourceTree: plan.SourceTree,
		Seal:       plan.Seal.Digest,
		Selection:  plan.Selection,
	}
	for _, row := range plan.Rows {
		action := "checked"
		if len(row.AllowedActions) > 0 {
			action = strings.Join(row.AllowedActions, ",")
		}
		preview.Rows = append(preview.Rows, EscapePath(row.Path)+"  "+action)
	}
	preview.HandEdits = escapePaths(plan.HandEdits)
	return preview
}

// switchLimits are the bounds of the writes of one operation.
func switchLimits(paths int) fileversion.CaptureLimits {
	count := int64(paths)
	if count > switchMaxPaths {
		count = switchMaxPaths
	}
	return fileversion.CaptureLimits{
		MaxPaths:          count,
		MaxWrites:         count,
		MaxFileBytes:      switchMaxFileBytes,
		MaxStageBytes:     switchMaxTotalBytes,
		MaxPublishedBytes: switchMaxTotalBytes,
		MaxRecoveryBytes:  switchMaxTotalBytes,
	}
}

// run runs one switch from the plan to the commit under one approval
// front end.
//
// The plan is made first and shown to the front end; nothing is applied
// before the approval names it. The application then verifies the target,
// checks every row before the first live write and materializes the rows
// through the write service, and the commit lands the binding, the
// generation and the notice in one frame. A refusal of the front end
// leaves the saved source saved and applies nothing.
func (l *switchLane) run(ctx context.Context, op fileversion.OperationID, selection fileversion.Selection,
	frontEnd string, confirm switchConfirm) (fileversion.SwitchCommitResult, error) {
	plan, err := l.plan(ctx, op, selection, frontEnd)
	if err != nil {
		return fileversion.SwitchCommitResult{}, err
	}
	approval, err := confirm(plan)
	if err != nil {
		// The front end refused the plan: the request of the operation
		// holds the saved source, and the refusal withdraws it so the
		// copy is not held for a recovery.
		if cancelErr := l.cancel(ctx, op, "the approval front end refused the plan"); cancelErr != nil {
			return fileversion.SwitchCommitResult{}, errors.Join(err, cancelErr)
		}
		return fileversion.SwitchCommitResult{}, err
	}
	var outcome fileversion.SwitchApplyOutcome
	err = l.session.withProject(func() error {
		var err error
		outcome, err = applySwitch(ctx, l.seat, fileversion.SwitchApplyRequest{
			Seat:     l.seat,
			Plan:     plan,
			Grant:    approval.Grant,
			Consent:  approval.Consent,
			Capacity: l.session.capacity(),
			Limits:   switchLimits(len(plan.Rows)),
		})
		return err
	})
	if err != nil {
		// A prepared switch stays with the recovery lane.
		if outcome.Prepared {
			return fileversion.SwitchCommitResult{}, errors.Join(fileversion.ErrRecoveryRequired, err)
		}
		return fileversion.SwitchCommitResult{}, l.withdrawIfSoft(ctx, op, err)
	}
	var result fileversion.SwitchCommitResult
	err = l.session.withProject(func() error {
		var err error
		result, err = commitSwitch(ctx, l.seat, fileversion.SwitchCommitRequest{
			Seat:    l.seat,
			Plan:    plan,
			Apply:   outcome,
			Consent: approval.Consent,
			Writes:  outcome.Writes,
			Guard:   approval.Guard,
		})
		return err
	})
	if err != nil {
		// A prepared switch stays with the recovery lane.
		if outcome.Prepared {
			return fileversion.SwitchCommitResult{}, errors.Join(fileversion.ErrRecoveryRequired, err)
		}
		return fileversion.SwitchCommitResult{}, l.withdrawIfSoft(ctx, op, err)
	}
	return result, nil
}

// withdrawIfSoft withdraws the request of an operation the version layer
// refused before anything applied. A refusal the model or the owner can
// answer with another call leaves nothing pending; a failure that left a
// preparation or a write behind stays for the recovery.
func (l *switchLane) withdrawIfSoft(ctx context.Context, op fileversion.OperationID, err error) error {
	if !softSwitchRefusal(err) {
		return err
	}
	if cancelErr := l.cancel(ctx, op, "the version layer refused the plan"); cancelErr != nil {
		return errors.Join(err, cancelErr)
	}
	return err
}

// cancel withdraws the request of an operation that applied nothing: the
// switch request of the operation holds the saved source, and the
// cancellation releases it. A request that was never written cancels
// nothing.
func (l *switchLane) cancel(ctx context.Context, op fileversion.OperationID, reason string) error {
	if !op.Valid() {
		return nil
	}
	return l.session.withProject(func() error {
		_, err := cancelBranch(ctx, l.session.workspace, fileversion.BranchCancel{
			Intent:     op,
			Seat:       l.seat,
			DecisionID: "refused",
			Owner:      l.duty.Owner,
			Reason:     reason,
		})
		if errors.Is(err, fileversion.ErrNotFound) {
			return nil
		}
		return err
	})
}

// plan makes the plan of one switch: the request record, the source save
// and the sealed rows. A retry of the operation answers with the plan it
// committed.
func (l *switchLane) plan(ctx context.Context, op fileversion.OperationID, selection fileversion.Selection,
	frontEnd string) (fileversion.SwitchPlan, error) {
	var plan fileversion.SwitchPlan
	err := l.session.withProject(func() error {
		var err error
		plan, err = planSwitch(ctx, l.seat, l.request(op, selection, frontEnd))
		return err
	})
	return plan, err
}

// fillBranch fills the facts of the seat and the duty into the request of
// a branch.
func (l *switchLane) fillBranch(req fileversion.BranchRequest, frontEnd string) fileversion.BranchRequest {
	req.Seat = l.seat
	req.Obligation = l.duty.Obligation
	req.Owner = l.duty.Owner
	req.Copy = l.copy
	req.Thread = l.session.threadRef()
	req.Expect = &l.expect
	req.Base = l.base
	req.FrontEnd = frontEnd
	req.Rules = l.session.scopeRules()
	req.Never = l.session.neverPaths()
	req.SaveOp = fileversion.SaveOperation(l.duty.Obligation)
	return req
}

// fillRollback fills the facts of the seat and the duty into the request of
// a rollback.
func (l *switchLane) fillRollback(req fileversion.RollbackRequest, frontEnd string) fileversion.RollbackRequest {
	req.Seat = l.seat
	req.Obligation = l.duty.Obligation
	req.Owner = l.duty.Owner
	req.Copy = l.copy
	req.Thread = l.session.threadRef()
	req.Expect = &l.expect
	req.Base = l.base
	req.FrontEnd = frontEnd
	req.Rules = l.session.scopeRules()
	req.Never = l.session.neverPaths()
	req.SaveOp = fileversion.SaveOperation(l.duty.Obligation)
	return req
}

// planBranch runs the first phase of a directory branch under the approval
// the caller hands in: the source is saved, the target is pinned and the
// intent is registered when the approval names the plan. The lane fills
// the facts of the seat and the duty into the request.
func (l *switchLane) planBranch(ctx context.Context, req fileversion.BranchRequest, frontEnd string,
	approve func(fileversion.BranchPlan) (fileversion.Consent, error)) (fileversion.BranchIntent, error) {
	req = l.fillBranch(req, frontEnd)
	req.Approve = approve
	var intent fileversion.BranchIntent
	err := l.session.withProject(func() error {
		var err error
		intent, err = planBranch(ctx, l.seat, req)
		return err
	})
	if err != nil {
		// A refused approval registered no intent; the request it left
		// is withdrawn so the source copy is not held.
		if cancelErr := l.cancel(ctx, req.Operation, "the approval front end refused the branch"); cancelErr != nil {
			return intent, errors.Join(err, cancelErr)
		}
	}
	return intent, err
}

// rollback runs one single-file rollback under one approval front end.
//
// The rollback is the switch of one path: the version layer plans it,
// saves the source and seals the rows, shows the plan to the front end
// and runs the application and the commit under the approval.
func (l *switchLane) rollback(ctx context.Context, req fileversion.RollbackRequest,
	confirm switchConfirm) (fileversion.RollbackResult, error) {
	req = l.fillRollback(req, req.FrontEnd)
	var result fileversion.RollbackResult
	err := l.session.withProject(func() error {
		var err error
		result, err = rollbackFile(ctx, l.seat, req, func(plan fileversion.SwitchPlan) (fileversion.RollbackApproval, error) {
			approval, err := confirm(plan)
			if err != nil {
				return fileversion.RollbackApproval{}, err
			}
			return fileversion.RollbackApproval{
				Consent:  approval.Consent,
				Grant:    approval.Grant,
				Capacity: l.session.capacity(),
				Limits:   switchLimits(len(plan.Rows)),
				Guard:    approval.Guard,
			}, nil
		})
		return err
	})
	if err != nil {
		// The rollback committed its plan before it asked the front end;
		// a refusal withdraws the request the plan holds.
		if cancelErr := l.cancel(ctx, req.Operation, "the approval front end refused the rollback"); cancelErr != nil {
			return result, errors.Join(err, cancelErr)
		}
	}
	return result, err
}

// branch runs the first phase of a directory branch under the approval
// front end of the owner and hands the branch over to the second phase.
//
// The plan saves the source and pins the target, the front end approves
// it and the intent is registered. The handoff is written right after
// it: an interface branch asserts no source run, and the record releases
// the seat of the lane once it is durable. A branch the front end
// refused registers nothing.
func (l *switchLane) branch(ctx context.Context, req fileversion.BranchRequest, confirm BranchConfirm) (fileversion.BranchIntent, error) {
	intent, err := l.planBranch(ctx, req, "ui", func(plan fileversion.BranchPlan) (fileversion.Consent, error) {
		digest, err := fileversion.SelectionDigest(plan.Selection)
		if err != nil {
			return fileversion.Consent{}, err
		}
		if confirm == nil {
			return fileversion.Consent{}, fmt.Errorf("fileversion/host: the interface branch has no confirm callback: %w", fileversion.ErrApprovalRequired)
		}
		preview := BranchPreview{
			Operation:   plan.Operation,
			Copy:        plan.Copy.CopyID,
			Generation:  plan.Generation,
			Source:      plan.SourceV,
			Target:      plan.TargetV,
			SourceTree:  plan.SourceTree,
			Seal:        plan.Seal.Digest,
			LineName:    plan.LineName,
			NewCopyID:   plan.NewCopyID,
			NewThread:   plan.NewT,
			Destination: plan.Destination.CanonicalPath,
		}
		for _, row := range plan.Rows {
			preview.Rows = append(preview.Rows, EscapePath(row.Path))
		}
		decision, err := confirm(preview)
		if err != nil {
			return fileversion.Consent{}, err
		}
		if decision == "" {
			return fileversion.Consent{}, fmt.Errorf("fileversion/host: the owner refused the branch %q: %w", plan.Operation, ErrGrantMissing)
		}
		return fileversion.Consent{
			Principal:       "ui",
			DecisionID:      decision,
			ActorT:          plan.Thread,
			SourceR:         l.session.registration,
			SourceC:         plan.Copy,
			SourceV:         plan.SourceV,
			SourceTree:      plan.SourceTree,
			TargetV:         plan.TargetV,
			SelectionDigest: digest,
			ScopeHash:       plan.ScopeHash,
			SealDigest:      plan.Seal.Digest,
			ExpiresUTCns:    timeNow().Add(l.session.approvalTTLOf()).UnixNano(),
		}, nil
	})
	if err != nil {
		return fileversion.BranchIntent{}, err
	}
	err = l.session.withProject(func() error {
		_, err := handoffBranch(ctx, l.session.workspace, fileversion.BranchHandoff{
			Intent:  req.Operation,
			Seat:    l.seat,
			Owner:   l.duty.Owner,
			SourceC: l.copy,
		})
		return err
	})
	if err != nil {
		return fileversion.BranchIntent{}, err
	}
	// The handoff released the seat; the lane must not release it twice.
	l.seat = nil
	return intent, nil
}

// Switch runs one explicit switch of the copy the session drives.
//
// The session has to be idle: a run that owns the session, a prepared
// record the session still owes or a recovery in progress refuses the
// operation before a seat is taken. The lane takes the write seat of the
// copy, opens a duty of its own, plans the switch and shows the plan to
// the confirm callback. The decision that comes back approves the exact
// source, target and rows; the application and the commit run under it
// and the commit queues the notice the owner receives. The duty closes
// and the seat is given back when the operation is over, whatever its
// outcome.
func (s *Session) Switch(ctx context.Context, cmd SwitchCommand, confirm SwitchConfirm) (OperationStatus, error) {
	selection, err := switchSelectionOf(cmd.Action, cmd.Route, cmd.Target, cmd.Path, cmd.NewLineName)
	if err != nil {
		return OperationStatus{}, err
	}
	return s.runIdleSwitch(ctx, cmd.Operation, selection, confirm)
}

// runIdleSwitch runs one interface switch and gives the lane back.
func (s *Session) runIdleSwitch(ctx context.Context, op fileversion.OperationID,
	selection fileversion.Selection, confirm SwitchConfirm) (OperationStatus, error) {
	lane, err := s.idleSwitchLane(ctx, op)
	if err != nil {
		return OperationStatus{}, err
	}
	result, runErr := lane.run(ctx, op, selection, "ui", lane.interfaceApproval(confirm))
	// The lane gives the seat and the duty back after every outcome; a
	// failure of the close is kept beside the failure of the operation.
	runErr = errors.Join(runErr, lane.close(ctx))
	if runErr != nil {
		return OperationStatus{ID: op, Kind: "switch", Err: runErr}, runErr
	}
	return OperationStatus{ID: op, Kind: "switch_commit", Done: true, Text: result.Text}, nil
}

// RollbackFile rolls one file of the copy back from a donor.
//
// The operation is the single-file rollback of the version layer under
// the interface front end: the lane takes the seat and a duty, the
// rollback plans the one path, saves the source and shows the plan to
// the confirm callback, and the application and the commit run under the
// decision.
func (s *Session) RollbackFile(ctx context.Context, cmd RollbackCommand, confirm SwitchConfirm) (OperationStatus, error) {
	if strings.TrimSpace(cmd.Path) == "" {
		return OperationStatus{}, fmt.Errorf("fileversion/host: the rollback names no path: %w", fileversion.ErrInvalid)
	}
	lane, err := s.idleSwitchLane(ctx, cmd.Operation)
	if err != nil {
		return OperationStatus{}, err
	}
	result, runErr := lane.rollback(ctx, fileversion.RollbackRequest{
		Operation: cmd.Operation,
		Donor:     cmd.Donor,
		Path:      cmd.Path,
		FrontEnd:  "ui",
	}, lane.interfaceApproval(confirm))
	// The lane gives the seat and the duty back after every outcome; a
	// failure of the close is kept beside the failure of the operation.
	runErr = errors.Join(runErr, lane.close(ctx))
	if runErr != nil {
		return OperationStatus{ID: cmd.Operation, Kind: "rollback", Err: runErr}, runErr
	}
	return OperationStatus{ID: cmd.Operation, Kind: "switch_commit", Done: true, Text: result.Text}, nil
}

// PlanBranch registers the intent of one directory branch.
//
// The first phase pins the target, saves the source and seals the rows
// of the plan from the empty destination to the target; the confirm
// callback decides on that plan and the intent is registered under its
// decision. The handoff to the second phase is written right after it,
// so the materialization can start once the owner asks for it. The
// source copy and its binding do not change.
func (s *Session) PlanBranch(ctx context.Context, cmd BranchCommand, confirm BranchConfirm) (OperationStatus, error) {
	if cmd.NewThread.ThreadID == "" || cmd.NewThread.StoreNamespace == "" {
		return OperationStatus{}, fmt.Errorf("fileversion/host: the branch names no thread key: %w", fileversion.ErrInvalid)
	}
	lane, err := s.idleSwitchLane(ctx, cmd.Operation)
	if err != nil {
		return OperationStatus{}, err
	}
	intent, runErr := lane.branch(ctx, fileversion.BranchRequest{
		Operation:   cmd.Operation,
		TargetV:     cmd.Target,
		NewLineName: cmd.NewLineName,
		NewThread:   cmd.NewThread,
		NewCopyID:   cmd.NewCopyID,
		Leaf:        cmd.Leaf,
		BranchesDir: cmd.BranchesDir,
	}, confirm)
	// The lane gives the seat and the duty back after every outcome; a
	// failure of the close is kept beside the failure of the operation.
	runErr = errors.Join(runErr, lane.close(ctx))
	if runErr != nil {
		return OperationStatus{ID: cmd.Operation, Kind: "dir_intent", Err: runErr}, runErr
	}
	return OperationStatus{ID: fileversion.OperationID(intent.IntentID), Kind: "dir_intent", Done: true}, nil
}

// MaterializeBranch runs the second phase of a registered and handed-off
// branch and publishes the new copy.
//
// The session has to be idle and holds no seat: the phase takes the
// registry lock, the copy locks of both copies and the project lock in
// that order, and a handle that holds one of them is refused. The
// destination is created, the pinned node is materialized through the
// write service and the new copy is published with its thread binding.
func (s *Session) MaterializeBranch(ctx context.Context, intent fileversion.OperationID) (OperationStatus, error) {
	if !intent.Valid() {
		return OperationStatus{}, fmt.Errorf("fileversion/host: the materialization names no intent: %w", fileversion.ErrInvalid)
	}
	if err := s.requireIdle(); err != nil {
		return OperationStatus{}, err
	}
	var outcome fileversion.BranchOutcome
	err := s.withProject(func() error {
		var err error
		outcome, err = s.workspace.MaterializeBranch(ctx, fileversion.BranchMaterialize{
			Intent:   intent,
			Capacity: s.capacity(),
			Limits:   switchLimits(0),
		})
		return err
	})
	if err != nil {
		return OperationStatus{ID: intent, Kind: "dir_complete", Err: err}, err
	}
	return OperationStatus{ID: intent, Kind: "dir_complete", Done: outcome.Completed}, nil
}

// CancelBranch cancels a registered branch before its copy is published.
//
// The cancellation removes the authority of the operation and the
// reservations it no longer needs; nothing is deleted, and a destination
// that was partly filled is left as it is for an explicit disposition.
func (s *Session) CancelBranch(ctx context.Context, cmd CancelBranchCommand) (OperationStatus, error) {
	if !cmd.Intent.Valid() {
		return OperationStatus{}, fmt.Errorf("fileversion/host: the cancellation names no intent: %w", fileversion.ErrInvalid)
	}
	if strings.TrimSpace(cmd.DecisionID) == "" {
		return OperationStatus{}, fmt.Errorf("fileversion/host: the cancellation names no decision: %w", fileversion.ErrInvalid)
	}
	if err := s.requireIdle(); err != nil {
		return OperationStatus{}, err
	}
	err := s.withProject(func() error {
		_, err := s.workspace.CancelBranch(ctx, fileversion.BranchCancel{
			Intent:     cmd.Intent,
			DecisionID: cmd.DecisionID,
			Owner:      fileversion.Owner{HolderID: s.holderID, ClaimEpoch: 1},
			Reason:     cmd.Reason,
		})
		return err
	})
	if err != nil {
		return OperationStatus{ID: cmd.Intent, Kind: "operation_cancel", Err: err}, err
	}
	return OperationStatus{ID: cmd.Intent, Kind: "operation_cancel", Done: true}, nil
}

// Relocate relocates the copy the session drives: a renamed or migrated
// directory keeps its registration, or a copied directory registers as
// an independent copy.
//
// The relocation is the explicit decision of the owner: the
// ConfirmationID of the request is that decision, and one decision
// confirms one relocation. The session has to be idle; the lane claims
// the copy for the whole call and takes the registry lock, the copy
// locks and the project lock in order. The thread, the copy, the scope
// rules and the never paths of the session fill the fields the request
// leaves empty.
func (s *Session) Relocate(ctx context.Context, req fileversion.RelocateRequest) (fileversion.RelocateResult, error) {
	if err := s.requireIdle(); err != nil {
		return fileversion.RelocateResult{}, err
	}
	if req.Thread == (fileversion.ThreadRef{}) {
		req.Thread = s.threadRef()
	}
	if req.Copy == (fileversion.CopyState{}) {
		state, err := s.copyState(ctx)
		if err != nil {
			return fileversion.RelocateResult{}, err
		}
		req.Copy = state
	}
	if req.Rules.RuleVersion == 0 && len(req.Rules.OrdinaryIncludes) == 0 && len(req.Rules.Excludes) == 0 &&
		req.Rules.MaxFileBytes == 0 && req.Rules.MaxFiles == 0 && req.Rules.MaxDepth == 0 && req.Rules.MaxTotalBytes == 0 {
		req.Rules = s.scopeRules()
	}
	if len(req.Never) == 0 {
		req.Never = s.neverPaths()
	}
	var result fileversion.RelocateResult
	err := s.withProject(func() error {
		var err error
		result, err = s.workspace.Relocate(ctx, req)
		return err
	})
	return result, err
}

// switchSelectionOf validates the selection of an interface switch and
// names its defaults: a whole action and a history route.
func switchSelectionOf(action, route string, target fileversion.VersionRef, path, newLineName string) (fileversion.Selection, error) {
	if action == "" {
		action = "whole"
	}
	if route == "" {
		route = "history"
	}
	switch action {
	case "whole":
	case "singleFile", "directory":
		if strings.TrimSpace(path) == "" {
			return fileversion.Selection{}, fmt.Errorf("fileversion/host: the %s action names no path: %w", action, fileversion.ErrInvalid)
		}
	default:
		return fileversion.Selection{}, fmt.Errorf("fileversion/host: the action %q is unknown: %w", action, fileversion.ErrInvalid)
	}
	switch route {
	case "history", "lineHead", "newLine":
	default:
		return fileversion.Selection{}, fmt.Errorf("fileversion/host: the route %q is unknown: %w", route, fileversion.ErrInvalid)
	}
	return fileversion.Selection{
		Action:      action,
		TargetV:     target,
		Route:       route,
		Path:        path,
		NewLineName: newLineName,
	}, nil
}

// approvalTTLOf is the life of one consent the session mints.
func (s *Session) approvalTTLOf() time.Duration {
	if s.approvalTTL <= 0 {
		return defaultApprovalTTL
	}
	return s.approvalTTL
}

// defaultCapacityPlan declares the arenas of a session that names none:
// two directories beside the workspace, one for the placeholders of the
// workspace class and one for the recovery space, with no budget of
// their own. The bounds of every operation come from the limits of the
// lane; a host that holds a filesystem budget declares it in Config.
func defaultCapacityPlan(workspacePath string) (fileversion.CapacityPlan, error) {
	if workspacePath == "" {
		return fileversion.CapacityPlan{}, fmt.Errorf("fileversion/host: the session names no workspace: %w", ErrInvalidConfig)
	}
	root := filepath.Join(filepath.Dir(workspacePath), "."+filepath.Base(workspacePath)+".reserve")
	workspace := filepath.Join(root, "workspace")
	recovery := filepath.Join(root, "recovery")
	for _, dir := range []string{workspace, recovery} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fileversion.CapacityPlan{}, fmt.Errorf("fileversion/host: the arena %s: %w", dir, err)
		}
	}
	return fileversion.CapacityPlan{
		Workspace: fileversion.CapacityArena{FsID: "fs:" + workspace, Root: workspace, ArenaID: "workspace", Enforce: true},
		Recovery:  fileversion.CapacityArena{FsID: "fs:" + recovery, Root: recovery, ArenaID: "recovery", Enforce: true, Protect: true},
	}, nil
}

// capacity returns the capacity manager of the session.
func (s *Session) capacity() *fileversion.CapacityManager {
	return s.capacityManager
}

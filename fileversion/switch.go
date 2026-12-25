package fileversion

// The plan of a switch.
//
// A switch has two halves. The plan saves the source and names the exact
// target; it writes nothing into the managed tree. The application
// verifies the target, checks every row of the plan before the first live
// write and materializes the rows through the write service.
//
// The request record is the durable key of the operation. It pins the
// source anchor, the selected node and the scopes, so a retry of the plan
// finds the same key before a scan ever allocates a node.
//
// The source save is the boundary save of the switch: it scans the source
// under the bounded window of the capture contract, saves the dirty
// resident state through the save lane and commits the boundary_saved
// record of the source. A save that failed leaves no restore write
// behind, and a head that moved under the scan is never advanced by it.

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// The actions a selection may name.
const (
	// switchActionWhole restores the whole managed tree.
	switchActionWhole = "whole"
	// switchActionSingleFile restores one file of the source.
	switchActionSingleFile = "singleFile"
	// switchActionDirectory restores one directory of the source.
	switchActionDirectory = "directory"
)

// The routes a selection may name.
const (
	// switchRouteHead attaches the switch to the selected head.
	switchRouteHead = "lineHead"
	// switchRouteHistory inspects a fixed node and moves no line.
	switchRouteHistory = "history"
	// switchRouteNewLine installs a new line at the selected node.
	switchRouteNewLine = "newLine"
	// switchRouteAppendSource appends to the source line.
	switchRouteAppendSource = "appendSource"
)

// The routes the save of the source may take.
const (
	// switchSaveSourceHead advances the source line to the saved node.
	switchSaveSourceHead = "sourceHead"
	// switchSaveHeld keeps the saved node and moves no shared line.
	switchSaveHeld = "held"
)

// SwitchRequest is one request to plan a switch.
//
// The request names the facts the plan checks: the seat and the copy it
// acts on, the thread and its expectation, the duty the switch serves and
// the version the source shows. The selection names the action, the
// selected node and the route the switch takes.
type SwitchRequest struct {
	// Operation is the host-issued operation ID of the switch. The
	// request record is written under it, so a retry of the plan writes
	// the same record and answers with the same plan.
	Operation OperationID

	// Seat is the seat the switch runs under. It is the seat of the
	// running turn for a model switch and a freshly taken seat for an
	// idle one.
	Seat *Seat

	// Obligation names the duty the switch serves.
	Obligation ObligationID

	// Owner is the holder of the seat.
	Owner Owner

	// Copy is the physical copy the switch acts on.
	Copy CopyState

	// Thread is the durable thread the switch belongs to.
	Thread ThreadRef

	// Expect is the thread's expectation of the copy, when the caller
	// has one.
	Expect *Expectation

	// Base is the committed version the source shows: the head H.
	Base VersionRef

	// Selection names the action, the selected node and the route.
	Selection Selection

	// FrontEnd names who asked for the switch: a model or the owner.
	FrontEnd string

	// Rules are the scope rules of the full scan of the source.
	Rules Scope

	// Never are the absolute paths the scan must never read.
	Never []string

	// Program is the last completed program component carried along by
	// the scan.
	Program *ProgramComponent

	// SaveOp names the save operation of the duty. It owns the source
	// save.
	SaveOp OperationID

	// ConflictRef names the conflict the switch acts on, when it answers
	// one.
	ConflictRef *RecordRef

	// Branch reports that the switch is the source save of a directory
	// branch: the only lane a new-directory decision answers. It is not
	// recorded; the intent of the branch is.
	Branch bool
}

// SwitchPlan is the plan a switch was prepared from.
//
// The plan names the saved source P, the target the switch restores and
// the window of the scan that read the source. It carries no write
// authority: the application verifies the target and the site again
// before it writes anything.
type SwitchPlan struct {
	// Operation is the operation the plan belongs to.
	Operation OperationID

	// RequestID is the ID of the request record.
	RequestID string

	// RequestRef is the reference of the request record.
	RequestRef RecordRef

	// Copy is the copy the switch acts on.
	Copy CopyState

	// Thread is the thread the switch belongs to.
	Thread ThreadRef

	// Owner is the holder of the seat.
	Owner Owner

	// Obligation is the duty the switch serves.
	Obligation ObligationID

	// Source is the saved source P.
	Source NodeID

	// SourceTree is the tree of the saved source.
	SourceTree string

	// SourceV is the version the saved source belongs to.
	SourceV VersionRef

	// Head is the head the source save compared with.
	Head NodeID

	// Route is the route the save of the source took: sourceHead or
	// held.
	Route string

	// Reused reports that the source did not change: the plan reuses
	// the node of the head instead of committing a new one.
	Reused bool

	// Window is the window of the attempt that settled.
	Window ScanWindow

	// Attempts are the windows of every attempt of the scan, in order.
	Attempts []ScanWindow

	// HandEdits are the paths the scan found changed.
	HandEdits []string

	// Target is the selected node the switch restores.
	Target VersionRef

	// Selection is the selection the plan was made for.
	Selection Selection

	// Scope is the frozen scope of the scan of the source.
	Scope ScanScope

	// ScopeHash identifies the frozen scope.
	ScopeHash string

	// Generation is the generation the copy keeps. The plan never
	// changes it.
	Generation uint64

	// SaveOp is the save operation of the duty.
	SaveOp OperationID

	// Rows are the approved rows of the plan: one per path the switch
	// acts on. They name the state the site holds and the state the
	// target holds, and they are the plan the front end showed.
	Rows []PlanRow

	// Seal is the seal of the rows. The approval names the seal, so a
	// plan that changed after the approval does not match it.
	Seal PlanSeal
}

// checkLive reports whether the seat still holds the write copy lock it
// was given and its physical root still matches the held descriptor. A
// released seat, a read-only seat or a mismatched seat parameter
// authorizes nothing.
func (s *Seat) checkLive(reqSeat *Seat, copyID string) error {
	if s == nil || s.workspace == nil {
		return fmt.Errorf("fileversion: the seat holds no workspace: %w", ErrInvalid)
	}
	if reqSeat == nil || reqSeat != s || s.copyID != copyID {
		return fmt.Errorf("fileversion: the seat holds another copy: %w", ErrInvalid)
	}
	if s.mode != "write" {
		return fmt.Errorf("fileversion: the seat mode %q cannot run a switch: %w", s.mode, ErrInvalid)
	}
	// The acquisition is the authority. The token of this seat has to be
	// the token the workspace holds for its copy: a release retired it,
	// and a reader that seated the same copy afterwards holds another
	// token. The copy lock and the process claim say the copy is seated,
	// never that this seat is the one seated.
	key := seatKey{repo: s.workspace.store.info.id, copyID: s.copyID}
	current, ok := activeSeats.Load(key)
	held, same := current.(*seatToken)
	if !ok || !same || s.token == nil || held.serial != s.token.serial {
		return fmt.Errorf("fileversion: the seat of the copy %q is not the current acquisition: %w", s.copyID, ErrInvalid)
	}
	s.workspace.mu.Lock()
	locked := s.workspace.held.copies[s.copyID]
	s.workspace.mu.Unlock()
	if !locked {
		return fmt.Errorf("fileversion: the seat of the copy %q was released: %w", s.copyID, ErrInvalid)
	}
	return s.workspace.verifyRoot()
}

// PlanSwitch plans one switch.
//
// The plan takes the seat of the copy, checks the facts of the switch
// under the project lock and commits the request record there. The request
// is the key of the operation: a retry finds it before a scan ever
// allocates a node.
//
// The source is then saved under the bounded window of the capture
// contract and the boundary save of the source is committed. A plan that
// is already committed answers the call with the plan it committed, and a
// request whose save did not finish continues that save.
//
// The plan writes nothing into the managed tree.
func (s *Seat) PlanSwitch(ctx context.Context, req SwitchRequest) (SwitchPlan, error) {
	w := s.workspace
	if w == nil {
		return SwitchPlan{}, fmt.Errorf("fileversion: the seat holds no workspace: %w", ErrInvalid)
	}
	if !req.Operation.Valid() {
		return SwitchPlan{}, fmt.Errorf("fileversion: the switch names no operation: %w", ErrInvalid)
	}
	// The children of the operation name the request, the source save, the
	// plan parts, the preview, the preparation, the stop, the reservation
	// and every write receipt. The long children are digested; the source
	// save keeps its plain suffix, so an operation too long for it is
	// refused before any record is written.
	if !validOp(string(req.Operation) + ":source") {
		return SwitchPlan{}, fmt.Errorf("fileversion: the operation %q names child IDs past the bound: %w", req.Operation, ErrInvalid)
	}
	if req.Obligation == "" {
		return SwitchPlan{}, fmt.Errorf("fileversion: the switch names no duty: %w", ErrInvalid)
	}
	if err := s.checkLive(req.Seat, req.Copy.CopyID); err != nil {
		return SwitchPlan{}, err
	}
	if req.Base.NodeID == 0 {
		return SwitchPlan{}, fmt.Errorf("fileversion: the switch names no source version: %w", ErrInvalid)
	}
	// The request itself is validated before any record is written: a
	// front end that is neither the UI nor the model, an illegal
	// selection path or a missing target leaves nothing behind, not even
	// the request record or the source save.
	if req.FrontEnd != "ui" && req.FrontEnd != "model" {
		return SwitchPlan{}, fmt.Errorf("fileversion: the front end %q is unknown: %w", req.FrontEnd, ErrInvalid)
	}
	if err := checkSwitchSelectionShape(req.Selection); err != nil {
		return SwitchPlan{}, err
	}
	// The save operation is the duty's: it is checked before the operation
	// is looked up, so a retry that names another save is refused like a
	// first request, and nothing of the request is recorded.
	if err := w.withProject(ctx, func(idx *index) error {
		duty, ok := idx.ext.obligations[string(req.Obligation)]
		if !ok {
			return fmt.Errorf("fileversion: the duty %q is not open: %w", req.Obligation, ErrNotFound)
		}
		if duty.SaveOp != "" && duty.SaveOp != req.SaveOp {
			return fmt.Errorf("fileversion: the duty %q saves through %q, the request names %q: %w",
				req.Obligation, duty.SaveOp, req.SaveOp, ErrInvalid)
		}
		return nil
	}); err != nil {
		return SwitchPlan{}, err
	}
	scope, err := w.FrozenScope(req.Rules, req.Never)
	if err != nil {
		return SwitchPlan{}, err
	}
	// The operation is looked up before any new work: an identical retry
	// answers with the committed plan, and a retry with changed input
	// returns ErrOperationMismatch before checking mutable state.
	prior, err := w.lookupSwitchPlan(ctx, req, scope)
	if err != nil {
		return SwitchPlan{}, err
	}
	if prior != nil {
		return *prior, nil
	}
	// The facts of the seat, of the duty and of the selection are checked
	// under the project lock, and the request is committed there.
	if err := w.withProject(ctx, func(idx *index) error {
		return w.admitSwitchRequest(idx, req, scope)
	}); err != nil {
		return SwitchPlan{}, err
	}
	plan, err := w.saveSwitchSource(ctx, req, scope)
	if err != nil {
		return SwitchPlan{}, err
	}
	if ref, err := w.switchRequestRef(ctx, req.Operation); err == nil {
		plan.RequestRef = ref
	}
	// The rows of the plan are built and sealed here: the plan the front
	// end shows is the plan the approval names. A row that cannot be
	// built stops the plan before any restore write. The sealed rows are
	// recorded as the preview part of the plan, so a retry of the plan
	// answers with these rows and this seal and not with a new read of a
	// site that may have changed since.
	rows, seal, err := w.switchPreview(ctx, req.Seat, plan)
	if err != nil {
		return SwitchPlan{}, err
	}
	plan.Rows = rows
	plan.Seal = seal
	if !switchPreviewDisabled {
		if err := w.commitSwitchPreview(ctx, req, plan); err != nil {
			return SwitchPlan{}, err
		}
	}
	// The seat is revalidated after the save and the preview: a handoff
	// during either is caught before the plan is handed out.
	if err := s.checkLive(req.Seat, req.Copy.CopyID); err != nil {
		return SwitchPlan{}, err
	}
	return plan, nil
}

// switchPreviewDisabled skips recording the preview part of a plan. It is
// a package seam for the tests that exercise the row validation of an
// application directly, on a plan whose rows they change on purpose.
var switchPreviewDisabled = false

// commitSwitchPreview records the sealed rows of a plan as its preview
// part. The part grants no write authority: the application verifies the
// rows against the saved source, the verified target and the site again.
// The part is appended under the project lock, like every other record.
func (w *Workspace) commitSwitchPreview(ctx context.Context, req SwitchRequest, plan SwitchPlan) error {
	partAsk := &PlanPartAsk{
		Project: w.project,
		OwnerOp: req.Operation,
		PlanID:  string(switchPreviewPlanID(req.Operation)),
		Index:   0,
		Rows:    plan.Rows,
	}
	partOut := &PlanPartOut{
		AtUTCns:  timeNow().UnixNano(),
		Digest:   planPartDigest(plan.Rows),
		RowCount: uint64(len(plan.Rows)),
	}
	return w.withProject(ctx, func(idx *index) error {
		_, err := w.appendSwitchRecord(switchPreviewOp(req.Operation), partAsk, partOut, nil)
		return err
	})
}

// switchPreviewOp and switchPreviewPlanID name the operation and the plan
// of the preview part of a switch.
func switchPreviewOp(op OperationID) OperationID { return switchChildOp(op, ":preview") }

func switchPreviewPlanID(op OperationID) string { return string(op) + ":preview" }

// switchRequestAsk builds the canonical switch_request ask for a request.
func (w *Workspace) switchRequestAsk(req SwitchRequest, scope ScanScope) *SwitchRequestAsk {
	return &SwitchRequestAsk{
		Project: w.project,
		Base: SwitchBase{
			Registration: w.registration,
			Copy:         req.Copy,
			Thread:       req.Thread,
			Expectation:  switchExpectation(req),
			Version:      req.Base,
			Attachment:   switchAttachment(req.Selection.Route),
			Obligation:   &req.Obligation,
			Owner:        req.Owner,
			ScopeHash:    scope.Hash,
		},
		Selection:   req.Selection,
		FrontEnd:    req.FrontEnd,
		ConflictRef: req.ConflictRef,
	}
}

// admitSwitchRequest checks the facts of a switch and writes its request.
//
// The request is the immutable top-level record of the operation. It
// carries no write authority: it pins the source anchor, the selected
// node and the scopes so that a retry finds the same key before a scan
// allocates a node.
func (w *Workspace) admitSwitchRequest(idx *index, req SwitchRequest, scope ScanScope) error {
	if err := checkSwitchFacts(idx, req, scope); err != nil {
		return err
	}
	ask := w.switchRequestAsk(req, scope)
	out := &SwitchRequestOut{AtUTCns: timeNow().UnixNano(), RequestID: string(req.Operation)}
	_, err := w.appendSwitchRecord(req.Operation, ask, out, nil)
	return err
}

// switchExpectation returns the expectation of the request, if it has one.
func switchExpectation(req SwitchRequest) Expectation {
	if req.Expect == nil {
		return Expectation{}
	}
	return *req.Expect
}

// switchAttachment names how the switch attaches the copy.
//
// The live head of a line and a fixed node that moves no line are the two
// attachments. A route that writes on the source line attaches the live
// head, and a route that binds a node attaches that node.
func switchAttachment(route string) string {
	switch route {
	case switchRouteHead, switchRouteAppendSource:
		return switchRouteHead
	default:
		return switchRouteHistory
	}
}

// checkSwitchFacts checks the facts of a switch against the projection.
//
// The registration, the copy, its generation, the thread and its
// expectation, the freeze of the thread, the duty and the selection all
// have to hold. A writer that is still running and a duty that is not
// finished both refuse the switch: a finished round is not the same
// thing as an idle copy.
func checkSwitchFacts(idx *index, req SwitchRequest, scope ScanScope) error {
	state, ok := idx.ext.copies[req.Copy.CopyID]
	if !ok {
		return fmt.Errorf("fileversion: the copy %q is not registered: %w", req.Copy.CopyID, ErrNotFound)
	}
	if state.Generation != req.Copy.Generation {
		return fmt.Errorf("fileversion: the copy %q is at generation %d: %w",
			req.Copy.CopyID, state.Generation, ErrGenerationChanged)
	}
	if state.Registration.RegistrationID != req.Copy.RegistrationID {
		return fmt.Errorf("fileversion: the copy %q belongs to another root: %w", req.Copy.CopyID, ErrRootChanged)
	}
	if state.Line != 0 && req.Base.LineID != state.Line {
		return fmt.Errorf("fileversion: the copy %q is on the line %v, not %v: %w",
			req.Copy.CopyID, state.Line, req.Base.LineID, ErrBindingConfirmationRequired)
	}
	if state.Node != 0 && req.Base.NodeID != state.Node {
		return fmt.Errorf("fileversion: the copy %q is bound to the node %v, not %v: %w",
			req.Copy.CopyID, state.Node, req.Base.NodeID, ErrBindingConfirmationRequired)
	}
	if req.Expect != nil {
		want := *req.Expect
		if want.CopyID != "" && want.CopyID != state.CopyID {
			return fmt.Errorf("fileversion: the expectation names the copy %q, not %q: %w",
				want.CopyID, state.CopyID, ErrInvalid)
		}
		if want.ExpectedGeneration != 0 && want.ExpectedGeneration != state.Generation {
			return fmt.Errorf("fileversion: the copy %q is at generation %d: %w",
				req.Copy.CopyID, state.Generation, ErrGenerationChanged)
		}
		if want.ExpectedLine != 0 && want.ExpectedLine != state.Line {
			return fmt.Errorf("fileversion: the copy %q is on the line %v: %w",
				req.Copy.CopyID, state.Line, ErrBindingConfirmationRequired)
		}
		if want.AnchorNode != 0 && ((state.Node != 0 && want.AnchorNode != state.Node) || want.AnchorNode != req.Base.NodeID) {
			return fmt.Errorf("fileversion: the copy %q shows the node %v, not %v: %w",
				req.Copy.CopyID, state.Node, want.AnchorNode, ErrBindingConfirmationRequired)
		}
	}
	// The freeze is keyed by the redirect ID, so a freeze that merely
	// reuses this thread's ID as its redirect key freezes another thread:
	// the thread of the request is compared, never the key.
	if switchThreadFrozen(idx, req.Thread) && !conflictFinishAdmitted(idx, req.Obligation, req.Owner, req.Thread, req.ConflictRef) {
		return fmt.Errorf("fileversion: the thread %q is frozen: %w", req.Thread.ThreadID, ErrPendingWork)
	}
	if req.Thread.ThreadID != "" {
		if recorded, ok := idx.ext.threads[threadKey(req.Thread)]; ok {
			if recorded.CopyID != "" && recorded.CopyID != state.CopyID {
				return fmt.Errorf("fileversion: the thread %q expects the copy %q, not %q: %w",
					req.Thread.ThreadID, recorded.CopyID, state.CopyID, ErrBindingConfirmationRequired)
			}
			if recorded.ExpectedGeneration != 0 && recorded.ExpectedGeneration != state.Generation {
				return fmt.Errorf("fileversion: the thread %q expects generation %d, copy is at %d: %w",
					req.Thread.ThreadID, recorded.ExpectedGeneration, state.Generation, ErrGenerationChanged)
			}
			if recorded.ExpectedLine != 0 && recorded.ExpectedLine != state.Line {
				return fmt.Errorf("fileversion: the thread %q expects the line %v, copy is on %v: %w",
					req.Thread.ThreadID, recorded.ExpectedLine, state.Line, ErrBindingConfirmationRequired)
			}
			if recorded.AnchorNode != 0 && state.Node != 0 && recorded.AnchorNode != state.Node {
				return fmt.Errorf("fileversion: the thread %q expects the node %v, copy shows %v: %w",
					req.Thread.ThreadID, recorded.AnchorNode, state.Node, ErrBindingConfirmationRequired)
			}
		}
	}
	duty, ok := idx.ext.obligations[string(req.Obligation)]
	if !ok {
		return fmt.Errorf("fileversion: the duty %q is not open: %w", req.Obligation, ErrNotFound)
	}
	if duty.Copy != req.Copy {
		return fmt.Errorf("fileversion: the duty %q belongs to copy %q at generation %d, not %q at generation %d: %w",
			req.Obligation, duty.Copy.CopyID, duty.Copy.Generation, req.Copy.CopyID, req.Copy.Generation, ErrInvalid)
	}
	if duty.Owner != req.Owner {
		return fmt.Errorf("fileversion: the duty %q belongs to the holder %q at the epoch %d: %w",
			req.Obligation, duty.Owner.HolderID, duty.Owner.ClaimEpoch, ErrInvalid)
	}
	// The save operation of the request is the save operation the duty
	// opened with: a request that names another save belongs to another
	// duty, whatever its obligation says.
	if duty.SaveOp != "" && duty.SaveOp != req.SaveOp {
		return fmt.Errorf("fileversion: the duty %q saves through %q, the request names %q: %w",
			req.Obligation, duty.SaveOp, req.SaveOp, ErrInvalid)
	}
	if dutyThread, ok := switchDutyThread(idx, duty); ok && req.Thread != dutyThread {
		return fmt.Errorf("fileversion: the duty %q belongs to the thread %q/%q, not %q/%q: %w",
			req.Obligation, dutyThread.StoreNamespace, dutyThread.ThreadID,
			req.Thread.StoreNamespace, req.Thread.ThreadID, ErrInvalid)
	}
	if duty.Version.LineID != 0 && req.Base.LineID != duty.Version.LineID {
		return fmt.Errorf("fileversion: the duty %q opened on the line %v, not %v: %w",
			req.Obligation, duty.Version.LineID, req.Base.LineID, ErrBindingConfirmationRequired)
	}
	if duty.Version.NodeID != 0 && req.Base.NodeID != duty.Version.NodeID {
		return fmt.Errorf("fileversion: the duty %q opened at the node %v, not %v: %w",
			req.Obligation, duty.Version.NodeID, req.Base.NodeID, ErrBindingConfirmationRequired)
	}
	if err := checkSwitchIdle(idx, req); err != nil {
		return err
	}
	if err := checkSwitchEarlierWork(idx, req); err != nil {
		return err
	}
	if err := checkSwitchWriters(idx, req); err != nil {
		return err
	}
	if err := checkSwitchConflict(idx, duty, req); err != nil {
		return err
	}
	return checkSwitchSelection(idx, req)
}

// switchDutyThread returns the durable thread recorded when a duty opened.
//
// An obligation_open record stores its thread on the folded obligation
// state; a boundary_open record keeps its optional thread on the opening
// record in the log.
func switchDutyThread(idx *index, duty *obligationState) (ThreadRef, bool) {
	if duty.Thread != (ThreadRef{}) {
		return duty.Thread, true
	}
	stored, ok := idx.receipts[receiptKey{duty.Op, "boundary_open"}]
	if !ok {
		return ThreadRef{}, false
	}
	var ask BoundaryOpenAsk
	if err := decodeCanonicalShape(stored.ask, &ask); err != nil || ask.Thread == nil {
		return ThreadRef{}, false
	}
	if *ask.Thread == (ThreadRef{}) {
		return ThreadRef{}, false
	}
	return *ask.Thread, true
}

// checkSwitchConflict checks the conflict a switch answers.
//
// The opening of the duty decides whether an ordinary switch may start: a
// recorded conflict closes the ordinary admission of the duty, decided or
// not and regardless of whether its ID is empty, and a request without a
// reference cannot opt out of that. A request that names a conflict must
// name the latest active conflict of its own duty after the run has
// exited, and that conflict must carry a decision that authorizes exactly
// the selection of the request: the decision was recorded by the owner and
// epoch that held the duty at that time, and it chose the whole-switch
// target on its line, by the one route its choice answers, with a matching
// selection digest. A conflict without a decision authorizes nothing, an
// older conflict cannot skip a newer one, and a decision that chose
// another target, another route or another selection authorizes nothing.
func checkSwitchConflict(idx *index, duty *obligationState, req SwitchRequest) error {
	if req.ConflictRef == nil {
		if _, conflict, ok := latestOpeningConflict(idx, req.Obligation); ok {
			return fmt.Errorf("fileversion: the opening of the duty %q has the conflict %q, "+
				"which the switch must name: %w", req.Obligation, conflict, ErrPendingWork)
		}
		return nil
	}
	ref, err := idx.resolveRef(*req.ConflictRef)
	if err != nil {
		return fmt.Errorf("fileversion: the conflict %q does not resolve: %w", req.ConflictRef.Op, err)
	}
	if ref.Kind != "head_conflict" {
		return fmt.Errorf("fileversion: the conflict reference is a %s record: %w", ref.Kind, ErrInvalid)
	}
	found, ok := idx.receipts[receiptKey{ref.Op, ref.Step}]
	if !ok {
		return fmt.Errorf("fileversion: the conflict %q is not in the log: %w", ref.Op, ErrNotFound)
	}
	var conflict HeadConflictAsk
	if err := decodeCanonicalShape(found.ask, &conflict); err != nil {
		return err
	}
	state, ok := idx.ext.conflicts[conflict.ConflictID]
	if !ok {
		return fmt.Errorf("fileversion: the conflict %q is not recorded: %w", conflict.ConflictID, ErrNotFound)
	}
	if state.Obligation != req.Obligation {
		return fmt.Errorf("fileversion: the conflict %q belongs to the duty %q, not %q: %w",
			conflict.ConflictID, state.Obligation, req.Obligation, ErrInvalid)
	}
	latestSeq, latestID, hasLatest := latestOpeningConflict(idx, req.Obligation)
	if !hasLatest {
		return fmt.Errorf("fileversion: the duty %q has no recorded opening conflict: %w",
			req.Obligation, ErrNotFound)
	}
	if ref.Seq != latestSeq {
		if latest, exists := idx.ext.conflicts[latestID]; !exists || latest.Decision == "" {
			return fmt.Errorf("fileversion: the conflict %q at seq %d cannot bypass newer pending conflict %q at seq %d: %w",
				conflict.ConflictID, ref.Seq, latestID, latestSeq, ErrPendingWork)
		}
		return fmt.Errorf("fileversion: the conflict %q at seq %d is superseded by conflict %q at seq %d: %w",
			conflict.ConflictID, ref.Seq, latestID, latestSeq, ErrApprovalStale)
	}
	if err := checkNoLiveChild(idx, recordInfo{Op: ref.Op, Step: ref.Step}, string(req.Operation)); err != nil {
		return err
	}
	if state.Decision == "" {
		return fmt.Errorf("fileversion: the conflict %q has no decision: %w", conflict.ConflictID, ErrPendingWork)
	}
	if !duty.Exited {
		return fmt.Errorf("fileversion: the duty %q has not exited before executing conflict %q: %w",
			req.Obligation, conflict.ConflictID, ErrPendingWork)
	}
	// The latest exit of the duty is the proof the switch executes under:
	// it records the copy the plan acts on, and a cancelled run is executed
	// only once its session settled, whichever entry plans the switch.
	if err := checkConflictDutyExits(idx, req.Obligation, req.Copy); err != nil {
		return err
	}
	decision, seq, ok := findConflictDecision(idx, conflict.ConflictID, state.Decision)
	if !ok {
		return fmt.Errorf("fileversion: the decision %q of the conflict is not in the log: %w",
			state.Decision, ErrNotFound)
	}
	if decision.Obligation != req.Obligation {
		return fmt.Errorf("fileversion: the decision %q belongs to the duty %q, not %q: %w",
			state.Decision, decision.Obligation, req.Obligation, ErrInvalid)
	}
	// The owner and epoch of the decision must match the owner that held
	// the duty when the decision was recorded. An epoch that did not hold
	// the seat at that time decides nothing for the one that holds it now.
	holder, ok := dutyOwnerAt(idx, req.Obligation, seq)
	if !ok || holder.HolderID == "" || holder.ClaimEpoch == 0 {
		return fmt.Errorf("fileversion: the duty %q names no holder before the decision %q: %w",
			req.Obligation, state.Decision, ErrInvalid)
	}
	if decision.Extension.Holder != holder {
		return fmt.Errorf("fileversion: the decision %q was recorded by %q at the epoch %d, "+
			"which did not hold the duty %q then: %w",
			state.Decision, decision.Extension.Holder.HolderID, decision.Extension.Holder.ClaimEpoch,
			req.Obligation, ErrInvalid)
	}
	switch decision.Choice {
	case "adoptObserved", "returnOriginal":
	case "newDirectory":
		// A new directory answers a branch: a whole selection on a new
		// line with a destination and the thread of the new copy. A
		// switch without them answers nothing of that decision.
		if !req.Branch || req.Selection.Route != switchRouteNewLine || req.Selection.Destination == "" || req.Selection.NewT == nil {
			return fmt.Errorf("fileversion: the decision %q chose a new directory, which answers a branch and not a %q switch: %w",
				state.Decision, req.Selection.Route, ErrInvalid)
		}
	default:
		return fmt.Errorf("fileversion: the decision %q chose %q, which no switch answers: %w",
			state.Decision, decision.Choice, ErrInvalid)
	}
	if req.Selection.Action != switchActionWhole {
		return fmt.Errorf("fileversion: the decision %q answers a whole switch and not a %q one: %w",
			state.Decision, req.Selection.Action, ErrInvalid)
	}
	if decision.TargetV != req.Selection.TargetV {
		return fmt.Errorf("fileversion: the decision %q chose the line %v at the node %v, "+
			"the switch names the line %v at the node %v: %w",
			state.Decision, decision.TargetV.LineID, decision.TargetV.NodeID,
			req.Selection.TargetV.LineID, req.Selection.TargetV.NodeID, ErrBindingConfirmationRequired)
	}
	route := switchConflictRoute(decision.Choice)
	if req.Selection.Route == switchRouteNewLine &&
		(decision.Choice == "returnOriginal" || decision.Choice == "newDirectory") {
		// A new line is a route only the selection the decision digested
		// names: a return on a new line, or the branch of a new directory.
		route = switchRouteNewLine
	}
	if route != req.Selection.Route {
		return fmt.Errorf("fileversion: the decision %q chose %q, which answers a %q switch and not a %q one: %w",
			state.Decision, decision.Choice, route, req.Selection.Route, ErrInvalid)
	}
	digest, err := switchSelectionDigest(req.Selection)
	if err != nil {
		return err
	}
	if decision.Extension.SelectionDigest != digest {
		return fmt.Errorf("fileversion: the decision %q chose the selection %q, the switch names %q: %w",
			state.Decision, decision.Extension.SelectionDigest, digest, ErrApprovalStale)
	}
	return nil
}

// latestOpeningConflict returns the latest head_conflict record recorded
// for a duty: its log sequence number, its conflict ID (which may be
// empty) and whether any such conflict exists.
//
// A head conflict closes the ordinary admission of its duty even when its
// conflict ID is empty, and when several conflicts exist on one duty only
// the latest conflict is active. The log holds the exact sequence order.
func latestOpeningConflict(idx *index, duty ObligationID) (uint64, string, bool) {
	var seq uint64
	var id string
	found := false
	for _, stored := range idx.receipts {
		if stored.kind != "head_conflict" {
			continue
		}
		var ask HeadConflictAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			continue
		}
		if ask.Obligation != duty {
			continue
		}
		if !found || stored.seq > seq {
			seq, id, found = stored.seq, ask.ConflictID, true
		}
	}
	return seq, id, found
}

// switchConflictRoute returns the one route a conflict choice answers.
//
// Adopting the observed head attaches the copy to the live head of the
// line, and returning to the original inspects that fixed node and moves
// no line. A decision between two heads answers no new line.
func switchConflictRoute(choice string) string {
	switch choice {
	case "adoptObserved":
		return switchRouteHead
	case "returnOriginal":
		return switchRouteHistory
	default:
		return ""
	}
}

// findConflictDecision returns the latest recorded decision matching a
// conflict and decision ID, together with its log sequence number.
//
// The projection keeps the decision ID of the conflict and not its record,
// so the log is scanned deterministically for the latest matching record.
func findConflictDecision(idx *index, conflictID, decisionID string) (ConflictDecisionAsk, uint64, bool) {
	var found ConflictDecisionAsk
	var seq uint64
	ok := false
	for _, stored := range idx.receipts {
		if stored.kind != "conflict_decision" {
			continue
		}
		var ask ConflictDecisionAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			continue
		}
		if ask.ConflictID != conflictID || ask.DecisionID != decisionID {
			continue
		}
		if ok && stored.seq < seq {
			continue
		}
		found, seq, ok = ask, stored.seq, true
	}
	return found, seq, ok
}

// dutyOwnerAt returns the owner that held the duty at a position of the
// log, the record at that position excluded.
//
// The log is the truth about who held the seat: the record that opened the
// duty names its first owner, and every claim hands the duty to the next
// epoch. The owner at a position is the one the last of those records
// before it names.
func dutyOwnerAt(idx *index, duty ObligationID, before uint64) (Owner, bool) {
	var owner Owner
	var at uint64
	found := false
	for _, stored := range idx.receipts {
		if stored.seq >= before {
			continue
		}
		obligation, named, ok := dutyOwnerRecord(stored)
		if !ok || obligation != duty || (found && stored.seq < at) {
			continue
		}
		owner, at, found = named, stored.seq, true
	}
	return owner, found
}

// dutyOwnerRecord returns the duty an owner record names and the owner
// the duty holds from that record on. A record of another kind, or one
// that does not decode, answers false.
func dutyOwnerRecord(stored receipt) (ObligationID, Owner, bool) {
	switch stored.kind {
	case "obligation_open":
		var ask ObligationOpenAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			return "", Owner{}, false
		}
		return ask.Obligation, ask.Owner, true
	case "boundary_open":
		var ask BoundaryOpenAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			return "", Owner{}, false
		}
		return ask.Obligation, ask.Owner, true
	case "obligation_claim":
		var ask ObligationClaimAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			return "", Owner{}, false
		}
		return ask.Obligation, ask.NewOwner, true
	default:
		return "", Owner{}, false
	}
}

// checkSwitchIdle refuses a switch while another duty of the copy is open.
//
// A round that sent its Done is not finished: its end save and its
// cleanup still run. An ordinary switch needs the idle admission, so an
// open duty of the copy refuses it.
func checkSwitchIdle(idx *index, req SwitchRequest) error {
	if req.FrontEnd == "ui" && req.ConflictRef == nil {
		if own, ok := idx.ext.obligations[string(req.Obligation)]; ok && own.Established && !own.Exited {
			return fmt.Errorf("fileversion: the duty %q of the copy %q has not exited: %w",
				req.Obligation, req.Copy.CopyID, ErrBusy)
		}
	}
	for id, duty := range idx.ext.obligations {
		if id == string(req.Obligation) || duty.Copy.CopyID != req.Copy.CopyID {
			continue
		}
		if !duty.Finished {
			return fmt.Errorf("fileversion: the duty %q of the copy %q is not finished: %w",
				id, req.Copy.CopyID, ErrBusy)
		}
	}
	return nil
}

// switchThreadFrozen reports whether a frozen redirect of the projection
// names the thread. The redirect record keys its freeze by the redirect
// ID, so every redirect is compared by the thread it froze.
func switchThreadFrozen(idx *index, thread ThreadRef) bool {
	return redirectThreadFrozen(idx, thread)
}

// checkSwitchEarlierWork refuses a second ordinary switch over a copy
// whose earlier work is still open: an export save whose intent stands
// without a start, a restore write whose intent stands without a receipt
// and a resident program with dirt the save lane did not reach.
func checkSwitchEarlierWork(idx *index, req SwitchRequest) error {
	// A pending preparation of another switch on this copy holds the copy
	// until its commit or its cancel: a second request on the same copy
	// waits for it, whatever its own duty says.
	for key, holder := range idx.ext.holders {
		if holder.Kind != "restore_prepared" {
			continue
		}
		if owner, own := idx.preparedOwner(key.Op); own && owner == string(req.Operation) {
			continue
		}
		if switchPreparedCopy(idx, key.Op) == req.Copy.CopyID {
			return fmt.Errorf("fileversion: the switch %q of the copy %q is prepared and not committed: %w",
				key.Op, req.Copy.CopyID, ErrPendingWork)
		}
	}
	for key, holder := range idx.ext.holders {
		switch holder.Kind {
		case "save_intent":
			ask, ok := idx.saveIntentAsk(key.Op)
			if !ok || ask.Copy.CopyID != req.Copy.CopyID {
				continue
			}
			// A retired attempt is over: its intent stays in the log as the
			// record of what was abandoned, and it holds nothing.
			if _, retired := idx.ext.retired[ask.Credential.CredentialID]; retired {
				continue
			}
			if _, started := idx.receipts[receiptKey{string(ask.AttemptOp), "program_start"}]; !started {
				return fmt.Errorf("fileversion: the export save %q of the copy %q was intended and never started: %w",
					ask.SaveOp, req.Copy.CopyID, ErrPendingWork)
			}
		case "write_intent":
			if owner, own := switchIntentRequest(idx, key.Op); own && owner == string(req.Operation) {
				continue
			}
			if switchIntentCopy(idx, key.Op) == req.Copy.CopyID {
				return fmt.Errorf("fileversion: the restore %q of the copy %q left a write without a receipt: %w",
					holder.Op, req.Copy.CopyID, ErrRecoveryRequired)
			}
		}
	}
	for _, program := range idx.ext.programs {
		if program.Copy.CopyID != req.Copy.CopyID {
			continue
		}
		if program.High != program.SavedThrough || len(program.Outstanding) > 0 || len(program.Abandoned) > 0 {
			return fmt.Errorf("fileversion: the program %q of the copy %q holds unsaved changes (version %d saved through %d): %w",
				program.InstanceID, req.Copy.CopyID, program.High, program.SavedThrough, ErrStopPending)
		}
	}
	return nil
}

// switchPreparedCopy returns the copy a pending preparation belongs to,
// through the restore_prepared record of its operation.
func switchPreparedCopy(idx *index, holderOp string) string {
	stored, ok := idx.receipts[receiptKey{holderOp, "restore_prepared"}]
	if !ok {
		return ""
	}
	var ask RestorePreparedAsk
	if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
		return ""
	}
	return ask.SourceC.CopyID
}

// switchIntentRequest returns the request of the switch whose preparation
// owns a write intent.
func switchIntentRequest(idx *index, holderOp string) (string, bool) {
	stored, ok := idx.receipts[receiptKey{holderOp, "write_intent"}]
	if !ok {
		return "", false
	}
	var ask WriteIntentAsk
	if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
		return "", false
	}
	return idx.preparedOwner(string(ask.OwnerOp))
}

// switchIntentCopy returns the copy a write intent of a restore belongs
// to, through the operation of the intent. A write intent of a restore is
// owned by the preparation of a switch, whose source names the request.
func switchIntentCopy(idx *index, holderOp string) string {
	requestOp, ok := switchIntentRequest(idx, holderOp)
	if !ok {
		return ""
	}
	request, ok := idx.receipts[receiptKey{requestOp, "switch_request"}]
	if !ok {
		return ""
	}
	var switchAsk SwitchRequestAsk
	if err := decodeCanonicalShape(request.ask, &switchAsk); err != nil {
		return ""
	}
	return switchAsk.Base.Copy.CopyID
}

// checkSwitchWriters refuses a switch while a writer of the copy runs.
//
// A writer that still holds a credential of the program may change the
// tree under the scan. The switch waits for it: the source save has to
// see a tree that nobody else writes.
func checkSwitchWriters(idx *index, req SwitchRequest) error {
	for _, program := range idx.ext.programs {
		if program.Copy.CopyID != req.Copy.CopyID {
			continue
		}
		if credential, pending := idx.pendingProgramWriter(program.InstanceID); pending {
			return fmt.Errorf("fileversion: the program %q still holds the credential %q: %w",
				program.InstanceID, credential, ErrStopPending)
		}
	}
	return nil
}

// checkSwitchSelectionShape validates the shape of a selection before any
// record is written: the action, the route, the path of a single file or a
// directory and the requested line name. The projection is not read
// here; checkSwitchSelection does that under the project lock.
func checkSwitchSelectionShape(selection Selection) error {
	switch selection.Action {
	case switchActionWhole:
	case switchActionSingleFile:
		if err := validChangePath(selection.Path); err != nil {
			return fmt.Errorf("fileversion: the single file names an unusable path: %w", ErrInvalid)
		}
	case switchActionDirectory:
		if err := validChangePath(selection.Path); err != nil {
			return fmt.Errorf("fileversion: the directory names an unusable path: %w", ErrInvalid)
		}
	default:
		return fmt.Errorf("fileversion: unknown selection action %q: %w", selection.Action, ErrInvalid)
	}
	switch selection.Route {
	case switchRouteHead, switchRouteHistory, switchRouteNewLine, switchRouteAppendSource:
	default:
		return fmt.Errorf("fileversion: unknown route %q: %w", selection.Route, ErrInvalid)
	}
	if selection.Route == switchRouteNewLine && !validLineName(selection.NewLineName) {
		return fmt.Errorf("fileversion: the new line names an unusable name %q: %w", selection.NewLineName, ErrInvalid)
	}
	return nil
}

// checkSwitchSelection checks the selection of a switch.
//
// The action and the route have to be legal and they have to fit each
// other: a single file is appended to the source, a directory gets a new
// line and a whole tree may attach to the head, inspect a fixed node or
// get a new line. A whole switch never advances an existing head, so the
// head route needs the selected node to be the head.
//
// The requested line name must be free among the live names and the names
// the other requests reserved.
func checkSwitchSelection(idx *index, req SwitchRequest) error {
	selection := req.Selection
	switch selection.Action {
	case switchActionWhole:
		switch selection.Route {
		case switchRouteHead, switchRouteHistory, switchRouteNewLine:
		default:
			return fmt.Errorf("fileversion: the route %q does not fit a whole switch: %w",
				selection.Route, ErrInvalid)
		}
	case switchActionSingleFile:
		if selection.Route != switchRouteAppendSource {
			return fmt.Errorf("fileversion: the route %q does not fit a single file: %w",
				selection.Route, ErrInvalid)
		}
		if selection.Path == "" {
			return fmt.Errorf("fileversion: the single file names no path: %w", ErrInvalid)
		}
	case switchActionDirectory:
		if selection.Route != switchRouteNewLine {
			return fmt.Errorf("fileversion: the route %q does not fit a directory: %w",
				selection.Route, ErrInvalid)
		}
	default:
		return fmt.Errorf("fileversion: unknown selection action %q: %w", selection.Action, ErrInvalid)
	}
	if selection.TargetV.NodeID == 0 {
		return fmt.Errorf("fileversion: the selection names no node: %w", ErrInvalid)
	}
	if !idx.alive(selection.TargetV.NodeID) {
		return fmt.Errorf("fileversion: the node %v is not alive: %w", selection.TargetV.NodeID, ErrNotFound)
	}
	if selection.Route == switchRouteHead {
		line, ok := idx.lines[selection.TargetV.LineID]
		if !ok {
			return fmt.Errorf("fileversion: the line %v does not exist: %w", selection.TargetV.LineID, ErrNotFound)
		}
		if line.Head != selection.TargetV.NodeID {
			return fmt.Errorf("fileversion: the node %v is not the head of the line %v: %w",
				selection.TargetV.NodeID, selection.TargetV.LineID, ErrLineAdvanced)
		}
	}
	if selection.Route == switchRouteNewLine {
		if selection.NewLineName == "" {
			return fmt.Errorf("fileversion: the new line has no name: %w", ErrInvalid)
		}
		if !validLineName(selection.NewLineName) {
			return fmt.Errorf("fileversion: the line name %q is not usable: %w", selection.NewLineName, ErrInvalid)
		}
		if taken, where := switchLineNameTaken(idx, selection.NewLineName); taken {
			return fmt.Errorf("fileversion: the line name %q is taken by %s: %w",
				selection.NewLineName, where, ErrLineNameTaken)
		}
	}
	return nil
}

// switchLineNameTaken reports whether a line name is already in use.
//
// A live line holds its name, and a request that reserved one holds it
// until the operation ends.
func switchLineNameTaken(idx *index, name string) (bool, string) {
	if line, ok := idx.names[name]; ok {
		return true, fmt.Sprintf("the line %v", line)
	}
	for requestID := range idx.ext.switches {
		stored, ok := idx.receipts[receiptKey{requestID, "switch_request"}]
		if !ok {
			continue
		}
		// A cancelled request claims nothing: the name it asked for is
		// free for the operation that supersedes it.
		if operationCancelled(idx, OperationID(requestID)) {
			continue
		}
		var ask SwitchRequestAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			continue
		}
		if ask.Selection.NewLineName == name {
			return true, fmt.Sprintf("the request %s", requestID)
		}
	}
	return false, ""
}

// saveSwitchSource saves the source of a switch and returns its plan.
//
// The source is scanned under the bounded window of the capture contract:
// at most three complete attempts share one deadline. The dirty resident
// state is saved through the save lane before the scan, so the tree the
// scan reads is the tree the program left behind.
//
// The save commits the node of the source and the boundary save of that
// node. A source that did not change reuses the node of the head and
// moves no line. A held route keeps the saved node on a private line, so
// the shared head of the source stays where it was.
func (w *Workspace) saveSwitchSource(ctx context.Context, req SwitchRequest, scope ScanScope) (SwitchPlan, error) {
	scan, err := w.FullScan(ctx, req.Seat, ScanRequest{
		Occasion: ScanPreSwitch,
		Rules:    req.Rules,
		Never:    req.Never,
		Program:  req.Program,
		Base:     req.Base,
	})
	if err != nil {
		return SwitchPlan{}, fmt.Errorf("fileversion: scan the source of the switch: %w", err)
	}
	handEdits := switchHandEdits(scan)
	route := switchSaveSourceHead
	if req.ConflictRef != nil || req.Selection.Route == switchRouteHistory {
		route = switchSaveHeld
	}
	// A switch that answers a start conflict saves the opening the copy
	// showed when the conflict was recorded, with the edits made since: the
	// scan compared the tree with that opening. The competing head is only
	// the confirmed destination of the switch, never part of the source.
	source, tree, err := w.commitSwitchSource(ctx, req, scan, route)
	if err != nil {
		return SwitchPlan{}, err
	}
	return SwitchPlan{
		Operation:  req.Operation,
		RequestID:  string(req.Operation),
		Copy:       req.Copy,
		Thread:     req.Thread,
		Owner:      req.Owner,
		Obligation: req.Obligation,
		Source:     source,
		SourceTree: tree,
		SourceV:    VersionRef{LineID: req.Base.LineID, NodeID: source},
		Head:       req.Base.NodeID,
		Route:      route,
		Reused:     source == req.Base.NodeID,
		Window:     scan.Window,
		Attempts:   scan.Attempts,
		HandEdits:  handEdits,
		Target:     req.Selection.TargetV,
		Selection:  req.Selection,
		Scope:      scope,
		ScopeHash:  scope.Hash,
		Generation: req.Copy.Generation,
		SaveOp:     req.SaveOp,
	}, nil
}

// switchHandEdits lists the paths the scan found changed.
func switchHandEdits(scan ScanResult) []string {
	edits := make([]string, 0, len(scan.Added)+len(scan.Modified)+len(scan.Removed))
	edits = append(edits, scan.Added...)
	edits = append(edits, scan.Modified...)
	edits = append(edits, scan.Removed...)
	slices.Sort(edits)
	return edits
}

// commitSwitchSource commits the node of the source and the boundary save
// of the switch.
//
// The node is a child of the head the scan compared with. A head that
// moved under the scan is not advanced by this save: the observation
// stays and the caller has to resolve the conflict explicitly.
func (w *Workspace) commitSwitchSource(ctx context.Context, req SwitchRequest, scan ScanResult, route string) (NodeID, string, error) {
	changes, err := w.switchSourceChanges(scan)
	if err != nil {
		return 0, "", err
	}
	source := req.Base.NodeID
	if len(changes) > 0 {
		node, err := w.commitSwitchNode(ctx, req, changes, route)
		if err != nil {
			return 0, "", err
		}
		source = node
	} else if req.ConflictRef == nil {
		// A source that did not change reuses the node of the head. The
		// head is compared again right here: a head that moved under the
		// scan is never reused as if it were still the head. A switch that
		// answers a start conflict reuses the node the conflict retained,
		// and the competing head is not its base.
		if err := w.revalidateSwitchHead(ctx, req); err != nil {
			return 0, "", err
		}
	}
	root, err := w.nodeRoot(ctx, source)
	if err != nil {
		return 0, "", fmt.Errorf("fileversion: read the tree of the saved source: %w", err)
	}
	tree := root.String()
	if err := w.commitBoundarySaved(ctx, req, scan, source, tree, route); err != nil {
		return 0, "", err
	}
	return source, tree, nil
}

// switchSourceChanges builds the changes of the source save.
//
// Every changed path of the scan becomes one change: the bytes come from
// the managed tree and the hash the scan read is the hash the commit
// verifies. A path the tree no longer holds becomes a deletion.
func (w *Workspace) switchSourceChanges(scan ScanResult) ([]Change, error) {
	changes := make([]Change, 0, len(scan.Added)+len(scan.Modified)+len(scan.Removed))
	for _, path := range slices.Concat(scan.Added, scan.Modified) {
		file, ok := scan.Files[path]
		if !ok {
			return nil, fmt.Errorf("fileversion: the scan found no file for %q: %w", path, ErrInvalid)
		}
		changes = append(changes, Change{
			Path: path,
			Src:  Source{Path: filepath.Join(w.path, path)},
			Hash: file.Hash,
			Mode: file.Mode,
		})
	}
	for _, path := range scan.Removed {
		changes = append(changes, Change{Path: path, Delete: true})
	}
	return changes, nil
}

// commitSwitchNode commits the node of the source.
//
// The source head route advances the source line to the saved node: the
// save is an ordinary save of the source. The held route commits the
// node on a private line, so the shared head of the source stays where it
// was. A held route moves no shared head, so it compares none.
func (w *Workspace) commitSwitchNode(ctx context.Context, req SwitchRequest, changes []Change, route string) (NodeID, error) {
	// The seat is revalidated before the source node is committed: a
	// handoff during the scan stops the save before any node or record
	// lands, so nothing of the source moves.
	if err := req.Seat.checkLive(req.Seat, req.Copy.CopyID); err != nil {
		return 0, err
	}
	request := NodeRequest{Line: req.Base.LineID, Parent: req.Base.NodeID, Changes: changes}
	if route == switchSaveHeld {
		request = NodeRequest{NewLine: switchPrivateLineName(req.Operation), Parent: req.Base.NodeID, Changes: changes}
	} else {
		head, err := w.LineHead(ctx, req.Base.LineID)
		if err != nil {
			return 0, err
		}
		if head != req.Base.NodeID {
			return 0, fmt.Errorf("fileversion: the head %v of the line %v moved to %v: %w",
				req.Base.NodeID, req.Base.LineID, head, ErrLineAdvanced)
		}
	}
	result, err := w.store.CommitNode(ctx, string(req.Operation)+":source", request)
	if err != nil {
		// The head may have moved between the check and the commit.
		if moved, headErr := w.LineHead(ctx, req.Base.LineID); headErr == nil && moved != req.Base.NodeID {
			return 0, fmt.Errorf("fileversion: the head %v of the line %v moved to %v: %w",
				req.Base.NodeID, req.Base.LineID, moved, ErrLineAdvanced)
		}
		return 0, fmt.Errorf("fileversion: save the source of the switch: %w", err)
	}
	return result.ID, nil
}

// revalidateSwitchHead compares the live head of the source line with the
// head the request named. A source save that reuses the node of the head
// runs it: a head that moved under the scan is not reused as the source.
func (w *Workspace) revalidateSwitchHead(ctx context.Context, req SwitchRequest) error {
	head, err := w.LineHead(ctx, req.Base.LineID)
	if err != nil {
		return err
	}
	if head != req.Base.NodeID {
		return fmt.Errorf("fileversion: the head %v of the line %v moved to %v: %w",
			req.Base.NodeID, req.Base.LineID, head, ErrLineAdvanced)
	}
	return nil
}

// switchPrivateLineName names the private line of a held source save.
func switchPrivateLineName(op OperationID) string {
	name := "held-" + strings.ReplaceAll(string(op), ":", "-")
	if len(name) > 64 {
		name = name[:64]
	}
	return name
}

// commitBoundarySaved commits the boundary save of the source.
//
// The record names the request it belongs to, the head it compared with,
// the windows of the scan and the image of the saved node. The route
// tells the reader whether the shared head moved.
func (w *Workspace) commitBoundarySaved(ctx context.Context, req SwitchRequest, scan ScanResult,
	source NodeID, tree, route string) error {
	baseTree, err := w.nodeRoot(ctx, req.Base.NodeID)
	if err != nil {
		return fmt.Errorf("fileversion: read the tree of the base of the switch: %w", err)
	}
	observation := Observation{
		BaseTree: baseTree.String(), ResultTree: tree,
		ClassificationTree: tree, Window: scan.Window,
	}
	image := NodeImage{Kind: "existing", NodeID: source, Tree: tree}
	requestRef, err := w.switchRequestRef(ctx, req.Operation)
	if err != nil {
		return err
	}
	ask := &BoundarySavedAsk{
		Project:        w.project,
		Obligation:     req.Obligation,
		Owner:          req.Owner,
		Copy:           req.Copy,
		SaveOp:         req.SaveOp,
		SourceV:        req.Base,
		EndObservation: observation,
		Route:          route,
		Image:          &image,
		Window:         scan.Window,
		Observation:    &observation,
		RequestRef:     &requestRef,
		ExpectedHead:   req.Base.NodeID,
		ScanWindows:    scan.Attempts,
	}
	out := &BoundarySavedOut{
		AtUTCns: timeNow().UnixNano(),
		Node:    source,
		Line:    req.Base.LineID,
	}
	return w.withProject(ctx, func(idx *index) error {
		// The seat is revalidated under the lock, right before the source
		// save lands: a handoff during the source scan stops the save with
		// nothing committed for the source.
		if err := req.Seat.checkLive(req.Seat, req.Copy.CopyID); err != nil {
			return err
		}
		_, err := w.appendSwitchRecord(OperationID(string(req.Operation)+":source"), ask, out, nil)
		return err
	})
}

// switchRequestRef returns the reference of the request record of an
// operation.
func (w *Workspace) switchRequestRef(ctx context.Context, op OperationID) (RecordRef, error) {
	var ref RecordRef
	err := w.store.withReadIndex(ctx, func(idx *index) error {
		info, ok := idx.ext.records[recordKey(string(op), "switch_request")]
		if !ok {
			return fmt.Errorf("fileversion: the operation %q has no request: %w", op, ErrNotFound)
		}
		ref = RecordRef{Seq: info.Seq, Op: string(op), Step: "switch_request"}
		return nil
	})
	return ref, err
}

// lookupSwitchPlan returns the plan of a switch that was already planned.
//
// The request record and the boundary save of the source hold everything
// the plan names. A request whose save did not finish returns no plan:
// the caller continues that save.
//
// The hand edits and the rows of a plan that is found again are read
// outside the read lock of the records: the manifest of a version is read
// under the project lock, and the rows are read from the live tree.
func (w *Workspace) lookupSwitchPlan(ctx context.Context, req SwitchRequest, scope ScanScope) (*SwitchPlan, error) {
	wantAsk, err := encodeCanonical(w.switchRequestAsk(req, scope))
	if err != nil {
		return nil, fmt.Errorf("fileversion: encode the switch request: %w", err)
	}
	op := req.Operation
	var plan *SwitchPlan
	err = w.store.withReadIndex(ctx, func(idx *index) error {
		info, ok := idx.ext.records[recordKey(string(op), "switch_request")]
		if !ok {
			return nil
		}
		stored, ok := idx.receipts[receiptKey{string(op), "switch_request"}]
		if !ok {
			return nil
		}
		if !bytes.Equal(stored.ask, wantAsk) {
			return fmt.Errorf("fileversion: the switch operation %q was already planned for another request: %w",
				op, ErrOperationMismatch)
		}
		// A cancelled request answers no retry: the operation is over.
		if stage, live := idx.ext.switches[string(op)]; live && stage.Stage == "cancelled" {
			return fmt.Errorf("fileversion: the request of %q was cancelled: %w", op, ErrBranchCancelled)
		}
		var ask SwitchRequestAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			return err
		}
		_, savedReceipt, ok := idx.savedSourceOf(string(op))
		if !ok {
			return nil
		}
		var savedAsk BoundarySavedAsk
		if err := decodeCanonicalShape(savedReceipt.ask, &savedAsk); err != nil {
			return err
		}
		var savedOut BoundarySavedOut
		if err := decodeCanonicalShape(savedReceipt.out, &savedOut); err != nil {
			return err
		}
		plan = &SwitchPlan{
			Operation:  op,
			RequestID:  string(op),
			RequestRef: RecordRef{Seq: info.Seq, Op: string(op), Step: "switch_request"},
			Copy:       ask.Base.Copy,
			Thread:     ask.Base.Thread,
			Owner:      ask.Base.Owner,
			Obligation: savedAsk.Obligation,
			Source:     savedOut.Node,
			SourceTree: savedAsk.Image.Tree,
			SourceV:    VersionRef{LineID: savedOut.Line, NodeID: savedOut.Node},
			Head:       savedAsk.ExpectedHead,
			Route:      savedAsk.Route,
			Reused:     savedOut.Node == savedAsk.ExpectedHead,
			Window:     savedAsk.Window,
			Attempts:   savedAsk.ScanWindows,
			Target:     ask.Selection.TargetV,
			Selection:  ask.Selection,
			Scope:      scope,
			ScopeHash:  ask.Base.ScopeHash,
			Generation: ask.Base.Copy.Generation,
			SaveOp:     savedAsk.SaveOp,
		}
		// The sealed rows of the plan are the preview part the plan
		// committed. A plan whose preview did not finish answers an error:
		// the operation is recovered by hand, never rebuilt from a site
		// that may have changed since.
		preview, ok := idx.receipts[receiptKey{string(switchPreviewOp(op)), "plan_part"}]
		if !ok {
			return fmt.Errorf("fileversion: the switch %q was saved but its preview did not finish: %w",
				op, ErrRecoveryRequired)
		}
		var part PlanPartAsk
		if err := decodeCanonicalShape(preview.ask, &part); err != nil {
			return err
		}
		seal, err := SealPlanRows(string(switchPlanOp(op)), part.Rows)
		if err != nil {
			return err
		}
		plan.Rows = part.Rows
		plan.Seal = seal
		// The hand edits of a retried plan are the paths its recorded rows
		// name: the preview part is the plan the approval saw.
		edits := make([]string, 0, len(part.Rows))
		for _, row := range part.Rows {
			edits = append(edits, row.Path)
		}
		slices.Sort(edits)
		plan.HandEdits = edits
		return nil
	})
	if err != nil || plan == nil {
		return nil, err
	}
	// The plan of a retry is the plan that was committed: the rows and the
	// hand edits it names are the ones the approval saw, so they are not
	// read again from a site that may have changed since. The application
	// compares the site with those rows before it writes.
	return plan, nil
}

// switchManifestDiff lists the paths the saved source changed.
//
// The manifests of the head and of the saved node hold the difference:
// the paths the save added, changed or removed.
func (w *Workspace) switchManifestDiff(ctx context.Context, base, saved NodeID) ([]string, error) {
	if base == saved {
		return nil, nil
	}
	baseEntries, err := w.store.Manifest(ctx, base)
	if err != nil {
		return nil, err
	}
	savedEntries, err := w.store.Manifest(ctx, saved)
	if err != nil {
		return nil, err
	}
	baseSet := map[string]Entry{}
	for _, entry := range baseEntries {
		baseSet[entry.Path] = entry.Entry
	}
	savedSet := map[string]Entry{}
	for _, entry := range savedEntries {
		savedSet[entry.Path] = entry.Entry
	}
	var diff []string
	for path, entry := range savedSet {
		old, ok := baseSet[path]
		if !ok || old.Hash != entry.Hash || old.Mode != entry.Mode {
			diff = append(diff, path)
		}
	}
	for path := range baseSet {
		if _, ok := savedSet[path]; !ok {
			diff = append(diff, path)
		}
	}
	slices.Sort(diff)
	return diff, nil
}

// appendSwitchRecord appends one switch-lane record under the project
// lock the caller holds.
//
// The append path is the one every lane that publishes objects with its
// record uses, so the objects a switch record roots become durable with
// the frame that names them.
func (w *Workspace) appendSwitchRecord(op OperationID, ask RecordAsk, out RecordOut,
	staged map[Hash]stagedObject) (RecordOut, error) {
	return w.appendProgramRecord(op, ask, out, staged)
}

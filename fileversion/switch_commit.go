package fileversion

// The commit of a switch.
//
// The application of a switch leaves the managed tree holding the target
// and the copy bound to the saved source. The commit is the one frame that
// lands everything the switch changes about the copy: the effect on the
// lines, the result node, the binding of the copy and the expectation of
// the thread that asked, the generation, the duty of the copy, the
// credentials of the old generation, the completion of the conflict
// decision the switch answered, the evidence of the resident load and the
// notice the owner of a UI switch receives. A reader of the log sees the
// copy before the frame or after it, never half of a switch.
//
// The route of the selection is compared again under the project lock. A
// head route needs the selected node to still be the head of its line; a
// history route binds that fixed node and moves no line; a new-line route
// installs the reserved line at the selected node; a source route advances
// the source line from the saved source to the private candidate. A head
// that moved refuses the commit and leaves the plan and both of its ends
// where they are.
//
// A deliberate whole restore grows the generation exactly once, even when
// no file changed. A target the copy already shows is adopted: the actor's
// expectation moves to the binding the copy is at through the ordinary
// bind, with no materialization and no growth.
//
// Only the commit of a UI switch queues a notice. The notice is stored in
// the same frame as the binding, as an exact bounded text with its
// idempotency key and the facts it was rendered from. A model switch
// renders the same facts for its tool result and stores nothing.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"time"
)

// The effects a switch commit has on the lines. Exactly one of them is
// applied.
const (
	// switchLineUnchanged moves no line: a history route.
	switchLineUnchanged = "unchanged"
	// switchLineRequireHead requires the selected node to be the head of
	// its line and moves nothing: a head route.
	switchLineRequireHead = "requireHead"
	// switchLineCreate installs the reserved line at the selected node.
	switchLineCreate = "newReservedLine"
	// switchLineAdvance moves the head of a line from the expected node
	// to the new one: the single-file route.
	switchLineAdvance = "compareAdvance"
)

// The attachments a copy may have to its line.
const (
	// switchAttachHead is a copy bound to the head of its line.
	switchAttachHead = "lineHead"
	// switchAttachHistory is a copy bound to a fixed node of its line.
	switchAttachHistory = "history"
)

// The principals whose switch a commit lands. Only the UI principal queues
// a notice; only the model principal carries a direct request.
const (
	switchPrincipalUI       = "ui"
	switchPrincipalModel    = "model"
	switchPrincipalConflict = "conflict"
	switchPrincipalRecovery = "recovery"
)

const (
	// switchNoticeTemplate is the version of the notice template this
	// build renders.
	switchNoticeTemplate uint64 = 1
	// maxSwitchNoticeBytes is the largest rendered notice, in UTF-8
	// bytes. The text holds no name of the user.
	maxSwitchNoticeBytes = 187
	// noticeCodeMax is the largest value six digits of the short
	// alphabet carry.
	noticeCodeMax = 36*36*36*36*36*36 - 1
)

// switchCommitOp names the operation of the commit record of a switch.
func switchCommitOp(op OperationID) OperationID { return op + ":commit" }

// SwitchCommitRequest is the request to commit an applied switch.
type SwitchCommitRequest struct {
	// Seat is the seat the switch runs under.
	Seat *Seat

	// Plan is the plan the switch was prepared from.
	Plan SwitchPlan

	// Apply is what the application of the plan produced: the preparation
	// it committed and the rows it ran.
	Apply SwitchApplyOutcome

	// Consent is the approval the application ran under. Its principal
	// decides whether the commit queues a notice and whether it carries a
	// direct request.
	Consent Consent

	// Writes are the receipts of the materialization, in the order of the
	// rows that changed the site.
	Writes []WriteReceipt

	// Load is the evidence of the resident load. It is required when the
	// preparation names a program requirement and refused otherwise.
	Load *LoadEvidence

	// Guard is the last direct request of the reply that asked for a
	// model switch. The frame binds it to the committed generation.
	Guard *RequestAttempt
}

// SwitchCommitResult is what the commit installed.
type SwitchCommitResult struct {
	// Commit is the reference of the switch_commit record, or of the bind
	// record of an adoption.
	Commit RecordRef

	// Adopted reports that the copy already showed the target: the
	// expectation of the thread moved to the current binding and the
	// generation did not grow.
	Adopted bool

	// Generation is the generation the copy is at after the commit.
	Generation uint64

	// Line and Node are the binding of the copy after the commit.
	Line LineID
	Node NodeID

	// ResultNode is the node the switch published: the selected node, or
	// the node the commit installed for it.
	ResultNode NodeID

	// Attachment says whether the copy shows the head of its line or a
	// fixed node.
	Attachment string

	// Notice is the notice the commit queued. It is nil for a model
	// switch.
	Notice *OutboxItem

	// Text is the rendered fact line of the switch: the bytes of the
	// notice for a UI commit, the tool result of a model one.
	Text string
}

// CommitSwitch lands an applied switch.
//
// The seat, the approval, the saved source and the preparation are
// compared with the plan first. Under the project lock the copy, its
// binding, the thread expectation, the route and the head, the receipts
// of the writes, the load evidence and the writers of the old generation
// are checked again, and the frame is appended there.
//
// A target the copy already shows is adopted without a frame of this lane:
// the expectation of the thread moves through the ordinary bind and the
// generation stays. Everything else is one switch_commit frame.
//
// A retry of the same commit returns the result the first one committed.
func (s *Seat) CommitSwitch(ctx context.Context, req SwitchCommitRequest) (SwitchCommitResult, error) {
	w := s.workspace
	if w == nil {
		return SwitchCommitResult{}, fmt.Errorf("fileversion: the seat holds no workspace: %w", ErrInvalid)
	}
	if !req.Plan.Operation.Valid() {
		return SwitchCommitResult{}, fmt.Errorf("fileversion: the switch names no operation: %w", ErrInvalid)
	}
	if err := s.checkLive(req.Seat, req.Plan.Copy.CopyID); err != nil {
		return SwitchCommitResult{}, err
	}
	if req.Apply.Prepared != (req.Apply.PreparedRef != (RecordRef{})) {
		return SwitchCommitResult{}, fmt.Errorf("fileversion: the switch was not prepared: %w", ErrInvalid)
	}
	if len(req.Plan.Rows) == 0 {
		return SwitchCommitResult{}, fmt.Errorf("fileversion: the plan names no rows: %w", ErrInvalid)
	}
	if err := checkSwitchCommitConsent(req.Plan, req.Consent); err != nil {
		return SwitchCommitResult{}, err
	}
	if err := checkSwitchCommitGuard(req); err != nil {
		return SwitchCommitResult{}, err
	}
	var result SwitchCommitResult
	// A target the copy already shows needs no preparation: the adoption
	// is decided under the project lock, before anything is staged. The
	// log decides whether the switch was prepared, not the caller's
	// fields: a preparation on record makes the switch a restore that
	// commits through its frame, and a call that hides it is refused.
	if !req.Apply.Prepared {
		err := w.withProject(ctx, func(idx *index) error {
			// The adoption that already landed answers first: a retry is
			// answered from the log before any mutable state is read.
			prior, err := w.lookupAdoptCommit(idx, req)
			if err != nil {
				return err
			}
			if prior != nil {
				result = *prior
				return nil
			}
			if idx.armedFor(string(req.Plan.Operation)) {
				return fmt.Errorf("fileversion: the switch %q holds a durable preparation; commit it through that preparation or cancel it: %w",
					req.Plan.Operation, ErrInvalid)
			}
			if _, err := idx.sameAdoptionRequest(req); err != nil {
				return err
			}
			// A cancelled request authorizes no adoption.
			if err := checkOperationNotCancelled(idx, req.Plan.Operation); err != nil {
				return err
			}
			return w.adoptSwitchIfCurrent(idx, req, &result)
		})
		if err != nil {
			return SwitchCommitResult{}, err
		}
		return result, nil
	}
	// The operation is looked up before any new work: a retry answers
	// with the committed result before the mutable state is read.
	err := w.withProject(ctx, func(idx *index) error {
		prior, err := w.lookupSwitchCommit(idx, req)
		if err != nil {
			return err
		}
		if prior != nil {
			result = *prior
		}
		return nil
	})
	if err != nil || result.Commit != (RecordRef{}) {
		return result, err
	}
	// The saved boundary and the request are the truth about the plan;
	// the plan and the consent are the caller's word for them.
	conflictRef, err := w.checkSwitchSavedSource(ctx, SwitchApplyRequest{Plan: req.Plan, Consent: req.Consent})
	if err != nil {
		return SwitchCommitResult{}, err
	}
	// The lane is read before anything is staged: a cancelled operation
	// authorizes no commit.
	if err := w.store.withReadIndex(ctx, func(idx *index) error {
		return checkSwitchLaneAuthority(idx, req.Plan.Operation, conflictRef, req.Plan.Obligation, req.Plan.Copy)
	}); err != nil {
		return SwitchCommitResult{}, err
	}
	// The observation tree of the final state and the bytes of the load
	// report are staged outside the project lock and published with the
	// frame that roots them.
	staged := map[Hash]stagedObject{}
	observation, err := w.switchObservationTree(ctx, req.Plan.Rows, staged)
	if err != nil {
		w.store.discardStaged(staged)
		return SwitchCommitResult{}, err
	}
	if req.Load != nil {
		hash, err := w.stageProgramObject(staged, blobKind, req.Load.Blob)
		if err != nil {
			w.store.discardStaged(staged)
			return SwitchCommitResult{}, err
		}
		if hash.String() != req.Load.Load.ReceiptOrStatusBlob {
			w.store.discardStaged(staged)
			return SwitchCommitResult{}, fmt.Errorf("fileversion: the load report %q does not match its bytes: %w",
				req.Load.Load.ReceiptOrStatusBlob, ErrLoadUnconfirmed)
		}
	}
	err = w.withProject(ctx, func(idx *index) error {
		return w.commitSwitch(idx, req, observation, staged, &result)
	})
	if err != nil {
		w.store.discardStaged(staged)
		return SwitchCommitResult{}, err
	}
	return result, nil
}

// adoptSwitchIfCurrent adopts the target of an unapplied switch when the
// copy already shows it, and refuses the switch otherwise: a target the
// copy does not show is a restore, and a restore commits only through its
// preparation.
func (w *Workspace) adoptSwitchIfCurrent(idx *index, req SwitchCommitRequest, result *SwitchCommitResult) error {
	plan := req.Plan
	copyState, ok := idx.ext.copies[plan.Copy.CopyID]
	if !ok {
		return fmt.Errorf("fileversion: the copy %q is not registered: %w", plan.Copy.CopyID, ErrNotFound)
	}
	if copyState.Generation != plan.Generation {
		return fmt.Errorf("fileversion: the copy %q is at generation %d, the plan names %d: %w",
			plan.Copy.CopyID, copyState.Generation, plan.Generation, ErrGenerationChanged)
	}
	if plan.Target.LineID != copyState.Line || plan.Target.NodeID != copyState.Node {
		return fmt.Errorf("fileversion: the copy %q shows the line %v at the node %v, not the target %v: %w",
			plan.Copy.CopyID, copyState.Line, copyState.Node, plan.Target, ErrInvalid)
	}
	if err := checkSwitchCommitFrozen(idx, plan, nil); err != nil {
		return err
	}
	prepared := &RestorePreparedAsk{TargetV: plan.Target, Selection: plan.Selection}
	route, err := idx.routeSwitch(prepared, "")
	if err != nil {
		return err
	}
	if route.newNode || route.line != copyState.Line || route.result != copyState.Node {
		return fmt.Errorf("fileversion: the switch was not prepared: %w", ErrInvalid)
	}
	// A switch that answers a start conflict lands only through its
	// commit: the commit is the frame that verifies the exit, the selection
	// and the completion and finishes the decision. A generic binding may
	// settle neither the decision nor the conflict.
	finish, _, err := idx.decisionFinishOfRequest(string(plan.Operation), plan.Obligation, req.Consent.DecisionID)
	if err != nil {
		return err
	}
	if finish != nil {
		return fmt.Errorf("fileversion: the switch %q answers the conflict %q and lands only through its commit: %w",
			plan.Operation, finish.ConflictID, ErrInvalid)
	}
	return w.adoptSwitch(idx, plan, route, req.Consent.DecisionID, result)
}

// checkSwitchCommitConsent checks that the approval names the plan the
// commit lands.
//
// The consent is the one the application ran under: it names the copy, the
// saved source, the target, the scope, the selection and the seal of the
// rows. Its principal decides the shape of the frame: the UI queues a
// notice, the model carries a direct request, and an unknown principal
// authorizes nothing.
func checkSwitchCommitConsent(plan SwitchPlan, consent Consent) error {
	switch consent.Principal {
	case switchPrincipalUI, switchPrincipalModel, switchPrincipalConflict, switchPrincipalRecovery:
	default:
		return fmt.Errorf("fileversion: the switch has no consent principal: %w", ErrApprovalRequired)
	}
	if consent.DecisionID == "" {
		return fmt.Errorf("fileversion: the consent names no decision: %w", ErrApprovalRequired)
	}
	if consent.SourceC != plan.Copy || consent.SourceC.Generation != plan.Generation {
		return fmt.Errorf("fileversion: the consent names the copy %q at generation %d, the plan names %q at generation %d: %w",
			consent.SourceC.CopyID, consent.SourceC.Generation, plan.Copy.CopyID, plan.Generation, ErrApprovalStale)
	}
	if consent.SourceV != plan.SourceV || consent.SourceV.NodeID != plan.Source || consent.SourceTree != plan.SourceTree {
		return fmt.Errorf("fileversion: the consent names the source %v with the tree %q, the plan saved %v with %q: %w",
			consent.SourceV, consent.SourceTree, plan.SourceV, plan.SourceTree, ErrApprovalStale)
	}
	if consent.TargetV != plan.Target {
		return fmt.Errorf("fileversion: the consent names the target %v, the plan names %v: %w",
			consent.TargetV, plan.Target, ErrApprovalStale)
	}
	if consent.ScopeHash != plan.ScopeHash {
		return fmt.Errorf("fileversion: the consent names the scope %q, the plan names %q: %w",
			consent.ScopeHash, plan.ScopeHash, ErrApprovalStale)
	}
	digest, err := switchSelectionDigest(plan.Selection)
	if err != nil {
		return err
	}
	if consent.SelectionDigest != digest || consent.SealDigest != plan.Seal.Digest {
		return fmt.Errorf("fileversion: the consent names the selection %q and the plan %q, the plan holds %q and %q: %w",
			consent.SelectionDigest, consent.SealDigest, digest, plan.Seal.Digest, ErrApprovalStale)
	}
	if consent.ActorT != (ThreadRef{}) && consent.ActorT != plan.Thread {
		return fmt.Errorf("fileversion: the consent names the thread %q/%q, the plan names %q/%q: %w",
			consent.ActorT.StoreNamespace, consent.ActorT.ThreadID,
			plan.Thread.StoreNamespace, plan.Thread.ThreadID, ErrApprovalStale)
	}
	return nil
}

// checkSwitchCommitGuard checks the direct request the commit binds.
//
// Only a model switch comes from a reply in flight, so only a model switch
// carries a direct request, and a model switch has to carry one: the
// generation the frame commits is the one the guard of the round compares
// against. The request is the one the consent's grant and call name, tuple
// for tuple: a direct request of another round or another attempt of the
// same run is a stale reply.
func checkSwitchCommitGuard(req SwitchCommitRequest) error {
	model := req.Consent.Principal == switchPrincipalModel
	if model && req.Guard == nil {
		return fmt.Errorf("fileversion: the model switch names no direct request: %w", ErrInvalid)
	}
	if !model && req.Guard != nil {
		return fmt.Errorf("fileversion: a %q switch carries a direct request: %w", req.Consent.Principal, ErrInvalid)
	}
	if req.Guard == nil {
		return nil
	}
	if req.Guard.Thread != req.Plan.Thread {
		return fmt.Errorf("fileversion: the direct request belongs to the thread %q/%q, the switch to %q/%q: %w",
			req.Guard.Thread.StoreNamespace, req.Guard.Thread.ThreadID,
			req.Plan.Thread.StoreNamespace, req.Plan.Thread.ThreadID, ErrInvalid)
	}
	if req.Guard.HostRunNo == 0 || req.Guard.Attempt == 0 {
		return fmt.Errorf("fileversion: the direct request names no host run or no attempt: %w", ErrInvalid)
	}
	if req.Consent.ModelGrant == nil || req.Consent.Call == nil {
		return fmt.Errorf("fileversion: the model consent carries no grant or no call: %w", ErrApprovalRequired)
	}
	return checkGuardTuple(*req.Guard, req.Consent.ModelGrant.Request, req.Consent.Call.Request)
}

// checkGuardTuple checks that a direct request is the one the grant and
// the call of the consent name, tuple for tuple. A consent whose grant and
// call name no request proves nothing and admits no guard: a direct
// request is never missing (capture contract: BlockMissing).
func checkGuardTuple(guard, granted, called RequestAttempt) error {
	if guard != granted || guard != called {
		return fmt.Errorf("fileversion: the direct request (round %d, attempt %d) is not the one the grant (round %d, attempt %d) and the call (round %d, attempt %d) name: %w",
			guard.Round, guard.Attempt, granted.Round, granted.Attempt, called.Round, called.Attempt, ErrInvalid)
	}
	return nil
}

// switchObservationTree stages the tree of the final state of the rows of
// a plan: the state the result check verified on the site, one leaf per
// file of the target among the rows.
func (w *Workspace) switchObservationTree(ctx context.Context, rows []PlanRow, staged map[Hash]stagedObject) (string, error) {
	changes := make([]Change, 0, len(rows))
	for _, row := range rows {
		if row.DesiredF == nil || row.DesiredF.Type != fileTypeRegular || row.DesiredF.Blob == nil {
			continue
		}
		data, err := w.captureBlob(*row.DesiredF.Blob)
		if err != nil {
			return "", fmt.Errorf("fileversion: read the target object of %q: %w", row.Path, err)
		}
		hash, err := parseHash(*row.DesiredF.Blob)
		if err != nil {
			return "", err
		}
		changes = append(changes, Change{Path: row.Path, Src: Source{Data: data}, Hash: hash, Mode: row.DesiredF.Mode})
	}
	objects, root, err := w.store.nodeStage(NodeRequest{Changes: changes}, nodeState{parentRoot: emptyTreeHash})
	if err != nil {
		return "", fmt.Errorf("fileversion: stage the final state of the switch: %w", err)
	}
	for hash, object := range objects {
		if _, exists := staged[hash]; !exists {
			staged[hash] = object
		} else {
			_ = removeObjectTemp(w.store.fs, object.tmp)
		}
	}
	return root.String(), nil
}

// switchCommitRecords are the records of a switch the commit compares its
// frame with: the request, the saved source and the preparation.
type switchCommitRecords struct {
	request  SwitchRequestAsk
	saved    BoundarySavedAsk
	prepared RestorePreparedAsk
	reserved RestorePreparedOut
	// rows are the sealed rows of the plan, as its part recorded them.
	rows []PlanRow
	// requestOp and preparedOp are the operations of the request and of
	// the preparation.
	requestOp  string
	preparedOp string
}

// readSwitchCommitRecords reads the records of the switch a preparation
// belongs to, under the project lock the caller holds: the request, the
// saved source, the sealed rows of the plan and the preparation.
func (idx *index) readSwitchCommitRecords(preparedRef RecordRef) (*switchCommitRecords, error) {
	info, err := idx.resolveRef(preparedRef)
	if err != nil {
		return nil, fmt.Errorf("fileversion: the preparation at %q does not resolve: %w", preparedRef.Op, err)
	}
	if info.Kind != "restore_prepared" {
		return nil, fmt.Errorf("fileversion: the preparation at %q is a %s record: %w", preparedRef.Op, info.Kind, ErrInvalid)
	}
	out := &switchCommitRecords{preparedOp: info.Op}
	if err := idx.receiptInto(info.Op, info.Step, &out.prepared, &out.reserved); err != nil {
		return nil, err
	}
	savedInfo, err := idx.resolveRef(out.prepared.SourceRef)
	if err != nil {
		return nil, fmt.Errorf("fileversion: the source save of %q does not resolve: %w", info.Op, err)
	}
	if savedInfo.Kind != "boundary_saved" {
		return nil, fmt.Errorf("fileversion: the source save of %q is a %s record: %w", info.Op, savedInfo.Kind, ErrInvalid)
	}
	if err := idx.receiptInto(savedInfo.Op, savedInfo.Step, &out.saved, nil); err != nil {
		return nil, err
	}
	if out.saved.RequestRef == nil {
		return nil, fmt.Errorf("fileversion: the source save of %q names no request: %w", info.Op, ErrInvalid)
	}
	requestInfo, err := idx.resolveRef(*out.saved.RequestRef)
	if err != nil {
		return nil, fmt.Errorf("fileversion: the request of %q does not resolve: %w", info.Op, err)
	}
	if requestInfo.Kind != "switch_request" {
		return nil, fmt.Errorf("fileversion: the request of %q is a %s record: %w", info.Op, requestInfo.Kind, ErrInvalid)
	}
	out.requestOp = requestInfo.Op
	if err := idx.receiptInto(requestInfo.Op, requestInfo.Step, &out.request, nil); err != nil {
		return nil, err
	}
	// The rows the plan sealed are the rows of its part, and the seal of
	// that part is the seal of the preparation.
	planOp := switchPlanOp(OperationID(requestInfo.Op))
	_, part, ok := idx.planPartOf(requestInfo.Op, string(planOp))
	if !ok {
		return nil, fmt.Errorf("fileversion: the sealed rows of %q are not in the log: %w", requestInfo.Op, ErrNotFound)
	}
	var rows PlanPartAsk
	if err := decodeCanonicalShape(part.ask, &rows); err != nil {
		return nil, err
	}
	seal, err := SealPlanRows(string(planOp), rows.Rows)
	if err != nil {
		return nil, err
	}
	if seal != out.prepared.Seal {
		return nil, fmt.Errorf("fileversion: the sealed rows of %q do not match the seal of its preparation: %w",
			requestInfo.Op, ErrApprovalStale)
	}
	out.rows = rows.Rows
	return out, nil
}

// receiptInto decodes the ask and, when asked, the out of one folded
// record.
func (idx *index) receiptInto(op, step string, ask any, out any) error {
	stored, ok := idx.receipts[receiptKey{op, step}]
	if !ok {
		return fmt.Errorf("fileversion: the %s record of %q is not in the log: %w", step, op, ErrNotFound)
	}
	if err := decodeCanonicalShape(stored.ask, ask); err != nil {
		return err
	}
	if out != nil {
		if err := decodeCanonicalShape(stored.out, out); err != nil {
			return err
		}
	}
	return nil
}

// lookupSwitchCommit returns the result of a commit that already landed.
//
// The record of the operation is the key: a retry that names the same
// preparation returns the committed result, and a retry that names another
// one is a mismatch before any mutable state is read.
func (w *Workspace) lookupSwitchCommit(idx *index, req SwitchCommitRequest) (*SwitchCommitResult, error) {
	op := switchCommitOp(req.Plan.Operation)
	info, ok := idx.ext.records[recordKey(string(op), "switch_commit")]
	if !ok {
		return nil, nil
	}
	var ask SwitchCommitAsk
	var out SwitchCommitOut
	if err := idx.receiptInto(string(op), "switch_commit", &ask, &out); err != nil {
		return nil, err
	}
	if ask.PreparedRef != req.Apply.PreparedRef {
		return nil, fmt.Errorf("fileversion: the switch %q was already committed from another preparation: %w",
			req.Plan.Operation, ErrOperationMismatch)
	}
	result := &SwitchCommitResult{
		Commit:     RecordRef{Seq: info.Seq, Op: string(op), Step: "switch_commit"},
		Generation: out.Generation,
		Line:       out.Line,
		Node:       out.Node,
		ResultNode: out.Node,
		Attachment: ask.Bind.NewAttachment,
		Notice:     ask.Bind.Outbox,
	}
	switch {
	case ask.Bind.Outbox != nil:
		result.Text = ask.Bind.Outbox.ExactText
	case ask.Bind.OldV != nil:
		// A switch that stores no notice replays its facts from the
		// records: the same renderer, the same numbers.
		records, err := idx.readSwitchCommitRecords(ask.PreparedRef)
		if err != nil {
			return nil, err
		}
		proved, err := idx.provedSwitchWrites(records)
		if err != nil {
			return nil, err
		}
		facts := &OutboxItem{
			OperationID: OperationID(records.requestOp), Thread: ask.Bind.Thread, CopyID: ask.Bind.CopyID,
			Generation: out.Generation, OldLine: ask.Bind.OldV.LineID, NewLine: ask.Bind.NewV.LineID,
			TargetNode: records.prepared.TargetV.NodeID, ChangedCount: int64(len(proved)),
			TemplateVersion: switchNoticeTemplate,
		}
		if result.Text, err = renderSwitchNotice(idx.projectName(), idx.ext.copies[ask.Bind.CopyID].Code, facts); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// lookupAdoptCommit returns the result of an adoption that already
// landed.
//
// The bind record of the operation is the key: a retry of the same commit
// is answered from the log, whatever the line shows now. The attachment
// is the one the route of the request recorded, not the one the copy
// shows after a later commit moved the head.
func (w *Workspace) lookupAdoptCommit(idx *index, req SwitchCommitRequest) (*SwitchCommitResult, error) {
	op := string(req.Plan.Operation) + ":adopt"
	info, ok := idx.ext.records[recordKey(op, "bind")]
	if !ok {
		return nil, nil
	}
	var ask BindAsk
	var out BindOut
	if err := idx.receiptInto(op, "bind", &ask, &out); err != nil {
		return nil, err
	}
	request, err := idx.sameAdoptionRequest(req)
	if err != nil {
		return nil, err
	}
	after := ask.Effect.ExpectedAfter
	want := Expectation{
		CopyID:             req.Plan.Copy.CopyID,
		ExpectedLine:       req.Plan.Target.LineID,
		ExpectedGeneration: req.Plan.Generation,
		AnchorNode:         req.Plan.Target.NodeID,
	}
	if ask.Effect.Reason != BindCauseAdopt || ask.Effect.CopyID != req.Plan.Copy.CopyID || ask.Effect.Thread != req.Plan.Thread ||
		ask.Effect.NewV != req.Plan.Target || ask.Effect.DecisionID != req.Consent.DecisionID || after != want ||
		out.Generation != req.Plan.Generation || ask.Effect.NewGeneration != req.Plan.Generation {
		return nil, fmt.Errorf("fileversion: the adoption of %q landed for another request: %w", req.Plan.Operation, ErrOperationMismatch)
	}
	attached := switchAttachHead
	if request.Selection.Route == switchRouteHistory {
		attached = switchAttachHistory
	}
	return &SwitchCommitResult{
		Commit:     RecordRef{Seq: info.Seq, Op: op, Step: "bind"},
		Adopted:    true,
		Generation: out.Generation,
		Line:       after.ExpectedLine,
		Node:       after.AnchorNode,
		ResultNode: after.AnchorNode,
		Attachment: attached,
	}, nil
}

// sameAdoptionRequest compares the plan of an adoption with the request
// the operation recorded.
func (idx *index) sameAdoptionRequest(req SwitchCommitRequest) (*SwitchRequestAsk, error) {
	var request SwitchRequestAsk
	if err := idx.receiptInto(string(req.Plan.Operation), "switch_request", &request, nil); err != nil {
		return nil, err
	}
	want, err := encodeCanonical(request.Selection)
	if err != nil {
		return nil, err
	}
	got, err := encodeCanonical(req.Plan.Selection)
	if err != nil {
		return nil, err
	}
	if string(want) != string(got) || request.Base.Copy != req.Plan.Copy || request.Base.Thread != req.Plan.Thread ||
		request.Base.Owner != req.Plan.Owner || request.Selection.TargetV != req.Plan.Target ||
		request.Base.ScopeHash != req.Plan.ScopeHash {
		return nil, fmt.Errorf("fileversion: the adoption of %q answers another request than the recorded one: %w", req.Plan.Operation, ErrOperationMismatch)
	}
	return &request, nil
}

// switchRoute is what the route of a selection turns into at the commit:
// the line effect, the line and node the copy is bound to after it, and
// the image of the result.
type switchRoute struct {
	effect   LineEffect
	line     LineID
	result   NodeID
	image    NodeImage
	newNode  bool
	target   NodeID
	attached string
}

// routeSwitch works out the line effect of a switch under the project lock.
//
// The route is compared again here, after the materialization: a head route
// needs the selected node to still be the head of its line, a history route
// binds that node and moves nothing, a new-line route needs its name to be
// still free and installs the reserved line at the selected node, and a
// source route needs the saved source to still be the head of its line.
//
// The storage core gives every line a head of its own: a line installed at
// an existing node is a new node with that node's tree, hanging on it. The
// source route installs the private candidate the preparation described.
func (idx *index) routeSwitch(prepared *RestorePreparedAsk, requestOp string) (switchRoute, error) {
	return idx.routeSwitchReserved(prepared, requestOp, 0)
}

// routeSwitchReserved works out the line effect of a switch under the
// project lock. The spare line is the one the preparation reserved: the
// ordinary allocator cannot take it while the preparation is pending, so
// it is still the next allocation when the commit runs.
func (idx *index) routeSwitchReserved(prepared *RestorePreparedAsk, requestOp string, spare LineID) (switchRoute, error) {
	target := prepared.TargetV.NodeID
	if !idx.alive(target) {
		return switchRoute{}, fmt.Errorf("fileversion: the node %v is not alive: %w", target, ErrNotFound)
	}
	route := switchRoute{target: target, attached: switchAttachHead}
	existing := func(node NodeID) (NodeImage, error) {
		state := idx.nodes[node]
		if state == nil || state.deleted {
			return NodeImage{}, fmt.Errorf("fileversion: the node %v is not alive: %w", node, ErrNotFound)
		}
		return NodeImage{Kind: "existing", NodeID: node, Tree: state.root.String(), Role: "restoreResult"}, nil
	}
	nextNode := func() (NodeID, error) {
		if idx.nextNode == math.MaxUint64 {
			return 0, fmt.Errorf("fileversion: the node numbers are exhausted: %w", ErrInvalid)
		}
		return idx.nextNode, nil
	}
	switch prepared.Selection.Route {
	case switchRouteHead:
		line, ok := idx.lines[prepared.TargetV.LineID]
		if !ok {
			return switchRoute{}, fmt.Errorf("fileversion: the line %v does not exist: %w", prepared.TargetV.LineID, ErrNotFound)
		}
		// The head is compared, never moved: a whole checkout does
		// not rewind a line, and a selection whose head moved is
		// refused instead of being re-targeted.
		if line.Head != target {
			return switchRoute{}, fmt.Errorf("fileversion: the node %v is not the head of the line %v any more, %v is: %w",
				target, line.ID, line.Head, ErrLineAdvanced)
		}
		image, err := existing(target)
		if err != nil {
			return switchRoute{}, err
		}
		route.effect = LineEffect{Kind: switchLineRequireHead, Line: line.ID, Head: target}
		route.line, route.result, route.image = line.ID, target, image
		return route, nil
	case switchRouteHistory:
		line, ok := idx.lines[prepared.TargetV.LineID]
		if !ok {
			return switchRoute{}, fmt.Errorf("fileversion: the line %v does not exist: %w", prepared.TargetV.LineID, ErrNotFound)
		}
		// A history checkout binds a fixed node below the head, and the
		// capture lane refuses to write from such a node. The head of a
		// line is not a fixed node: binding it here would leave it
		// writable under an attachment that promises read-only.
		if line.Head == target {
			return switchRoute{}, fmt.Errorf("fileversion: the node %v is the head of the line %v: a head is bound by the head route, not inspected: %w",
				target, line.ID, ErrInvalid)
		}
		image, err := existing(target)
		if err != nil {
			return switchRoute{}, err
		}
		route.effect = LineEffect{Kind: switchLineUnchanged}
		route.line, route.result, route.image = prepared.TargetV.LineID, target, image
		route.attached = switchAttachHistory
		return route, nil
	case switchRouteNewLine:
		name := prepared.Selection.NewLineName
		if !validLineName(name) {
			return switchRoute{}, fmt.Errorf("fileversion: the line name %q is not usable: %w", name, ErrInvalid)
		}
		if taken, where := idx.switchLineNameTakenBy(name, requestOp); taken {
			return switchRoute{}, fmt.Errorf("fileversion: the line name %q is taken by %s: %w", name, where, ErrLineNameTaken)
		}
		if spare != 0 && idx.nextLine != spare {
			return switchRoute{}, fmt.Errorf("fileversion: the reserved line %v is not the next allocation %v any more: %w",
				spare, idx.nextLine, ErrBusy)
		}
		image, err := existing(target)
		if err != nil {
			return switchRoute{}, err
		}
		installed, err := nextNode()
		if err != nil {
			return switchRoute{}, err
		}
		route.effect = LineEffect{Kind: switchLineCreate, Line: idx.nextLine, Name: name, Head: target}
		route.line, route.result, route.newNode = idx.nextLine, installed, true
		route.image = NodeImage{
			Kind: "new", NodeID: installed, Parent: target, Tree: image.Tree, Role: "restoreResult",
			DescriptionText: fmt.Sprintf("the line %s installed at the switch", name),
		}
		return route, nil
	case switchRouteAppendSource:
		if prepared.ResultI == nil || prepared.ResultI.Kind != "new" || prepared.ResultI.Parent != prepared.P {
			return switchRoute{}, fmt.Errorf("fileversion: the preparation of a %q switch installs no candidate on the saved source: %w",
				switchRouteAppendSource, ErrInvalid)
		}
		source := idx.nodes[prepared.P]
		if source == nil || source.deleted {
			return switchRoute{}, fmt.Errorf("fileversion: the saved source %v is not alive: %w", prepared.P, ErrNotFound)
		}
		line, ok := idx.lines[source.Line]
		if !ok || line.Head != prepared.P {
			return switchRoute{}, fmt.Errorf("fileversion: the saved source %v is not the head of the line %v: %w",
				prepared.P, source.Line, ErrLineAdvanced)
		}
		installed, err := nextNode()
		if err != nil {
			return switchRoute{}, err
		}
		route.effect = LineEffect{Kind: switchLineAdvance, Line: line.ID, ExpectedHead: prepared.P, NewHead: installed}
		route.line, route.result, route.newNode = line.ID, installed, true
		route.image = *prepared.ResultI
		route.image.NodeID = installed
		return route, nil
	default:
		return switchRoute{}, fmt.Errorf("fileversion: unknown route %q: %w", prepared.Selection.Route, ErrInvalid)
	}
}

// switchLineNameTakenBy reports whether a line name is in use by a line or
// by another request of the project. The request that reserved it for the
// switch about to commit does not block its own commit.
func (idx *index) switchLineNameTakenBy(name, requestOp string) (bool, string) {
	if line, ok := idx.names[name]; ok {
		return true, fmt.Sprintf("the line %v", line)
	}
	if idx.ext.resPins[reservationLineName+"/"+name] != nil {
		for holder := range idx.ext.resPins[reservationLineName+"/"+name] {
			if !idx.preparedIsChildOf(holder.Op, requestOp) {
				return true, "a pending switch preparation"
			}
		}
	}
	for other := range idx.ext.switches {
		if other == requestOp {
			continue
		}
		// A cancelled request claims nothing.
		if operationCancelled(idx, OperationID(other)) {
			continue
		}
		if taken, where := switchLineNameTakenFor(idx, name, other); taken {
			return true, where
		}
	}
	return false, ""
}

// switchLineNameTakenFor reports whether one request reserved a line name.
func switchLineNameTakenFor(idx *index, name, requestID string) (bool, string) {
	stored, ok := idx.receipts[receiptKey{requestID, "switch_request"}]
	if !ok {
		return false, ""
	}
	var ask SwitchRequestAsk
	if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
		return false, ""
	}
	if ask.Selection.NewLineName == name {
		return true, fmt.Sprintf("the request %s", requestID)
	}
	return false, ""
}

// commitSwitch checks the switch against the projection and appends its
// frame under the project lock the caller holds.
//
// The order is fixed: the preparation, the copy and the root, the binding
// the request recorded, the expectation of the thread, the route and the
// head, the decision, the receipts of the writes, the load and the writers
// of the old generation, and then the notice. A copy that already shows
// the target is adopted through the ordinary bind instead of a frame of
// this lane.
func (w *Workspace) commitSwitch(idx *index, req SwitchCommitRequest, observation string,
	staged map[Hash]stagedObject, result *SwitchCommitResult) error {
	plan := req.Plan
	records, err := idx.readSwitchCommitRecords(req.Apply.PreparedRef)
	if err != nil {
		return err
	}
	// The lane is read under the lock of the frame: the operation was not
	// cancelled, no other lane of its conflict started, and the exits of
	// the duty still prove what the preparation was admitted under.
	if err := checkSwitchLaneAuthority(idx, plan.Operation, records.request.ConflictRef, records.saved.Obligation, plan.Copy); err != nil {
		return err
	}
	prepared := &records.prepared
	if prepared.SourceC != plan.Copy || prepared.P != plan.Source || prepared.TargetV != plan.Target ||
		prepared.OldG != plan.Generation || prepared.NewG != plan.Generation+1 || prepared.Seal != plan.Seal ||
		records.saved.Obligation != plan.Obligation || records.requestOp != string(plan.Operation) {
		return fmt.Errorf("fileversion: the preparation of %q disagrees with the plan: %w", plan.Operation, ErrApprovalStale)
	}
	// The consent is the one the application ran under, grant and call
	// included: the commit decides nothing the preparation did not.
	if err := sameCanonical(&prepared.Consent, &req.Consent, "consent"); err != nil {
		return fmt.Errorf("fileversion: the consent of %q is not the consent of its preparation: %v: %w",
			plan.Operation, err, ErrApprovalStale)
	}
	want, err := encodeCanonical(prepared.Selection)
	if err != nil {
		return err
	}
	got, err := encodeCanonical(plan.Selection)
	if err != nil {
		return err
	}
	if string(want) != string(got) {
		return fmt.Errorf("fileversion: the preparation of %q answers another selection than the plan: %w",
			plan.Operation, ErrApprovalStale)
	}
	copyState, ok := idx.ext.copies[plan.Copy.CopyID]
	if !ok {
		return fmt.Errorf("fileversion: the copy %q is not registered: %w", plan.Copy.CopyID, ErrNotFound)
	}
	if copyState.Generation != plan.Generation {
		return fmt.Errorf("fileversion: the copy %q is at generation %d, the plan names %d: %w",
			plan.Copy.CopyID, copyState.Generation, plan.Generation, ErrGenerationChanged)
	}
	if copyState.Registration.RegistrationID != plan.Copy.RegistrationID ||
		copyState.Registration.RegistrationID != w.registration.RegistrationID {
		return fmt.Errorf("fileversion: the copy %q belongs to another root: %w", plan.Copy.CopyID, ErrRootChanged)
	}
	// The binding is the one the request recorded: nothing moved the copy
	// under the plan.
	if records.request.Base.Version != (VersionRef{LineID: copyState.Line, NodeID: copyState.Node}) {
		return fmt.Errorf("fileversion: the copy %q shows the line %v at the node %v, the request recorded %v: %w",
			plan.Copy.CopyID, copyState.Line, copyState.Node, records.request.Base.Version, ErrBindingConfirmationRequired)
	}
	if records.request.Base.Thread != plan.Thread || records.request.Base.Owner != plan.Owner ||
		records.request.Base.Copy != plan.Copy {
		return fmt.Errorf("fileversion: the request of %q disagrees with the plan: %w", plan.Operation, ErrApprovalStale)
	}
	if err := checkSwitchCommitFrozen(idx, plan, records.request.ConflictRef); err != nil {
		return err
	}
	recorded, ok := idx.ext.threads[threadKey(plan.Thread)]
	if !ok || recorded.CopyID != plan.Copy.CopyID || recorded.ExpectedGeneration != copyState.Generation ||
		recorded.ExpectedLine != copyState.Line {
		return fmt.Errorf("fileversion: the thread %q expects %v, the copy %q is at generation %d on line %v: %w",
			plan.Thread.ThreadID, recorded, plan.Copy.CopyID, copyState.Generation, copyState.Line,
			ErrBindingConfirmationRequired)
	}
	route, err := idx.routeSwitchReserved(prepared, records.requestOp, records.reserved.SpareLine)
	if err != nil {
		return err
	}
	var finish *DecisionFinish
	if prepared.ConflictRef != nil {
		if finish, _, _, err = idx.decisionFinishOf(prepared, records.saved.Obligation, req.Consent.DecisionID); err != nil {
			return err
		}
	} else if req.Consent.Principal == switchPrincipalConflict {
		return fmt.Errorf("fileversion: the preparation of %q answers no conflict: %w", plan.Operation, ErrInvalid)
	}
	// The writes of the materialization are proved from the log: the sealed
	// rows and their receipts, one per row that changes the site.
	proved, err := idx.checkSwitchCommitWrites(req, records)
	if err != nil {
		return err
	}
	var loads []ProgramLoad
	if err := idx.checkSwitchCommitLoad(req, records, &loads); err != nil {
		return err
	}
	if err := idx.checkSwitchGenerationDrained(copyState, loads); err != nil {
		return err
	}
	// A prepared restore is a deliberate restore: it lands in one frame of
	// this lane and grows the generation once, whatever the target is. Only
	// the expectation of a copy that already shows its target is adopted,
	// and that path runs before anything is prepared.
	if copyState.Generation == math.MaxUint64 {
		return fmt.Errorf("fileversion: the generation of the copy %q cannot grow: %w", plan.Copy.CopyID, ErrInvalid)
	}
	generation := copyState.Generation + 1
	newCopy := CopyState{
		CopyID: copyState.CopyID, RegistrationID: copyState.Registration.RegistrationID,
		Generation: generation,
	}
	oldGeneration := copyState.Generation
	oldRegistration := copyState.Registration
	oldVersion := VersionRef{LineID: copyState.Line, NodeID: copyState.Node}
	saveOp := plan.SaveOp
	bind := BindPlus{
		Reason:        "switch",
		CopyID:        copyState.CopyID,
		OldR:          &oldRegistration,
		NewR:          copyState.Registration,
		OldGeneration: &oldGeneration,
		NewGeneration: generation,
		OldV:          &oldVersion,
		NewV:          VersionRef{LineID: route.line, NodeID: route.result},
		Thread:        plan.Thread,
		ExpectedBefore: &Expectation{
			CopyID:             copyState.CopyID,
			ExpectedLine:       copyState.Line,
			ExpectedGeneration: copyState.Generation,
			AnchorNode:         copyState.Node,
		},
		ExpectedAfter: Expectation{
			CopyID:             copyState.CopyID,
			ExpectedLine:       route.line,
			ExpectedGeneration: generation,
			AnchorNode:         route.result,
		},
		DecisionID:    req.Consent.DecisionID,
		OldAttachment: idx.attachmentOf(copyState),
		NewAttachment: route.attached,
		GuardQ:        req.Guard,
		DutyEffect: &DutyEffect{
			Obligation: plan.Obligation,
			OldC: CopyState{
				CopyID: copyState.CopyID, RegistrationID: copyState.Registration.RegistrationID,
				Generation: copyState.Generation,
			},
			NewC:         newCopy,
			OldSaveOp:    &saveOp,
			TransferRefs: []RecordRef{prepared.SourceRef, req.Apply.PreparedRef},
		},
		DecisionFinish: finish,
		ProgramLoads:   loads,
	}
	if len(loads) > 0 {
		bind.ResidentAfter = programStateClean
	}
	changed := len(proved)
	// A model switch stores no notice and gets the same facts for its
	// tool result.
	facts := &OutboxItem{
		OperationID: plan.Operation, Thread: plan.Thread, CopyID: copyState.CopyID,
		Generation: generation, OldLine: oldVersion.LineID, NewLine: route.line,
		TargetNode: route.target, ChangedCount: int64(changed), TemplateVersion: switchNoticeTemplate,
	}
	if result.Text, err = renderSwitchNotice(w.project, copyState.Code, facts); err != nil {
		return err
	}
	if req.Consent.Principal == switchPrincipalUI {
		facts.NotificationID = string(ChildOperationID(plan.Operation, "ui-notice", 0))
		facts.IdempotencyKey = switchNoticeKey(w.project, plan.Thread, facts.NotificationID)
		facts.ExactText = result.Text
		if err := idx.checkNoticeAssignment(facts); err != nil {
			return err
		}
		bind.Outbox = facts
	}
	newNodes, newLines := []NodeID{}, []LineID{}
	if route.newNode {
		newNodes = append(newNodes, route.result)
	}
	if route.effect.Kind == switchLineCreate {
		newLines = append(newLines, route.line)
	}
	var proof *RecordRef
	if req.Load != nil {
		intent := req.Load.Load.IntentRef
		proof = &intent
	}
	ask := &SwitchCommitAsk{
		Project:     w.project,
		PreparedRef: req.Apply.PreparedRef,
		EndCheck: EndCheck{
			Direction:          "forward",
			ScopeHash:          plan.ScopeHash,
			Seal:               plan.Seal,
			ObservationTree:    observation,
			ReceiptSetDigest:   switchReceiptSetDigest(proved),
			ControlSetDigest:   planPartDigest(plan.Rows),
			Window:             plan.Window,
			RootRegistrationID: copyState.Registration.RegistrationID,
			ProgramProofRef:    proof,
		},
		ResultNode: route.result,
		VisibleI:   route.image,
		LineEffect: route.effect,
		Bind:       bind,
		LoadRef:    proof,
	}
	out := &SwitchCommitOut{
		AtUTCns:    timeNow().UnixNano(),
		NewNodes:   newNodes,
		NewLines:   newLines,
		Generation: generation,
		Node:       route.result,
		Line:       route.line,
	}
	op := switchCommitOp(plan.Operation)
	committed, err := w.appendSwitchRecord(op, ask, out, staged)
	if err != nil {
		return err
	}
	final, ok := committed.(*SwitchCommitOut)
	if !ok {
		return fmt.Errorf("fileversion: the commit of %q answered a %T: %w", plan.Operation, committed, ErrInvalid)
	}
	*result = SwitchCommitResult{
		Commit:     RecordRef{Seq: idx.seq, Op: string(op), Step: "switch_commit"},
		Generation: final.Generation,
		Line:       final.Line,
		Node:       final.Node,
		ResultNode: ask.ResultNode,
		Attachment: bind.NewAttachment,
		Notice:     bind.Outbox,
		Text:       result.Text,
	}
	return nil
}

// adoptSwitch moves the expectation of the thread to the binding the copy
// already shows, through the ordinary bind.
func (w *Workspace) adoptSwitch(idx *index, plan SwitchPlan, route switchRoute, decisionID string,
	result *SwitchCommitResult) error {
	transfer := BindingTransfer{
		Project:   w.project,
		CopyID:    plan.Copy.CopyID,
		Thread:    plan.Thread,
		Cause:     BindCauseAdopt,
		Operation: OperationID(string(plan.Operation) + ":adopt"),
		Expectation: Expectation{
			CopyID:             plan.Copy.CopyID,
			ExpectedLine:       route.line,
			ExpectedGeneration: plan.Generation,
			AnchorNode:         route.result,
		},
		Registration: idx.ext.copies[plan.Copy.CopyID].Registration,
		Version:      VersionRef{LineID: route.line, NodeID: route.result},
		DecisionID:   decisionID,
	}
	effect, generation, err := w.planTransfer(idx, transfer)
	if err != nil {
		return err
	}
	out := &BindOut{AtUTCns: timeNow().UnixNano(), Generation: generation}
	if err := w.store.appendRecord(transfer.Operation, "bind", &BindAsk{Project: w.project, Effect: effect}, out); err != nil {
		return err
	}
	*result = SwitchCommitResult{
		Commit:     RecordRef{Seq: idx.seq, Op: string(transfer.Operation), Step: "bind"},
		Adopted:    true,
		Generation: generation,
		Line:       route.line,
		Node:       route.result,
		ResultNode: route.result,
		Attachment: route.attached,
	}
	return nil
}

// attachmentOf says whether a copy shows the head of its line or a fixed
// node of it.
func (idx *index) attachmentOf(state *copyState) string {
	if line, ok := idx.lines[state.Line]; ok && line.Head == state.Node {
		return switchAttachHead
	}
	return switchAttachHistory
}

// decisionFinishOf checks the completion of a decision against the conflict
// the preparation answered. It returns the completion and the operations of
// the conflict record and of the decision record, whose pins give way with
// the conflict.
func (idx *index) decisionFinishOf(prepared *RestorePreparedAsk, duty ObligationID, decisionID string) (*DecisionFinish, string, string, error) {
	ref, err := idx.resolveRef(*prepared.ConflictRef)
	if err != nil {
		return nil, "", "", fmt.Errorf("fileversion: the conflict of the switch does not resolve: %w", err)
	}
	if ref.Kind != "head_conflict" {
		return nil, "", "", fmt.Errorf("fileversion: the conflict reference is a %s record: %w", ref.Kind, ErrInvalid)
	}
	var conflict HeadConflictAsk
	if err := idx.receiptInto(ref.Op, ref.Step, &conflict, nil); err != nil {
		return nil, "", "", err
	}
	state, ok := idx.ext.conflicts[conflict.ConflictID]
	if !ok {
		return nil, "", "", fmt.Errorf("fileversion: the conflict %q is not recorded: %w", conflict.ConflictID, ErrNotFound)
	}
	if state.Obligation != duty || conflict.Obligation != duty {
		return nil, "", "", fmt.Errorf("fileversion: the conflict %q belongs to another duty than the switch: %w",
			conflict.ConflictID, ErrInvalid)
	}
	if state.Decision == "" {
		return nil, "", "", fmt.Errorf("fileversion: the conflict %q has no decision: %w", conflict.ConflictID, ErrPendingWork)
	}
	if state.Decision != decisionID {
		return nil, "", "", fmt.Errorf("fileversion: the conflict %q holds the decision %q, the consent names %q: %w",
			conflict.ConflictID, state.Decision, decisionID, ErrApprovalStale)
	}
	decision, seq, ok := findConflictDecision(idx, conflict.ConflictID, decisionID)
	if !ok {
		return nil, "", "", fmt.Errorf("fileversion: the decision %q of the conflict is not in the log: %w", decisionID, ErrNotFound)
	}
	// A new-directory decision completes with its directory, never with a
	// switch commit: the source stays where it is.
	if decision.Choice == "newDirectory" {
		return nil, "", "", fmt.Errorf("fileversion: the decision %q chose a new directory, which no switch commit finishes: %w",
			decisionID, ErrInvalid)
	}
	// A cancelled run lands only once its session settled.
	if err := checkDutySessionSettled(idx, duty, nil); err != nil {
		return nil, "", "", err
	}
	decisionOp := ""
	for key, stored := range idx.receipts {
		if stored.seq == seq && stored.kind == "conflict_decision" {
			decisionOp = key.op
		}
	}
	return &DecisionFinish{
		Obligation: duty, ConflictID: conflict.ConflictID, DecisionID: decisionID,
		ConflictRef: prepared.ConflictRef,
	}, ref.Op, decisionOp, nil
}

// decisionFinishOfRequest returns the completion of the conflict decision a
// switch request answered. A commit that lands without a preparation uses
// it to refuse a switch over a conflict; a request that answered no
// conflict completes nothing.
func (idx *index) decisionFinishOfRequest(requestOp string, duty ObligationID, decisionID string) (*DecisionFinish, string, error) {
	stored, ok := idx.receipts[receiptKey{requestOp, "switch_request"}]
	if !ok {
		return nil, "", fmt.Errorf("fileversion: the switch %q has no request: %w", requestOp, ErrNotFound)
	}
	var request SwitchRequestAsk
	if err := decodeCanonicalShape(stored.ask, &request); err != nil {
		return nil, "", err
	}
	if request.ConflictRef == nil {
		return nil, "", nil
	}
	finish, _, decisionOp, err := idx.decisionFinishOf(&RestorePreparedAsk{ConflictRef: request.ConflictRef}, duty, decisionID)
	return finish, decisionOp, err
}

// provedSwitchWrites derives the writes of a switch from the log alone:
// the rows the preparation sealed and the receipts of the materialization
// under the preparation's operation.
//
// The rows are numbered the way the materialization numbers them: a row
// that changes the site takes the next ordinal, and a row that changes
// nothing takes none. Every changing row has exactly one verified receipt,
// at its ordinal, for its path, its desired state and the old generation of
// the copy; a row that changes nothing has none, and no write of the
// materialization falls outside the changing rows. The caller's claims are
// not read.
func (idx *index) provedSwitchWrites(records *switchCommitRecords) ([]WriteReceipt, error) {
	if idx.directionOf(records.preparedOp) != "" {
		// A preparation that was directed writes its rows again at new
		// ordinals: the receipt that proves a row is the newest one of its
		// path, and no receipt may name a path outside the sealed rows.
		return idx.provedDirectedWrites(records, OperationID(records.preparedOp))
	}
	owner := OperationID(records.preparedOp)
	// The receipt that proves a row is the newest one of its path: a
	// recovery under a direction writes a row again at a new ordinal, and
	// the latest write of the path is the one whose result the site holds.
	newest := map[string]*ActualWriteAsk{}
	for _, stored := range idx.receipts {
		if stored.kind != writePurposeReceipt {
			continue
		}
		var receipt ActualWriteAsk
		if err := decodeCanonicalShape(stored.ask, &receipt); err != nil {
			return nil, err
		}
		if receipt.OwnerOp != owner {
			continue
		}
		if prior := newest[receipt.Path]; prior == nil || receipt.Ordinal > prior.Ordinal {
			clone := receipt
			newest[receipt.Path] = &clone
		}
	}
	sealed := map[string]bool{}
	for _, row := range records.rows {
		sealed[row.Path] = true
	}
	for path := range newest {
		if !sealed[path] {
			return nil, fmt.Errorf("fileversion: the write of %q of %q is outside the sealed rows of the plan: %w",
				path, records.requestOp, ErrSaveUnconfirmed)
		}
	}
	proved := []WriteReceipt{}
	changing := 0
	for _, row := range records.rows {
		if row.DesiredF == nil || sameFileState(row.ExpectedF, *row.DesiredF) {
			continue
		}
		changing++
		ask := newest[row.Path]
		if ask == nil {
			return nil, fmt.Errorf("fileversion: the changing row %d (%q) of %q has no write receipt: %w",
				changing, row.Path, records.requestOp, ErrSaveUnconfirmed)
		}
		if ask.Status != "verified" || ask.OwnerOp != owner || ask.Ordinal == 0 ||
			ask.Copy.Generation != records.prepared.OldG || ask.NewF == nil ||
			!sameFileState(*ask.NewF, *row.DesiredF) {
			return nil, fmt.Errorf("fileversion: the write of %q at the ordinal %d of %q is %q and does not prove the row: %w",
				ask.Path, ask.Ordinal, records.requestOp, ask.Status, ErrSaveUnconfirmed)
		}
		// A model switch consumed its writes under the consent's grant: the
		// intent of the write names the grant, and a write under another
		// grant than the one the consent proves proves nothing for it.
		if grant := records.prepared.Consent.ModelGrant; grant != nil && records.prepared.Consent.Principal == switchPrincipalModel {
			stored, ok := idx.receipts[receiptKey{writeOpID(owner, writePurposeIntent, ask.Ordinal), writePurposeIntent}]
			if !ok {
				return nil, fmt.Errorf("fileversion: the write of %q at the ordinal %d of %q holds no intent: %w",
					ask.Path, ask.Ordinal, records.requestOp, ErrSaveUnconfirmed)
			}
			var intent WriteIntentAsk
			if err := decodeCanonicalShape(stored.ask, &intent); err != nil {
				return nil, err
			}
			if intent.GrantID != grant.GrantID {
				return nil, fmt.Errorf("fileversion: the write of %q at the ordinal %d of %q was consumed under the grant %q, the consent's grant is %q: %w",
					ask.Path, ask.Ordinal, records.requestOp, intent.GrantID, grant.GrantID, ErrSaveUnconfirmed)
			}
		}
		proved = append(proved, receiptFromAsk(ask))
	}
	return proved, nil
}

// provedDirectedWrites proves the changing rows of a directed preparation
// from the newest verified receipt of each path, with the grant check a
// model switch needs.
func (idx *index) provedDirectedWrites(records *switchCommitRecords, owner OperationID) ([]WriteReceipt, error) {
	newest := map[string]*ActualWriteAsk{}
	sealed := map[string]bool{}
	for _, row := range records.rows {
		sealed[row.Path] = true
	}
	for _, stored := range idx.receipts {
		if stored.kind != writePurposeReceipt {
			continue
		}
		var receipt ActualWriteAsk
		if err := decodeCanonicalShape(stored.ask, &receipt); err != nil {
			return nil, err
		}
		if receipt.OwnerOp != owner {
			continue
		}
		if prior := newest[receipt.Path]; prior == nil || receipt.Ordinal > prior.Ordinal {
			clone := receipt
			newest[receipt.Path] = &clone
		}
	}
	for path := range newest {
		if !sealed[path] {
			return nil, fmt.Errorf("fileversion: the write of %q of %q is outside the sealed rows of the plan: %w",
				path, records.requestOp, ErrSaveUnconfirmed)
		}
	}
	proved := []WriteReceipt{}
	changing := 0
	for _, row := range records.rows {
		if row.DesiredF == nil || sameFileState(row.ExpectedF, *row.DesiredF) {
			continue
		}
		changing++
		ask := newest[row.Path]
		if ask == nil {
			return nil, fmt.Errorf("fileversion: the changing row %d (%q) of %q has no write receipt: %w",
				changing, row.Path, records.requestOp, ErrSaveUnconfirmed)
		}
		if ask.Status != "verified" || ask.Ordinal == 0 ||
			ask.Copy.Generation != records.prepared.OldG || ask.NewF == nil ||
			!sameFileState(*ask.NewF, *row.DesiredF) {
			return nil, fmt.Errorf("fileversion: the write of %q at the ordinal %d of %q is %q and does not prove the row: %w",
				ask.Path, ask.Ordinal, records.requestOp, ask.Status, ErrSaveUnconfirmed)
		}
		if grant := records.prepared.Consent.ModelGrant; grant != nil && records.prepared.Consent.Principal == switchPrincipalModel {
			stored, ok := idx.receipts[receiptKey{writeOpID(owner, writePurposeIntent, ask.Ordinal), writePurposeIntent}]
			if !ok {
				return nil, fmt.Errorf("fileversion: the write of %q at the ordinal %d of %q holds no intent: %w",
					ask.Path, ask.Ordinal, records.requestOp, ErrSaveUnconfirmed)
			}
			var intent WriteIntentAsk
			if err := decodeCanonicalShape(stored.ask, &intent); err != nil {
				return nil, err
			}
			if intent.GrantID != grant.GrantID {
				return nil, fmt.Errorf("fileversion: the write of %q at the ordinal %d of %q was consumed under the grant %q, the consent's grant is %q: %w",
					ask.Path, ask.Ordinal, records.requestOp, intent.GrantID, grant.GrantID, ErrSaveUnconfirmed)
			}
		}
		proved = append(proved, receiptFromAsk(ask))
	}
	return proved, nil
}

// checkSwitchCommitWrites checks that the plan and the application the
// caller hands over are the sealed plan of the preparation, and that the
// receipts it claims are the receipts the log holds. It returns the proved
// receipts.
func (idx *index) checkSwitchCommitWrites(req SwitchCommitRequest, records *switchCommitRecords) ([]WriteReceipt, error) {
	sealed, err := encodeCanonical(records.rows)
	if err != nil {
		return nil, err
	}
	for _, claimed := range [][]PlanRow{req.Plan.Rows, req.Apply.Rows} {
		got, err := encodeCanonical(claimed)
		if err != nil {
			return nil, err
		}
		if string(sealed) != string(got) {
			return nil, fmt.Errorf("fileversion: the rows of %q are not the sealed rows of its preparation: %w",
				req.Plan.Operation, ErrApprovalStale)
		}
	}
	proved, err := idx.provedSwitchWrites(records)
	if err != nil {
		return nil, err
	}
	if len(req.Writes) != len(proved) {
		return nil, fmt.Errorf("fileversion: the materialization of %q proved %d writes and the caller claims %d: %w",
			req.Plan.Operation, len(proved), len(req.Writes), ErrSaveUnconfirmed)
	}
	for i := range proved {
		if err := sameCanonical(&proved[i], &req.Writes[i], "write receipt"); err != nil {
			return nil, fmt.Errorf("fileversion: the write %d of %q: %v: %w", i+1, req.Plan.Operation, err, ErrSaveUnconfirmed)
		}
	}
	return proved, nil
}

// checkSwitchGenerationDrained refuses a switch while a writer of the old
// generation is still running. The attempts whose load the commit carries
// ended: their receipt is the evidence, and the frame retires them.
func (idx *index) checkSwitchGenerationDrained(copyState *copyState, loads []ProgramLoad) error {
	proved := map[string]bool{}
	for _, load := range loads {
		proved[load.Credential.CredentialID] = true
	}
	for _, credential := range idx.copyCredentials(copyState) {
		attempt := credential.attempt
		if !attempt.consumed || attempt.retired || attempt.verified != "" ||
			proved[credential.credential.CredentialID] {
			continue
		}
		return fmt.Errorf("fileversion: the credential %q of the old generation is still running: %w",
			credential.credential.CredentialID, ErrInvalid)
	}
	return nil
}

// checkSwitchCommitLoad checks the evidence of the resident load against the
// requirement of the preparation.
//
// A preparation that requires a load commits only with the evidence of that
// load: the intent the evidence names is the one the preparation authorized,
// the credential was redeemed or the live status proved the target, and the
// tree the program holds is the one the requirement names. A preparation
// that requires nothing commits with no evidence.
func (idx *index) checkSwitchCommitLoad(req SwitchCommitRequest, records *switchCommitRecords, loads *[]ProgramLoad) error {
	requirement := records.prepared.ProgramRequirement
	switch {
	case requirement == nil && req.Load != nil:
		return fmt.Errorf("fileversion: the preparation of %q requires no program load: %w", req.Plan.Operation, ErrInvalid)
	case requirement != nil && req.Load == nil:
		return fmt.Errorf("fileversion: the preparation of %q requires the load %q and the commit carries none: %w",
			req.Plan.Operation, requirement.OperationID, ErrLoadUnconfirmed)
	case requirement == nil:
		return nil
	}
	if req.Load.Receipt == nil && req.Load.Status == nil {
		return fmt.Errorf("fileversion: the load carries neither a receipt nor a live status: %w", ErrLoadUnconfirmed)
	}
	intent, intentOp, err := idx.loadIntentOf(req.Load.Load, req.Apply.PreparedRef)
	if err != nil {
		return err
	}
	if err := checkLoadAnswers(intent, intentOp, req.Load.Load, requirement, idx); err != nil {
		return err
	}
	if err := checkLoadReport(req.Load); err != nil {
		return err
	}
	*loads = []ProgramLoad{req.Load.Load}
	return nil
}

// checkLoadReport verifies the report of a load against its evidence.
//
// The published bytes are the receipt of a completed load, or the live
// status that proved an already open target. The report answers the
// credential and the verified tree of the evidence, and the structures the
// caller holds are those bytes: a self-consistent content ID over other
// bytes, a failed load or the status of another attempt prove nothing.
func checkLoadReport(evidence *LoadEvidence) error {
	load := evidence.Load
	switch load.Method {
	case programLoadLoaded:
		receipt, err := decodeLoadReceipt(evidence.Blob)
		if err != nil {
			return fmt.Errorf("fileversion: the load report does not decode as a receipt: %w", ErrLoadUnconfirmed)
		}
		checked, err := checkLoadReceipt(receipt, load.Credential, load.VerifiedTree)
		if err != nil {
			return fmt.Errorf("fileversion: the load report: %w", err)
		}
		if evidence.Receipt == nil {
			return fmt.Errorf("fileversion: the load evidence holds no receipt: %w", ErrLoadUnconfirmed)
		}
		if err := sameCanonical(evidence.Receipt, &checked, "receipt"); err != nil {
			return fmt.Errorf("fileversion: %v: %w", err, ErrLoadUnconfirmed)
		}
		if load.InstanceStateRevision != receipt.InstanceStateRevision {
			return fmt.Errorf("fileversion: the load names the instance state revision %d, its receipt %d: %w",
				load.InstanceStateRevision, receipt.InstanceStateRevision, ErrLoadUnconfirmed)
		}
	case programLoadAlreadyOpen:
		credential := load.Credential
		var status ProgramStatus
		if err := decodeCanonicalShape(evidence.Blob, &status); err != nil {
			return fmt.Errorf("fileversion: the load report does not decode as a live status: %w", ErrLoadUnconfirmed)
		}
		query := ProgramQuery{
			InstanceID: credential.Program.InstanceID, EngineeringProjectID: credential.Program.EngineeringProjectID,
			AttemptOp: credential.OperationID, CredentialID: credential.CredentialID,
		}
		if err := CheckProgramStatus(status, query); err != nil {
			return fmt.Errorf("fileversion: the load report: %w: %w", err, ErrLoadUnconfirmed)
		}
		if status.OperationID != credential.OperationID || status.OpenedHash != load.VerifiedTree ||
			status.HasUnsavedChanges || status.InstanceStateRevision != load.InstanceStateRevision {
			return fmt.Errorf("fileversion: the live status does not prove the target of the load: %w", ErrLoadUnconfirmed)
		}
		if evidence.Status == nil {
			return fmt.Errorf("fileversion: the load evidence holds no live status: %w", ErrLoadUnconfirmed)
		}
		if err := sameCanonical(evidence.Status, &status, "status"); err != nil {
			return fmt.Errorf("fileversion: %v: %w", err, ErrLoadUnconfirmed)
		}
	default:
		return fmt.Errorf("fileversion: the load names the method %q: %w", load.Method, ErrInvalid)
	}
	return nil
}

// loadIntentOf reads the load intent an evidence names and checks that it
// answers the preparation. It returns the intent and the operation it was
// written under.
func (idx *index) loadIntentOf(load ProgramLoad, preparedRef RecordRef) (*LoadIntentAsk, string, error) {
	info, err := idx.resolveRef(load.IntentRef)
	if err != nil {
		return nil, "", fmt.Errorf("fileversion: the load intent of the switch does not resolve: %w", err)
	}
	if info.Kind != "load_intent" {
		return nil, "", fmt.Errorf("fileversion: the load evidence names a %s record: %w", info.Kind, ErrInvalid)
	}
	var intent LoadIntentAsk
	if err := idx.receiptInto(info.Op, info.Step, &intent, nil); err != nil {
		return nil, "", err
	}
	if intent.RestoreRef != preparedRef || !sameProgramIdentity(intent.Credential, load.Credential) {
		return nil, "", fmt.Errorf("fileversion: the load intent %q answers another preparation or another attempt: %w",
			info.Op, ErrProgramIdentityMismatch)
	}
	return &intent, info.Op, nil
}

// checkLoadAnswers checks a load evidence against the intent it names, the
// requirement it answers and the redemption of its credential.
func checkLoadAnswers(intent *LoadIntentAsk, intentOp string, load ProgramLoad, requirement *ProgramRequirement, idx *index) error {
	if intent.AttemptOp != load.Credential.OperationID {
		return fmt.Errorf("fileversion: the load names the attempt %q, the intent issued %q: %w",
			load.Credential.OperationID, intent.AttemptOp, ErrProgramIdentityMismatch)
	}
	if requirement != nil {
		if intentOp != string(requirement.OperationID) {
			return fmt.Errorf("fileversion: the load names the intent %q, the preparation requires %q: %w",
				intentOp, requirement.OperationID, ErrProgramIdentityMismatch)
		}
		program := load.Credential.Program
		if requirement.Target != program.InstanceID && requirement.Target != program.EngineeringProjectID {
			return fmt.Errorf("fileversion: the load answers the target %q, the preparation requires %q: %w",
				program.InstanceID, requirement.Target, ErrProgramIdentityMismatch)
		}
	}
	if intent.ExpectedTree != load.VerifiedTree {
		return fmt.Errorf("fileversion: the load holds the tree %q, the intent names %q: %w",
			load.VerifiedTree, intent.ExpectedTree, ErrLoadUnconfirmed)
	}
	// The fields the load adds to the credential are pinned by its intent.
	if load.Credential.TargetNode == nil || *load.Credential.TargetNode != intent.TargetV.NodeID ||
		load.Credential.ExpectedHash != intent.ExpectedTree {
		return fmt.Errorf("fileversion: the credential of the load names another target or another tree than its intent: %w",
			ErrProgramIdentityMismatch)
	}
	if !validRecordHash(load.ReceiptOrStatusBlob) {
		return fmt.Errorf("fileversion: the load report %q is not a content ID: %w", load.ReceiptOrStatusBlob, ErrInvalid)
	}
	_, consumed := idx.ext.consumed[load.Credential.CredentialID]
	switch load.Method {
	case programLoadLoaded:
		if !consumed {
			return fmt.Errorf("fileversion: the credential %q of the load was not redeemed: %w",
				load.Credential.CredentialID, ErrLoadUnconfirmed)
		}
	case programLoadAlreadyOpen:
		if consumed {
			return fmt.Errorf("fileversion: the credential %q of an already open target was redeemed: %w",
				load.Credential.CredentialID, ErrLoadUnconfirmed)
		}
	default:
		return fmt.Errorf("fileversion: the load names the method %q: %w", load.Method, ErrInvalid)
	}
	return nil
}

// switchReceiptSetDigest digests the receipts of the writes of a switch.
func switchReceiptSetDigest(writes []WriteReceipt) string {
	names := make([]string, 0, len(writes))
	for _, write := range writes {
		names = append(names, string(write.Operation)+"\x00"+fmt.Sprint(write.Ordinal)+"\x00"+write.Status)
	}
	slices.Sort(names)
	digest := sha256.New()
	for _, name := range names {
		writeLengthPrefixed(digest, []byte(name))
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// checkNoticeAssignment refuses a notice whose lookup code another notice
// of the project already assigned to another operation, and a second notice
// for a generation of the copy.
func (idx *index) checkNoticeAssignment(item *OutboxItem) error {
	lookup, err := switchLookupCode(idx.projectName(), item.OperationID)
	if err != nil {
		return err
	}
	prior, err := idx.priorNotices()
	if err != nil {
		return err
	}
	for _, other := range prior {
		if other.OperationID == item.OperationID {
			continue
		}
		otherLookup, err := switchLookupCode(idx.projectName(), other.OperationID)
		if err != nil {
			return err
		}
		if otherLookup == lookup {
			return fmt.Errorf("fileversion: the lookup code of the switch %q is already assigned to %q: %w",
				item.OperationID, other.OperationID, ErrOperationMismatch)
		}
	}
	return idx.checkOneNoticePerGeneration(item, prior)
}

// checkOneNoticePerGeneration refuses a second notice for a generation of a
// copy: the queue of a copy holds at most one item per generation.
func (idx *index) checkOneNoticePerGeneration(item *OutboxItem, prior []OutboxItem) error {
	for _, other := range prior {
		if other.CopyID == item.CopyID && other.Generation == item.Generation &&
			other.NotificationID != item.NotificationID {
			return fmt.Errorf("fileversion: the copy %q already holds a notice %q for the generation %d: %w",
				item.CopyID, other.NotificationID, item.Generation, ErrInvalid)
		}
	}
	return nil
}

// priorNotices lists the notices the bind records of the log queued.
func (idx *index) priorNotices() ([]OutboxItem, error) {
	var out []OutboxItem
	for _, stored := range idx.receipts {
		switch stored.kind {
		case "bind":
			var ask BindAsk
			if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
				return nil, err
			}
			if ask.Effect.Outbox != nil {
				out = append(out, *ask.Effect.Outbox)
			}
		case "switch_commit":
			var ask SwitchCommitAsk
			if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
				return nil, err
			}
			if ask.Bind.Outbox != nil {
				out = append(out, *ask.Bind.Outbox)
			}
		case "applied":
			var ask AppliedAsk
			if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
				return nil, err
			}
			if ask.Outbox != nil {
				out = append(out, *ask.Outbox)
			}
		}
	}
	return out, nil
}

// projectName returns the project the ledger was opened for.
func (idx *index) projectName() string {
	for _, stored := range idx.receipts {
		if stored.kind != "project_open" {
			continue
		}
		var ask ProjectOpenAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err == nil {
			return ask.Project
		}
	}
	return ""
}

// switchLookupCode is the operation lookup code of a notice: the SHA-256 of
// the length-prefixed project and operation identifiers, in lowercase hex.
func switchLookupCode(project string, op OperationID) (string, error) {
	if !op.Valid() {
		return "", fmt.Errorf("fileversion: the notice names no operation: %w", ErrInvalid)
	}
	digest := sha256.New()
	writeLengthPrefixed(digest, []byte(project))
	writeLengthPrefixed(digest, []byte(op))
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// switchNoticeKey is the idempotency key of a notice: "fv1:" and the hex
// SHA-256 of the length-prefixed project, namespace, thread and notification
// identifiers.
func switchNoticeKey(project string, thread ThreadRef, notificationID string) string {
	digest := sha256.New()
	writeLengthPrefixed(digest, []byte(project))
	writeLengthPrefixed(digest, []byte(thread.StoreNamespace))
	writeLengthPrefixed(digest, []byte(thread.ThreadID))
	writeLengthPrefixed(digest, []byte(notificationID))
	return "fv1:" + hex.EncodeToString(digest.Sum(nil))
}

// noticeCode renders a value as six digits of the short alphabet. A value
// that does not fit is refused: the code is never truncated.
func noticeCode(value uint64) (string, error) {
	if value > noticeCodeMax {
		return "", fmt.Errorf("fileversion: the value %d does not fit six digits of the short alphabet: %w",
			value, ErrShortIDExhausted)
	}
	return shortRender(value, 6), nil
}

// RenderSwitchNotice renders the fact line of a switch from the facts of
// its notice.
//
// Template version 1 is "历史操作 {n}：副本 {d} 在代数 {g} 从线 {A} 切到
// {B}，目标节点 {v}，变更 {k} 项。": n is the lookup code of the operation,
// d, g, A, B and v are six digits of the short alphabet, and k is the
// decimal count of the changed items. A value that does not fit is refused.
// The tool result of a model switch uses the same renderer.
func RenderSwitchNotice(project string, copyCode uint64, item OutboxItem) (string, error) {
	return renderSwitchNotice(project, copyCode, &item)
}

// renderSwitchNotice renders the notice of template version 1.
func renderSwitchNotice(project string, copyCode uint64, item *OutboxItem) (string, error) {
	if item.TemplateVersion != switchNoticeTemplate {
		return "", fmt.Errorf("fileversion: the notice names the template version %d: %w",
			item.TemplateVersion, ErrUnsupportedFormat)
	}
	lookup, err := switchLookupCode(project, item.OperationID)
	if err != nil {
		return "", err
	}
	codes := make([]string, 5)
	for i, value := range []uint64{copyCode, item.Generation, uint64(item.OldLine), uint64(item.NewLine), uint64(item.TargetNode)} {
		if codes[i], err = noticeCode(value); err != nil {
			return "", err
		}
	}
	if item.ChangedCount < 0 || item.ChangedCount > math.MaxUint32 {
		return "", fmt.Errorf("fileversion: the notice counts %d changed items, past the bound of a uint32: %w",
			item.ChangedCount, ErrOutputLimit)
	}
	text := fmt.Sprintf("历史操作 %s：副本 %s 在代数 %s 从线 %s 切到 %s，目标节点 %s，变更 %d 项。",
		lookup, codes[0], codes[1], codes[2], codes[3], codes[4], item.ChangedCount)
	if len(text) > maxSwitchNoticeBytes {
		return "", fmt.Errorf("fileversion: the notice renders to %d bytes, past the bound of %d: %w",
			len(text), maxSwitchNoticeBytes, ErrOutputLimit)
	}
	return text, nil
}

// planSwitchCommit lands a switch: it applies the line effect, installs the
// result, moves the copy and the expectation of its thread, grows the
// generation, transfers the duty, retires the credentials of the old
// generation, finishes the decision, installs the evidence of the load and
// queues the notice in one frame.
//
// Every fact the frame states is checked against the records it names: the
// preparation, the request, the saved source, the thread expectation, the
// line and its head, the duty, the conflict, the load intent and the copy.
// The notice is rendered again from its facts and compared with its bytes.
// The pending holders of the operation give way to the live references of
// the commit.
func (idx *index) planSwitchCommit(r record, ask *SwitchCommitAsk, out *SwitchCommitOut) (recordRefs, func(), error) {
	records, err := idx.readSwitchCommitRecords(ask.PreparedRef)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if operationCancelled(idx, OperationID(records.requestOp)) {
		return recordRefs{}, nil, fmt.Errorf("the request %q of the switch was cancelled: %w", records.requestOp, ErrBranchCancelled)
	}
	prepared := &records.prepared
	copyState, ok := idx.ext.copies[ask.Bind.CopyID]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("the copy %q is not registered", ask.Bind.CopyID)
	}
	if prepared.SourceC.CopyID != ask.Bind.CopyID || ask.Bind.OldGeneration == nil ||
		*ask.Bind.OldGeneration != prepared.OldG || prepared.OldG != copyState.Generation {
		return recordRefs{}, nil, fmt.Errorf("the binding does not start where the preparation left the copy")
	}
	if ask.Bind.NewGeneration != prepared.NewG || out.Generation != prepared.NewG || out.Generation != copyState.Generation+1 {
		return recordRefs{}, nil, fmt.Errorf("the generation %d does not follow %d", out.Generation, copyState.Generation)
	}
	if ask.EndCheck.Seal != prepared.Seal || ask.EndCheck.Direction != "forward" ||
		!validRecordHash(ask.EndCheck.ObservationTree) {
		return recordRefs{}, nil, fmt.Errorf("the end check does not name the seal, the direction and the final state of the preparation")
	}
	// The copy still shows the version the request recorded, and the
	// thread still expects it.
	if ask.Bind.OldV == nil || *ask.Bind.OldV != records.request.Base.Version ||
		*ask.Bind.OldV != (VersionRef{LineID: copyState.Line, NodeID: copyState.Node}) {
		return recordRefs{}, nil, fmt.Errorf("the binding starts at %v, the request recorded %v and the copy shows %v",
			ask.Bind.OldV, records.request.Base.Version, VersionRef{LineID: copyState.Line, NodeID: copyState.Node})
	}
	actor := prepared.Consent.ActorT
	if ask.Bind.Thread != records.request.Base.Thread || (actor != (ThreadRef{}) && ask.Bind.Thread != actor) {
		return recordRefs{}, nil, fmt.Errorf("the binding moves another thread than the request")
	}
	if ask.Bind.ExpectedBefore == nil || *ask.Bind.ExpectedBefore != idx.ext.threads[threadKey(ask.Bind.Thread)] {
		return recordRefs{}, nil, fmt.Errorf("the expectation before the binding does not hold")
	}
	if ask.Bind.OldR == nil || ask.Bind.OldR.RegistrationID != copyState.Registration.RegistrationID ||
		ask.Bind.NewR != copyState.Registration {
		return recordRefs{}, nil, fmt.Errorf("the binding moves the copy to another root")
	}
	route, err := idx.routeSwitchReserved(prepared, records.requestOp, records.reserved.SpareLine)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if err := sameCanonical(&route.effect, &ask.LineEffect, "line effect"); err != nil {
		return recordRefs{}, nil, err
	}
	if err := sameCanonical(&route.image, &ask.VisibleI, "result image"); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.ResultNode != route.result || out.Node != route.result || out.Line != route.line ||
		ask.Bind.NewV != (VersionRef{LineID: route.line, NodeID: route.result}) ||
		ask.Bind.ExpectedAfter != (Expectation{
			CopyID: copyState.CopyID, ExpectedLine: route.line,
			ExpectedGeneration: out.Generation, AnchorNode: route.result,
		}) {
		return recordRefs{}, nil, fmt.Errorf("the commit does not land the line, the node and the expectation of its route")
	}
	if (len(out.NewNodes) == 1 && out.NewNodes[0] == route.result) != route.newNode || len(out.NewNodes) > 1 {
		return recordRefs{}, nil, fmt.Errorf("the nodes the commit allocates are not the node it installs")
	}
	if (len(out.NewLines) == 1 && out.NewLines[0] == route.line) != (route.effect.Kind == switchLineCreate) || len(out.NewLines) > 1 {
		return recordRefs{}, nil, fmt.Errorf("the lines the commit allocates are not the line it installs")
	}
	if ask.Bind.NewAttachment != route.attached || ask.Bind.OldAttachment != idx.attachmentOf(copyState) {
		return recordRefs{}, nil, fmt.Errorf("the attachments do not name the nodes the copy shows")
	}
	if ask.Bind.DutyEffect == nil || ask.Bind.DutyEffect.Obligation != records.saved.Obligation {
		return recordRefs{}, nil, fmt.Errorf("the commit transfers no duty of the switch")
	}
	duty, ok := idx.ext.obligations[string(ask.Bind.DutyEffect.Obligation)]
	if !ok || duty.Finished {
		return recordRefs{}, nil, fmt.Errorf("the duty %q of the switch is not open", ask.Bind.DutyEffect.Obligation)
	}
	oldCopy := CopyState{
		CopyID: copyState.CopyID, RegistrationID: copyState.Registration.RegistrationID,
		Generation: copyState.Generation,
	}
	if ask.Bind.DutyEffect.OldC != oldCopy || ask.Bind.DutyEffect.NewC.Generation != out.Generation ||
		ask.Bind.DutyEffect.NewC.CopyID != copyState.CopyID ||
		ask.Bind.DutyEffect.NewC.RegistrationID != copyState.Registration.RegistrationID {
		return recordRefs{}, nil, fmt.Errorf("the duty does not move from the old copy state to the new one")
	}
	if ask.Bind.DutyEffect.OldSaveOp == nil || *ask.Bind.DutyEffect.OldSaveOp != records.saved.SaveOp {
		return recordRefs{}, nil, fmt.Errorf("the duty does not name the save operation it owed")
	}
	// The decision is the one the preparation applied, decision for
	// decision; a switch that answers a conflict finishes exactly that
	// decision, and its conflict closes with it.
	if ask.Bind.DecisionID != prepared.Consent.DecisionID {
		return recordRefs{}, nil, fmt.Errorf("the commit names the decision %q, the preparation applied %q",
			ask.Bind.DecisionID, prepared.Consent.DecisionID)
	}
	conflictOp, decisionOp := "", ""
	if prepared.ConflictRef != nil {
		if ask.Bind.DecisionFinish == nil {
			return recordRefs{}, nil, fmt.Errorf("the switch answers a conflict and finishes no decision")
		}
		var finish *DecisionFinish
		if finish, conflictOp, decisionOp, err = idx.decisionFinishOf(prepared, records.saved.Obligation, ask.Bind.DecisionFinish.DecisionID); err != nil {
			return recordRefs{}, nil, err
		}
		if !sameDecisionFinish(finish, ask.Bind.DecisionFinish) {
			return recordRefs{}, nil, fmt.Errorf("the completion names another duty or conflict than the one the switch answers")
		}
	} else if ask.Bind.DecisionFinish != nil {
		return recordRefs{}, nil, fmt.Errorf("the switch answers no conflict and finishes a decision")
	}
	if err := idx.checkCommitLoads(ask, prepared); err != nil {
		return recordRefs{}, nil, err
	}
	// The writes of the materialization are proved from the log, and the
	// end check digests exactly those receipts.
	proved, err := idx.provedSwitchWrites(records)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if ask.EndCheck.ReceiptSetDigest != switchReceiptSetDigest(proved) {
		return recordRefs{}, nil, fmt.Errorf("the end check digests other receipts than the log holds for the preparation")
	}
	// Only the owner of a UI switch is told; only a model switch carries a
	// direct request, and it is the one the consent's grant and call name.
	if (ask.Bind.Outbox != nil) != (prepared.Consent.Principal == switchPrincipalUI) {
		return recordRefs{}, nil, fmt.Errorf("only a UI switch queues a notice")
	}
	if (ask.Bind.GuardQ != nil) != (prepared.Consent.Principal == switchPrincipalModel) {
		return recordRefs{}, nil, fmt.Errorf("only a model switch binds a direct request")
	}
	if ask.Bind.GuardQ != nil {
		if ask.Bind.GuardQ.Thread != ask.Bind.Thread || ask.Bind.GuardQ.HostRunNo != duty.RunNo {
			return recordRefs{}, nil, fmt.Errorf("the direct request belongs to another thread or another run than the duty")
		}
		if prepared.Consent.ModelGrant == nil || prepared.Consent.Call == nil {
			return recordRefs{}, nil, fmt.Errorf("the model preparation carries no grant or no call")
		}
		if err := checkGuardTuple(*ask.Bind.GuardQ, prepared.Consent.ModelGrant.Request, prepared.Consent.Call.Request); err != nil {
			return recordRefs{}, nil, err
		}
	}
	if err := idx.checkCommitOutbox(ask, out, records, copyState, proved); err != nil {
		return recordRefs{}, nil, err
	}
	var origin *NodeID
	if ask.VisibleI.Origin != nil {
		origin = &ask.VisibleI.Origin.NodeID
	}
	refs := recordRefs{
		Nodes: compactNodes(ask.ResultNode, prepared.P, route.target, valueNode(origin)),
		Objects: slices.Concat(nodeImageRoots(&ask.VisibleI), rootHash(ask.EndCheck.ObservationTree),
			loadBlobs(ask.Bind.ProgramLoads)),
	}
	if ask.Bind.Outbox != nil {
		refs.Extra = append(refs.Extra, holderRefs{
			Key:  outboxHolderKey(ask.Bind.Outbox.NotificationID),
			Refs: recordRefs{Nodes: []NodeID{ask.Bind.Outbox.TargetNode}},
		})
	}
	revoke := idx.copyCredentialIDs(copyState)
	released := idx.switchReleaseOps(records, []holderKey{
		{Op: conflictOp, Kind: "head_conflict"},
		{Op: decisionOp, Kind: "conflict_decision"},
	}, ask.Bind.ProgramLoads)
	tree, err := parseHash(ask.VisibleI.Tree)
	if err != nil {
		return recordRefs{}, nil, err
	}
	return refs, func() {
		// The line effect and the result.
		if route.newNode {
			desc, _ := captureDesc(ask.VisibleI.DescriptionBy, ask.VisibleI.DescriptionText)
			state := &indexNodeState{NodeInfo: NodeInfo{
				ID: route.result, Parent: ask.VisibleI.Parent, Line: route.line,
				Named: ask.VisibleI.Named, Created: time.Unix(0, out.AtUTCns).UTC(),
			}}
			if ask.VisibleI.Origin != nil {
				state.Origin = Origin{From: ask.VisibleI.Origin.NodeID, Paths: slices.Clone(ask.VisibleI.Origin.Paths)}
			}
			state.root = tree
			state.addRevision(r.Seq, desc)
			idx.nextNode++
			idx.nodes[state.ID] = state
		}
		switch route.effect.Kind {
		case switchLineCreate:
			idx.lines[route.line] = LineInfo{ID: route.line, Name: route.effect.Name, Head: route.result}
			idx.nextLine++
			idx.names[route.effect.Name] = route.line
		case switchLineAdvance:
			line := idx.lines[route.line]
			line.Head = route.result
			idx.lines[route.line] = line
		}
		// The copy and the expectation of its thread.
		copyState.Generation = out.Generation
		copyState.Registration = ask.Bind.NewR
		copyState.Line = ask.Bind.NewV.LineID
		copyState.Node = ask.Bind.NewV.NodeID
		idx.ext.threads[threadKey(ask.Bind.Thread)] = ask.Bind.ExpectedAfter
		// The duty continues in the new generation; its file side is the
		// switch frame.
		duty.Copy = ask.Bind.DutyEffect.NewC
		duty.Switched = true
		if ask.Bind.DutyEffect.NewSaveOp != nil {
			duty.SaveOp = *ask.Bind.DutyEffect.NewSaveOp
		}
		// The decision is finished: the conflict closes.
		if ask.Bind.DecisionFinish != nil {
			delete(idx.ext.conflicts, ask.Bind.DecisionFinish.ConflictID)
		}
		// The evidence of the load is installed with the binding.
		newCopy := CopyState{
			CopyID: copyState.CopyID, RegistrationID: copyState.Registration.RegistrationID,
			Generation: out.Generation,
		}
		for _, load := range ask.Bind.ProgramLoads {
			program := idx.ext.programs[load.Credential.Program.InstanceID]
			if program == nil {
				continue
			}
			program.Copy = newCopy
			program.PairedNode = idx.loadTargetOf(load)
			program.PairedTree = load.VerifiedTree
			program.State = ask.Bind.ResidentAfter
			program.ResidentLoaded = true
		}
		// The credentials of the old generation never start an attempt
		// again.
		for _, id := range revoke {
			idx.ext.retired[id] = r.Op
		}
		// The pending pins of the operation give way to the live
		// references of the commit.
		for _, key := range released {
			idx.releaseHolderOf(key)
		}
		if stage, ok := idx.ext.switches[records.requestOp]; ok {
			stage.Stage = "committed"
		}
		idx.addHolder(r.Op, "switch_commit", r.Seq, refs, "the commit holds the result, the saved source and the target")
	}, nil
}

// switchReleaseOps lists the pending holders of a switch its commit ends:
// the preparation, the request, the decision it finished, the load intent
// with the start that redeemed it, the stop proof of the writers and the
// write intents of the materialization, whose receipts are durable.
func (idx *index) switchReleaseOps(records *switchCommitRecords, decisionOps []holderKey, loads []ProgramLoad) []holderKey {
	released := []holderKey{
		{Op: records.preparedOp, Kind: "restore_prepared"},
		{Op: records.requestOp, Kind: "switch_request"},
	}
	for _, stop := range idx.stopsOf(records.preparedOp) {
		released = append(released, holderKey{Op: stop, Kind: "stopped"})
	}
	released = append(released, decisionOps...)
	for _, direction := range idx.directionsOfPreparation(records.preparedOp) {
		released = append(released, holderKey{Op: direction, Kind: "restore_direction"})
	}
	for _, load := range loads {
		released = append(released, holderKey{Op: load.IntentRef.Op, Kind: "load_intent"})
		for _, start := range idx.startsOf(string(load.IntentRef.Op)) {
			released = append(released, holderKey{Op: start, Kind: "program_start"})
		}
	}
	for _, stored := range idx.receipts {
		if stored.kind != writePurposeReceipt {
			continue
		}
		var receipt ActualWriteAsk
		if err := decodeCanonicalShape(stored.ask, &receipt); err != nil {
			continue
		}
		if receipt.OwnerOp != OperationID(records.preparedOp) {
			continue
		}
		released = append(released, holderKey{Op: writeOpID(receipt.OwnerOp, writePurposeIntent, receipt.Ordinal), Kind: writePurposeIntent})
	}
	return released
}

// decodeLoadReceipt reads the canonical bytes of a load receipt. The
// receipt embeds its program receipt, and the canonical encoder writes the
// embedded value under its own name, so the bytes are read through the
// shape they were written in and read back only when they encode to the
// same bytes again.
func decodeLoadReceipt(data []byte) (LoadReceipt, error) {
	var shaped struct {
		HasUnsavedChanges bool
		OpenedHash        string
		OperationState    string
		ProgramReceipt    ProgramReceipt
	}
	if err := json.Unmarshal(data, &shaped); err != nil {
		return LoadReceipt{}, err
	}
	receipt := LoadReceipt{
		ProgramReceipt:    shaped.ProgramReceipt,
		OpenedHash:        shaped.OpenedHash,
		HasUnsavedChanges: shaped.HasUnsavedChanges,
		OperationState:    shaped.OperationState,
	}
	want, err := encodeCanonical(&receipt)
	if err != nil || !bytes.Equal(data, want) {
		return LoadReceipt{}, fmt.Errorf("fileversion: the load report is not the canonical bytes of a receipt: %w", ErrLoadUnconfirmed)
	}
	return receipt, nil
}

// sameCanonical reports whether two values encode to the same canonical
// bytes.
func sameCanonical(want, got any, what string) error {
	a, err := encodeCanonical(want)
	if err != nil {
		return err
	}
	b, err := encodeCanonical(got)
	if err != nil {
		return err
	}
	if string(a) != string(b) {
		return fmt.Errorf("the commit names another %s than its route installs", what)
	}
	return nil
}

// loadBlobs lists the report objects the loads root.
func loadBlobs(loads []ProgramLoad) []string {
	names := make([]string, 0, len(loads))
	for _, load := range loads {
		names = append(names, load.ReceiptOrStatusBlob)
	}
	return names
}

// checkCommitLoads checks the load evidence of a frame against the
// requirement of its preparation.
func (idx *index) checkCommitLoads(ask *SwitchCommitAsk, prepared *RestorePreparedAsk) error {
	requirement := prepared.ProgramRequirement
	if requirement == nil {
		if len(ask.Bind.ProgramLoads) != 0 || ask.Bind.ResidentAfter != "" {
			return fmt.Errorf("the preparation requires no load and the commit carries one")
		}
		return nil
	}
	if len(ask.Bind.ProgramLoads) != 1 || ask.Bind.ResidentAfter != programStateClean {
		return fmt.Errorf("the preparation requires one load and the commit carries %d", len(ask.Bind.ProgramLoads))
	}
	load := ask.Bind.ProgramLoads[0]
	intent, intentOp, err := idx.loadIntentOf(load, ask.PreparedRef)
	if err != nil {
		return err
	}
	if err := checkLoadAnswers(intent, intentOp, load, requirement, idx); err != nil {
		return err
	}
	if ask.LoadRef == nil || *ask.LoadRef != load.IntentRef {
		return fmt.Errorf("the commit names another load proof than its load")
	}
	return nil
}

// loadTargetOf returns the node the target of a load was.
func (idx *index) loadTargetOf(load ProgramLoad) NodeID {
	info, err := idx.resolveRef(load.IntentRef)
	if err != nil {
		return 0
	}
	var intent LoadIntentAsk
	if err := idx.receiptInto(info.Op, info.Step, &intent, nil); err != nil {
		return 0
	}
	return intent.TargetV.NodeID
}

// checkCommitOutbox checks the notice of a frame against the binding it is
// stored in and against the facts the records hold: the selected node is
// the target of the preparation and the count is the number of writes the
// log proves.
func (idx *index) checkCommitOutbox(ask *SwitchCommitAsk, out *SwitchCommitOut, records *switchCommitRecords,
	copyState *copyState, proved []WriteReceipt) error {
	item := ask.Bind.Outbox
	if item == nil {
		return nil
	}
	if item.OperationID != OperationID(records.requestOp) || item.Thread != ask.Bind.Thread || item.CopyID != ask.Bind.CopyID ||
		item.Generation != out.Generation || ask.Bind.OldV == nil || item.OldLine != ask.Bind.OldV.LineID ||
		item.NewLine != ask.Bind.NewV.LineID || item.TargetNode == 0 {
		return fmt.Errorf("the notice does not name the binding it is stored in")
	}
	if item.TargetNode != records.prepared.TargetV.NodeID {
		return fmt.Errorf("the notice names the target %v, the preparation selected %v",
			item.TargetNode, records.prepared.TargetV.NodeID)
	}
	if item.ChangedCount != int64(len(proved)) {
		return fmt.Errorf("the notice counts %d changed items, the log proves %d writes", item.ChangedCount, len(proved))
	}
	if item.NotificationID != string(ChildOperationID(item.OperationID, "ui-notice", 0)) {
		return fmt.Errorf("the notice ID is not the one of its operation")
	}
	project := idx.projectName()
	if item.IdempotencyKey != switchNoticeKey(project, item.Thread, item.NotificationID) {
		return fmt.Errorf("the notice key does not derive from its destination")
	}
	text, err := renderSwitchNotice(project, copyState.Code, item)
	if err != nil {
		return err
	}
	if text != item.ExactText {
		return fmt.Errorf("the notice text does not render from its facts")
	}
	prior, err := idx.priorNotices()
	if err != nil {
		return err
	}
	for i := range prior {
		if prior[i].NotificationID == item.NotificationID {
			prior = append(prior[:i], prior[i+1:]...)
			break
		}
	}
	return idx.checkOneNoticePerGeneration(item, prior)
}

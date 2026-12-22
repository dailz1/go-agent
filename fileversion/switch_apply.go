package fileversion

// The application of a switch: the whole-plan preflight and the
// materialization.
//
// The preflight verifies the target, builds the exact rows of the plan and
// checks every one of them before the first live write. The check is all
// or nothing: a row that cannot be checked stops the whole plan, and a
// plan that was refused wrote nothing.
//
// The materialization runs the rows through the write service, one after
// the other. The service compares the live bytes with the committed old
// state at the mutation point, installs the new bytes with a no-replace
// create and verifies the installation through the descriptor it used. A
// row that meets a third state stops the completion: the earlier writes
// stay real, the binding stays where it is and the pending plan holds
// the recovery.
//
// This lane never commits the binding and never grows the generation: the
// commit lane owns the line, the generation and the notice.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
)

// SwitchApplyRequest is the request to apply a planned switch.
type SwitchApplyRequest struct {
	// Seat is the seat the switch runs under.
	Seat *Seat

	// Plan is the plan the switch was prepared from.
	Plan SwitchPlan

	// Grant authorizes the writes of the materialization.
	Grant Grant

	// Consent is the approval the switch carries. It has to name the
	// exact plan and the exact source.
	Consent Consent

	// Capacity holds the reservations of the switch. Without it the
	// switch reserves nothing and the preflight refuses.
	Capacity *CapacityManager

	// Load is the resident program the switch loads after the
	// materialization. It is nil when the copy has no resident program.
	Load *ManagedLoadRequest

	// Proof is the stop proof of the writers of the resident program.
	// The apply makes it durable before it arms the load.
	Proof *StopProof

	// Limits are the bounds of the writes of the materialization.
	Limits CaptureLimits
}

// SwitchApplyOutcome is what the application of a switch produced.
type SwitchApplyOutcome struct {
	// Prepared reports that the preparation committed.
	Prepared bool

	// PreparedRef is the reference of the restore_prepared record.
	PreparedRef RecordRef

	// Rows are the rows of the plan, in order.
	Rows []PlanRow

	// Writes are the receipts of the verified writes, in order.
	Writes []WriteReceipt

	// Load is the evidence of the program load, when the copy has a
	// resident program.
	Load *LoadEvidence

	// Generation is the generation the copy keeps. This lane never
	// commits the binding.
	Generation uint64
}

// switchRow is one row of the plan of a switch: the path it acts on, the
// action it takes and the state it expects on the site.
type switchRow struct {
	// path is the relative path the row acts on.
	path string

	// action is what the row does. An empty action is a checked
	// no-write: the site already holds the target.
	action string

	// row is the approved row itself.
	row PlanRow

	// data are the bytes the row installs.
	data []byte

	// mode are the permission bits the row installs.
	mode uint32
}

// checkSwitchReplay checks that the plan is the one plan of its operation.
//
// The preview part recorded when the plan was made is the plan the approval
// saw. A second plan under the same operation, sealed and approved over
// other rows or another preimage, is a replay that changed the plan: the
// operation names one plan, and a different plan needs a new operation.
// The check runs after the rows are validated on their own, so a plan whose
// rows are wrong in themselves is refused for that, and a well-formed plan
// that is not the recorded one is refused here, before any write.
func (w *Workspace) checkSwitchReplay(ctx context.Context, plan SwitchPlan) error {
	return w.store.withReadIndex(ctx, func(idx *index) error {
		preview, ok := idx.receipts[receiptKey{string(switchPreviewOp(plan.Operation)), "plan_part"}]
		if !ok {
			return nil
		}
		var part PlanPartAsk
		if err := decodeCanonicalShape(preview.ask, &part); err != nil {
			return fmt.Errorf("fileversion: the preview of %q does not decode: %w", plan.Operation, err)
		}
		want, err := SealPlanRows(string(switchPlanOp(plan.Operation)), part.Rows)
		if err != nil {
			return fmt.Errorf("fileversion: the preview of %q does not seal: %w", plan.Operation, err)
		}
		if want.Digest != plan.Seal.Digest {
			return fmt.Errorf("fileversion: the plan seals %q, the recorded preview of %q seals %q: %w",
				plan.Seal.Digest, plan.Operation, want.Digest, ErrOperationMismatch)
		}
		return nil
	})
}

// checkSwitchSavedSource compares the plan and its approval with the
// boundary the operation saved, the request it was planned from, and the
// copy's current binding in the ledger.
//
// The boundary_saved record of the source carries the image and the
// output of the save: the node, the line and the tree the plan has to
// name. The switch_request record carries the selection, target, scope,
// copy, thread, owner and registration the plan has to apply. A plan that
// names another source, another selection or another target is not the
// plan of this operation, whatever its consent says.
func (w *Workspace) checkSwitchSavedSource(ctx context.Context, req SwitchApplyRequest) (*RecordRef, error) {
	plan := req.Plan
	var saved BoundarySavedAsk
	var savedOut BoundarySavedOut
	var request SwitchRequestAsk
	var copyState copyState
	var duty *obligationState
	err := w.store.withReadIndex(ctx, func(idx *index) error {
		info, ok := idx.ext.records[recordKey(string(plan.Operation)+":source", "boundary_saved")]
		if !ok {
			return fmt.Errorf("fileversion: the switch %q has no source save: %w", plan.Operation, ErrNotFound)
		}
		stored, ok := idx.receipts[receiptKey{info.Op, info.Step}]
		if !ok {
			return fmt.Errorf("fileversion: the source save of %q is not in the log: %w", plan.Operation, ErrNotFound)
		}
		if err := decodeCanonicalShape(stored.ask, &saved); err != nil {
			return fmt.Errorf("fileversion: the source save of %q does not decode: %w", plan.Operation, err)
		}
		if err := decodeCanonicalShape(stored.out, &savedOut); err != nil {
			return fmt.Errorf("fileversion: the result of the source save of %q does not decode: %w", plan.Operation, err)
		}
		info, ok = idx.ext.records[recordKey(string(plan.Operation), "switch_request")]
		if !ok {
			return fmt.Errorf("fileversion: the operation %q has no request: %w", plan.Operation, ErrNotFound)
		}
		stored, ok = idx.receipts[receiptKey{info.Op, info.Step}]
		if !ok {
			return fmt.Errorf("fileversion: the request of %q is not in the log: %w", plan.Operation, ErrNotFound)
		}
		if err := decodeCanonicalShape(stored.ask, &request); err != nil {
			return fmt.Errorf("fileversion: the request of %q does not decode: %w", plan.Operation, err)
		}
		state, ok := idx.ext.copies[plan.Copy.CopyID]
		if !ok {
			return fmt.Errorf("fileversion: the copy %q is not registered: %w", plan.Copy.CopyID, ErrNotFound)
		}
		copyState = *state
		// The live authority of the duty: its holder and its freeze are
		// read again here, under the lock, right before the plan arms.
		if request.Base.Obligation != nil {
			d, ok := idx.ext.obligations[string(*request.Base.Obligation)]
			if !ok {
				return fmt.Errorf("fileversion: the duty %q is not open: %w", *request.Base.Obligation, ErrNotFound)
			}
			duty = d
		}
		if switchThreadFrozen(idx, request.Base.Thread) {
			var obligation ObligationID
			if request.Base.Obligation != nil {
				obligation = *request.Base.Obligation
			}
			if !conflictFinishAdmitted(idx, obligation, request.Base.Owner, request.Base.Thread, request.ConflictRef) {
				return fmt.Errorf("fileversion: the thread %q is frozen: %w", request.Base.Thread.ThreadID, ErrPendingWork)
			}
		}
		// An application of a switch that answers a start conflict names
		// the decision the conflict holds now, before anything is staged or
		// written: the approval of a superseded decision authorizes no effect.
		if request.ConflictRef != nil {
			decision, err := checkDecisionCurrent(idx, *request.ConflictRef, req.Consent.DecisionID)
			if err != nil {
				return err
			}
			// A new-directory decision moves the copy to another directory
			// through the branch lane; it applies no switch in place.
			if decision.Choice == "newDirectory" {
				return fmt.Errorf("fileversion: the decision %q chose a new directory, which no application of a switch answers: %w",
					decision.DecisionID, ErrInvalid)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// The binding, the owner and the duty are live facts: the copy is still
	// bound where the plan found it, the holder still holds the duty, and
	// nobody saved, bound or froze the copy after the plan was made.
	if copyState.Generation != plan.Copy.Generation {
		return nil, fmt.Errorf("fileversion: the copy %q is at generation %d, the plan names %d: %w",
			plan.Copy.CopyID, copyState.Generation, plan.Copy.Generation, ErrGenerationChanged)
	}
	if copyState.Registration.RegistrationID != plan.Copy.RegistrationID {
		return nil, fmt.Errorf("fileversion: the copy %q belongs to another root: %w", plan.Copy.CopyID, ErrRootChanged)
	}
	// The copy is still bound where the plan found it: at the node the
	// recorded request named, at the saved source, or at the head the plan
	// compares with (a conflict decision moves the copy to the head it
	// adopts, and the binding follows at the commit).
	if copyState.Node != 0 && copyState.Node != plan.Source && copyState.Node != plan.Head &&
		copyState.Node != request.Base.Version.NodeID {
		return nil, fmt.Errorf("fileversion: the copy %q is bound to the node %v, the plan was made at %v: %w",
			plan.Copy.CopyID, copyState.Node, plan.Head, ErrBindingConfirmationRequired)
	}
	// The head the plan names is the head the durable request and the saved
	// boundary compared with. A submitted Plan.Head that names another node
	// hides a bind that happened after the plan was made.
	// The saved boundary is the truth about the head the save compared with;
	// the recorded request names the node the copy was bound to. A submitted
	// Plan.Head has to be one of the two, so a bind that happened after the
	// plan was made cannot hide behind a decoy head.
	if plan.Head != saved.ExpectedHead && plan.Head != request.Base.Version.NodeID {
		return nil, fmt.Errorf("fileversion: the plan names the head %v, the saved boundary compared with %v and the request named %v: %w",
			plan.Head, saved.ExpectedHead, request.Base.Version.NodeID, ErrApprovalStale)
	}
	if duty != nil {
		if duty.Owner != plan.Owner {
			return nil, fmt.Errorf("fileversion: the duty %q belongs to the holder %q at the epoch %d, the plan was made by %q at the epoch %d: %w",
				plan.Obligation, duty.Owner.HolderID, duty.Owner.ClaimEpoch, plan.Owner.HolderID, plan.Owner.ClaimEpoch, ErrInvalid)
		}
		if duty.Copy != plan.Copy {
			return nil, fmt.Errorf("fileversion: the duty %q belongs to another copy state: %w", plan.Obligation, ErrInvalid)
		}
	}
	if saved.Image == nil || saved.Image.NodeID != plan.Source || saved.Image.Tree != plan.SourceTree {
		return nil, fmt.Errorf("fileversion: the plan names the source %v with the tree %q, the saved boundary holds %v with the tree %q: %w",
			plan.Source, plan.SourceTree, imageNode(saved.Image), imageTree(saved.Image), ErrApprovalStale)
	}
	if savedOut.Node != plan.Source || savedOut.Line != plan.SourceV.LineID {
		return nil, fmt.Errorf("fileversion: the plan names the source %v on the line %v, the saved boundary published %v on the line %v: %w",
			plan.Source, plan.SourceV.LineID, savedOut.Node, savedOut.Line, ErrApprovalStale)
	}
	if saved.Copy != plan.Copy || saved.Obligation != plan.Obligation || saved.Owner != plan.Owner || saved.Route != plan.Route {
		return nil, fmt.Errorf("fileversion: the plan source metadata disagrees with the saved boundary: %w", ErrApprovalStale)
	}
	wantSel, err := encodeCanonical(request.Selection)
	if err != nil {
		return nil, fmt.Errorf("fileversion: encode the recorded selection: %w", err)
	}
	gotSel, err := encodeCanonical(plan.Selection)
	if err != nil {
		return nil, fmt.Errorf("fileversion: encode the plan selection: %w", err)
	}
	if !bytes.Equal(wantSel, gotSel) {
		return nil, fmt.Errorf("fileversion: the plan names the selection %v, the recorded request selected %v: %w",
			plan.Selection, request.Selection, ErrApprovalStale)
	}
	if request.Selection.TargetV != plan.Target {
		return nil, fmt.Errorf("fileversion: the plan applies the target %v, the recorded request selected %v: %w",
			plan.Target, request.Selection.TargetV, ErrApprovalStale)
	}
	if request.Base.Copy != plan.Copy || request.Base.Thread != plan.Thread || request.Base.Owner != plan.Owner ||
		request.Base.ScopeHash != plan.ScopeHash {
		return nil, fmt.Errorf("fileversion: the plan base disagrees with the recorded switch request: %w", ErrApprovalStale)
	}
	if plan.Scope.Hash != "" && plan.Scope.Hash != request.Base.ScopeHash {
		return nil, fmt.Errorf("fileversion: the plan scope hash %q disagrees with the recorded scope %q: %w",
			plan.Scope.Hash, request.Base.ScopeHash, ErrApprovalStale)
	}
	// The scope is recomputed from the rules the request froze: a plan
	// whose scope rules differ from the recorded request narrowed or
	// widened the scope under the same hash. The hash is derived from the
	// rules and the never list, so a plan scope that does not reproduce
	// the recorded hash is not the recorded scope.
	computed, err := scopeDigest(ScanScope{Rules: plan.Scope.Rules, Never: plan.Scope.Never})
	if err != nil {
		return nil, fmt.Errorf("fileversion: digest the scope of the plan: %w", err)
	}
	if computed != request.Base.ScopeHash {
		return nil, fmt.Errorf("fileversion: the plan scope digests %q, the recorded scope is %q: %w",
			computed, request.Base.ScopeHash, ErrApprovalStale)
	}
	if req.Consent.SourceR != (Registration{}) && req.Consent.SourceR != request.Base.Registration {
		return nil, fmt.Errorf("fileversion: the consent registration disagrees with the recorded switch request: %w", ErrApprovalStale)
	}
	// A conflict reference on the consent has to be the one the recorded
	// request named. A consent that names none inherits the recorded one:
	// the decision the request answered is the decision the approval covers.
	recorded := request.ConflictRef
	named := req.Consent.ConflictRef
	if recorded != nil && named != nil && *recorded != *named {
		return nil, fmt.Errorf("fileversion: the consent names the conflict %v, the recorded request named %v: %w",
			*named, *recorded, ErrApprovalStale)
	}
	if recorded == nil && named != nil {
		return nil, fmt.Errorf("fileversion: the consent names the conflict %v, the recorded request named none: %w",
			*named, ErrApprovalStale)
	}
	return recorded, nil
}

// imageTree returns the tree of an optional image, empty when absent.
func imageTree(img *NodeImage) string {
	if img == nil {
		return ""
	}
	return img.Tree
}

// ApplySwitch applies a planned switch.
//
// The approval is checked first: the consent and the grant have to name
// the exact plan and the exact source the plan holds.
//
// The target is verified first as well: every directory object of the
// manifest is read through the tree reader and every file object is read
// back, so a damaged target stops the switch before it writes anything.
//
// The rows of the plan are the rows the front end approved. Every row is
// checked before the first live write. The bytes, the inodes and the
// recovery space are reserved before the first write as well.
//
// The rows are then materialized through the write service, the final
// state of the selected paths is checked, and the resident program of the
// copy is loaded. The binding is not committed here.
func (s *Seat) ApplySwitch(ctx context.Context, req SwitchApplyRequest) (SwitchApplyOutcome, error) {
	w := s.workspace
	if w == nil {
		return SwitchApplyOutcome{}, fmt.Errorf("fileversion: the seat holds no workspace: %w", ErrInvalid)
	}
	if err := s.checkLive(req.Seat, req.Plan.Copy.CopyID); err != nil {
		return SwitchApplyOutcome{}, err
	}
	if req.Plan.Source == 0 || req.Plan.Target.NodeID == 0 {
		return SwitchApplyOutcome{}, fmt.Errorf("fileversion: the plan names no source or no target: %w", ErrInvalid)
	}
	if len(req.Plan.Rows) == 0 {
		return SwitchApplyOutcome{}, fmt.Errorf("fileversion: the plan names no rows: %w", ErrInvalid)
	}
	if req.Grant.GrantID == "" {
		return SwitchApplyOutcome{}, fmt.Errorf("fileversion: the switch has no grant: %w", ErrApprovalRequired)
	}
	if err := checkSwitchApproval(req); err != nil {
		return SwitchApplyOutcome{}, err
	}
	// The plan and the consent are the caller's word for the source. The
	// saved boundary of the operation is the truth: the image and the
	// output of its record have to be the node, the line and the tree the
	// plan names, and the request it answers has to carry the selection
	// and the target the plan applies.
	conflictRef, err := w.checkSwitchSavedSource(ctx, req)
	if err != nil {
		return SwitchApplyOutcome{}, err
	}
	target, err := w.switchTargetEntries(ctx, req.Plan)
	if err != nil {
		return SwitchApplyOutcome{}, err
	}
	rows, err := w.switchRowsFromPlan(ctx, req.Plan, target)
	if err != nil {
		return SwitchApplyOutcome{}, err
	}
	if err := w.checkSwitchReplay(ctx, req.Plan); err != nil {
		return SwitchApplyOutcome{}, err
	}
	if err := w.preflightSwitch(ctx, req, rows); err != nil {
		return SwitchApplyOutcome{}, err
	}
	// A resident program of the copy is loaded against the tree this plan
	// produces, never against a tree the caller picked: the load a switch
	// proves names the result of the plan, and a copy with a resident
	// program is never switched without one.
	if err := w.checkSwitchLoad(ctx, req, rows); err != nil {
		return SwitchApplyOutcome{}, err
	}
	// The lane is read before anything is reserved or written: a cancelled
	// request, a second lane of its conflict or an exit that no longer
	// proves the plan authorizes nothing.
	if err := w.store.withReadIndex(ctx, func(idx *index) error {
		return checkSwitchLaneAuthority(idx, req.Plan.Operation, conflictRef, req.Plan.Obligation, req.Plan.Copy)
	}); err != nil {
		return SwitchApplyOutcome{}, err
	}
	reservations, err := w.reserveSwitchCapacity(ctx, req, rows, conflictRef)
	if err != nil {
		return SwitchApplyOutcome{}, err
	}
	prepared, err := w.commitRestorePrepared(ctx, req, rows, reservations, conflictRef)
	if err != nil {
		return SwitchApplyOutcome{}, err
	}
	outcome := SwitchApplyOutcome{
		Prepared:    true,
		PreparedRef: prepared,
		Generation:  req.Plan.Generation,
	}
	for _, row := range rows {
		outcome.Rows = append(outcome.Rows, row.row)
	}
	writes, err := w.materializeSwitch(ctx, req, rows, conflictRef)
	outcome.Writes = writes
	if err != nil {
		return outcome, err
	}
	if err := w.checkSwitchResult(ctx, req, rows); err != nil {
		return outcome, err
	}
	if req.Load != nil {
		load := *req.Load
		load.RestoreRef = prepared
		load.Writes = writeReceiptRefs(switchPrepareOp(req.Plan.Operation), writes)
		if req.Proof != nil {
			proof, err := w.commitSwitchStop(ctx, req, *req.Proof)
			if err != nil {
				return outcome, err
			}
			load.Proof = proof
		}
		evidence, err := s.LoadProgram(ctx, load)
		if err != nil {
			return outcome, err
		}
		outcome.Load = &evidence
	}
	return outcome, nil
}

// checkSwitchLoad binds the load of a resident program to the result of
// the plan.
//
// A copy with a resident program needs the load: the restore changed the
// bytes the program holds, and a program left on another tree is a loss
// waiting to happen. The load the request carries names the tree the plan
// produces, which is the verified target for a whole switch and the
// private candidate of a single-file switch, and the program it loads is
// the program of the copy. A load for another tree or another program is
// refused before any preparation or write.
func (w *Workspace) checkSwitchLoad(ctx context.Context, req SwitchApplyRequest, rows []switchRow) error {
	var resident *programState
	err := w.store.withReadIndex(ctx, func(idx *index) error {
		for _, program := range idx.ext.programs {
			if program.Copy.CopyID == req.Plan.Copy.CopyID && program.ResidentLoaded {
				copy := *program
				resident = &copy
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if resident == nil && req.Load == nil && req.Proof == nil {
		return nil
	}
	// Dirt recorded after the plan was made stops the switch before any
	// preparation or write: the load the caller supplies was proved against
	// the program state of planning time, and a program that changed since
	// is not the one the proof stopped.
	if resident != nil && (resident.High != resident.SavedThrough || len(resident.Outstanding) > 0 || len(resident.Abandoned) > 0) {
		return fmt.Errorf("fileversion: the program %q holds unsaved changes (version %d saved through %d) recorded after the plan: %w",
			resident.InstanceID, resident.High, resident.SavedThrough, ErrStopPending)
	}
	// The proof and the load are validated against this plan and this copy
	// before any preparation or write: a proof of another copy, a proof
	// without a seal, a load of another operation or holder, a load
	// without its plan, and a load for another node are all knowable here.
	if req.Proof != nil {
		if req.Proof.SealID == "" {
			return fmt.Errorf("fileversion: the stop proof names no seal: %w", ErrStopUnconfirmed)
		}
		if req.Proof.Stop.Copy != req.Plan.Copy {
			return fmt.Errorf("fileversion: the stop proof names the copy %q, the switch acts on %q: %w",
				req.Proof.Stop.Copy.CopyID, req.Plan.Copy.CopyID, ErrStopUnconfirmed)
		}
		if req.Proof.Stop.OperationID != "" && req.Proof.Stop.OperationID != switchPrepareOp(req.Plan.Operation) {
			return fmt.Errorf("fileversion: the stop proof names the operation %q, the switch is %q: %w",
				req.Proof.Stop.OperationID, req.Plan.Operation, ErrStopUnconfirmed)
		}
	}
	if req.Load != nil {
		if resident == nil {
			return fmt.Errorf("fileversion: the copy %q holds no resident program, the load names %q: %w",
				req.Plan.Copy.CopyID, req.Load.TargetProgram.InstanceID, ErrLoadUnconfirmed)
		}
		if req.Load.ParentSwitchOp != req.Plan.Operation || req.Load.Owner != req.Plan.Owner || req.Load.Copy != req.Plan.Copy {
			return fmt.Errorf("fileversion: the load belongs to the switch %q by %q on copy %q, this is %q by %q on %q: %w",
				req.Load.ParentSwitchOp, req.Load.Owner.HolderID, req.Load.Copy.CopyID,
				req.Plan.Operation, req.Plan.Owner.HolderID, req.Plan.Copy.CopyID, ErrLoadUnconfirmed)
		}
		if req.Load.TargetV != req.Plan.Target {
			return fmt.Errorf("fileversion: the load names the target %v, the plan restores %v: %w",
				req.Load.TargetV, req.Plan.Target, ErrLoadUnconfirmed)
		}
		if len(req.Load.Plan) == 0 {
			return fmt.Errorf("fileversion: the load names no plan rows: %w", ErrLoadUnconfirmed)
		}
		result, err := w.switchResultTree(ctx, req.Plan, rows)
		if err != nil {
			return err
		}
		if req.Load.ExpectedTree != result {
			return fmt.Errorf("fileversion: the load expects the tree %q, the plan produces %q: %w",
				req.Load.ExpectedTree, result, ErrLoadUnconfirmed)
		}
	}
	if resident == nil {
		return nil
	}
	// A clean resident that the caller does not load is left alone: the
	// idle admission of the copy is not a load. A resident with dirt, or a
	// load the caller supplies, is bound to this plan below.
	if req.Load == nil && req.Proof == nil && resident.High == resident.SavedThrough &&
		len(resident.Outstanding) == 0 && len(resident.Abandoned) == 0 {
		return nil
	}
	if req.Load == nil || req.Proof == nil {
		return fmt.Errorf("fileversion: the copy %q holds the resident program %q: the switch needs its load and proof: %w",
			req.Plan.Copy.CopyID, resident.InstanceID, ErrLoadUnconfirmed)
	}
	if req.Load.TargetProgram.InstanceID != resident.InstanceID ||
		req.Load.TargetProgram.EngineeringProjectID != resident.EngineeringProjectID {
		return fmt.Errorf("fileversion: the load names the program %q, the copy holds %q: %w",
			req.Load.TargetProgram.InstanceID, resident.InstanceID, ErrLoadUnconfirmed)
	}
	result, err := w.switchResultTree(ctx, req.Plan, rows)
	if err != nil {
		return err
	}
	if req.Load.ExpectedTree != result {
		return fmt.Errorf("fileversion: the load expects the tree %q, the plan produces %q: %w",
			req.Load.ExpectedTree, result, ErrLoadUnconfirmed)
	}
	return nil
}

// switchResultTree returns the tree the plan produces on the site.
func (w *Workspace) switchResultTree(ctx context.Context, plan SwitchPlan, rows []switchRow) (string, error) {
	image, staged, err := w.switchResultImage(ctx, plan, rows)
	if err != nil {
		return "", err
	}
	w.store.discardStaged(staged)
	return image.Tree, nil
}

// verifySwitchTarget reads the target of a switch back.
//
// The manifest walk reads every directory object of the target through
// the tree reader, which verifies the hash of each one. Every file object
// is read back the same way.
func (w *Workspace) verifySwitchTarget(ctx context.Context, target NodeID) ([]ManifestEntry, error) {
	entries, err := w.store.Manifest(ctx, target)
	if err != nil {
		return nil, fmt.Errorf("fileversion: read the target of the switch: %w", err)
	}
	for _, entry := range entries {
		if _, err := w.captureBlob(entry.Hash.String()); err != nil {
			return nil, fmt.Errorf("fileversion: the target object %s of %q is not verified: %w",
				entry.Hash, entry.Path, err)
		}
	}
	return entries, nil
}

// switchTargetEntries returns the entries of the target a switch restores.
//
// A single-file switch reads the donor by its name path alone: the directory
// objects along the selected path and the file object at its end, verified
// as every target object is. The donor's other entries are never read.
// Every other switch reads the whole target back.
func (w *Workspace) switchTargetEntries(ctx context.Context, plan SwitchPlan) ([]ManifestEntry, error) {
	if plan.Selection.Action != switchActionSingleFile {
		return w.verifySwitchTarget(ctx, plan.Target.NodeID)
	}
	entry, kind, err := w.treeEntryAt(ctx, plan.Target.NodeID, plan.Selection.Path)
	if err != nil {
		return nil, err
	}
	switch kind {
	case treeEntryDirectory:
		return nil, fmt.Errorf("fileversion: the node %v holds a directory at %q: %w",
			plan.Target.NodeID, plan.Selection.Path, ErrUnsupportedPathType)
	case treeEntryAbsent:
		return nil, nil
	}
	if _, err := w.captureBlob(entry.Hash.String()); err != nil {
		return nil, fmt.Errorf("fileversion: the target object %s of %q is not verified: %w",
			entry.Hash, plan.Selection.Path, err)
	}
	return []ManifestEntry{{Path: plan.Selection.Path, Entry: entry}}, nil
}

// switchSourceEntries returns the entries of the saved source a switch
// compares its rows with: the selected path alone for a single-file switch,
// the whole manifest for every other switch.
func (w *Workspace) switchSourceEntries(ctx context.Context, plan SwitchPlan) ([]ManifestEntry, error) {
	if plan.Selection.Action != switchActionSingleFile {
		return w.store.Manifest(ctx, plan.Source)
	}
	entry, kind, err := w.treeEntryAt(ctx, plan.Source, plan.Selection.Path)
	if err != nil || kind != treeEntryRegular {
		return nil, err
	}
	return []ManifestEntry{{Path: plan.Selection.Path, Entry: entry}}, nil
}

// The kinds of entry a tree holds at one path.
const (
	treeEntryRegular   = "regular"
	treeEntryDirectory = "directory"
	treeEntryAbsent    = "absent"
)

// treeEntryAt looks one path up in the tree of a node by its name path:
// component by component, a directory where a directory is needed and the
// file entry at the end. The answer is the file entry, a directory, or
// nothing: a path under a missing directory, under a file, or a name the
// last directory does not hold. Every directory object on the way is read
// through the verified tree reader.
func (w *Workspace) treeEntryAt(ctx context.Context, node NodeID, p string) (Entry, string, error) {
	parts := strings.Split(p, "/")
	var entry Entry
	kind := treeEntryAbsent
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
				entry, kind = dir[at].Entry, treeEntryRegular
				return nil
			}
			if _, ok := searchTree(dir, name, true); ok {
				kind = treeEntryDirectory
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

// switchPreview builds the rows of a plan and seals them.
//
// The rows are the plan the front end shows: one per path the switch
// acts on, with the state the site holds and the state the target holds.
// The seal covers the rows, and the approval names the seal.
func (w *Workspace) switchPreview(ctx context.Context, seat *Seat, plan SwitchPlan) ([]PlanRow, PlanSeal, error) {
	target, err := w.switchTargetEntries(ctx, plan)
	if err != nil {
		return nil, PlanSeal{}, err
	}
	rows, err := w.buildSwitchRows(ctx, seat, plan, target)
	if err != nil {
		return nil, PlanSeal{}, err
	}
	// The rows are sealed in canonical order: the parents the plan creates
	// first, by path, then the files, by path. The application checks the
	// submitted rows against this order.
	slices.SortStableFunc(rows, func(a, b switchRow) int {
		aParent, bParent := a.action == writeActionEnsureParent, b.action == writeActionEnsureParent
		if aParent != bParent {
			if aParent {
				return -1
			}
			return 1
		}
		return strings.Compare(a.path, b.path)
	})
	planRows := make([]PlanRow, 0, len(rows))
	for _, row := range rows {
		planRows = append(planRows, row.row)
	}
	seal, err := SealPlanRows(string(switchPlanOp(plan.Operation)), planRows)
	if err != nil {
		return nil, PlanSeal{}, err
	}
	return planRows, seal, nil
}

// checkSwitchApproval checks that the approval names the exact plan and
// the exact source.
//
// The seal of the rows is recomputed from the rows themselves, so an
// approval names the plan and not the caller's word for it. The consent
// names the saved source, the target, the scope, the selection and the
// seal; the grant names the seal. A plan whose rows changed after the
// approval does not match it.
func checkSwitchApproval(req SwitchApplyRequest) error {
	consent := req.Consent
	if consent.Principal == "" {
		return fmt.Errorf("fileversion: the switch has no consent: %w", ErrApprovalRequired)
	}
	// The consent names who decided, for which actor and on which root.
	// An invented principal, a missing decision, a blank actor and a blank
	// root are no identity, and a model consent carries its grant and its
	// call or it is not a model consent.
	switch consent.Principal {
	case "ui":
	case "model":
		// A model consent carries a real grant and a real call: an empty
		// grant (no ID) and an empty call (no dispatch) are no model consent.
		if consent.ModelGrant == nil || consent.Call == nil || consent.ModelGrant.GrantID == "" ||
			consent.Call.DispatchOrdinal == 0 && consent.Call.CallID == "" {
			return fmt.Errorf("fileversion: the model consent carries no grant or no call: %w", ErrApprovalRequired)
		}
		// The direct request the consent proves is the one the write grant
		// names, under the same grant: a consent that agrees with itself
		// and not with the grant the writer consumes is stale.
		if req.Grant.Request.HostRunNo == 0 || req.Grant.Request.Attempt == 0 {
			return fmt.Errorf("fileversion: the write grant of the model switch names no direct request: %w", ErrApprovalRequired)
		}
		if consent.ModelGrant.GrantID != req.Grant.GrantID || consent.ModelGrant.Request != req.Grant.Request ||
			consent.Call.Request != req.Grant.Request {
			return fmt.Errorf("fileversion: the model consent names the direct request %d/%d under the grant %q, the write grant names %d/%d under %q: %w",
				consent.ModelGrant.Request.Round, consent.ModelGrant.Request.Attempt, consent.ModelGrant.GrantID,
				req.Grant.Request.Round, req.Grant.Request.Attempt, req.Grant.GrantID, ErrApprovalStale)
		}
	default:
		return fmt.Errorf("fileversion: the consent names the unknown principal %q: %w", consent.Principal, ErrApprovalRequired)
	}
	if consent.DecisionID == "" {
		return fmt.Errorf("fileversion: the consent names no decision: %w", ErrApprovalRequired)
	}
	if consent.ActorT == (ThreadRef{}) || consent.ActorT != req.Plan.Thread {
		return fmt.Errorf("fileversion: the consent names the actor %q/%q, the plan belongs to %q/%q: %w",
			consent.ActorT.StoreNamespace, consent.ActorT.ThreadID,
			req.Plan.Thread.StoreNamespace, req.Plan.Thread.ThreadID, ErrApprovalStale)
	}
	if consent.SourceR == (Registration{}) || consent.SourceR.RegistrationID != req.Plan.Copy.RegistrationID {
		return fmt.Errorf("fileversion: the consent names the root %q, the plan names %q: %w",
			consent.SourceR.RegistrationID, req.Plan.Copy.RegistrationID, ErrApprovalStale)
	}
	if consent.SourceC.CopyID != req.Plan.Copy.CopyID {
		return fmt.Errorf("fileversion: the consent belongs to the copy %q, the plan names %q: %w",
			consent.SourceC.CopyID, req.Plan.Copy.CopyID, ErrApprovalRequired)
	}
	if consent.SourceC != req.Plan.Copy || consent.SourceC.Generation != req.Plan.Generation {
		return fmt.Errorf("fileversion: the consent names the copy %q at generation %d (registration %q), "+
			"the plan names %q at generation %d (registration %q): %w",
			consent.SourceC.CopyID, consent.SourceC.Generation, consent.SourceC.RegistrationID,
			req.Plan.Copy.CopyID, req.Plan.Generation, req.Plan.Copy.RegistrationID,
			ErrApprovalStale)
	}
	if consent.SourceV != req.Plan.SourceV || consent.SourceV.NodeID != req.Plan.Source {
		return fmt.Errorf("fileversion: the consent names the source %v, the plan saved %v: %w",
			consent.SourceV, req.Plan.SourceV, ErrApprovalStale)
	}
	if consent.SourceTree == "" || consent.SourceTree != req.Plan.SourceTree {
		return fmt.Errorf("fileversion: the consent names the source tree %q, the plan saved %q: %w",
			consent.SourceTree, req.Plan.SourceTree, ErrApprovalStale)
	}
	if consent.SourceR.RegistrationID != "" && consent.SourceR.RegistrationID != req.Plan.Copy.RegistrationID {
		return fmt.Errorf("fileversion: the consent names the registration %q, the plan names %q: %w",
			consent.SourceR.RegistrationID, req.Plan.Copy.RegistrationID, ErrApprovalStale)
	}
	if consent.ActorT != (ThreadRef{}) && req.Plan.Thread != (ThreadRef{}) && consent.ActorT != req.Plan.Thread {
		return fmt.Errorf("fileversion: the consent names the thread %q/%q, the plan names %q/%q: %w",
			consent.ActorT.StoreNamespace, consent.ActorT.ThreadID,
			req.Plan.Thread.StoreNamespace, req.Plan.Thread.ThreadID, ErrApprovalStale)
	}
	if consent.TargetV != req.Plan.Target {
		return fmt.Errorf("fileversion: the consent names the target %v, the plan names %v: %w",
			consent.TargetV, req.Plan.Target, ErrApprovalStale)
	}
	if consent.ScopeHash != req.Plan.ScopeHash {
		return fmt.Errorf("fileversion: the consent names the scope %q, the plan names %q: %w",
			consent.ScopeHash, req.Plan.ScopeHash, ErrApprovalStale)
	}
	digest, err := switchSelectionDigest(req.Plan.Selection)
	if err != nil {
		return err
	}
	if consent.SelectionDigest != digest {
		return fmt.Errorf("fileversion: the consent names the selection %q, the plan names %q: %w",
			consent.SelectionDigest, digest, ErrApprovalStale)
	}
	seal, err := SealPlanRows(string(switchPlanOp(req.Plan.Operation)), req.Plan.Rows)
	if err != nil {
		return fmt.Errorf("fileversion: the rows of the switch cannot be sealed: %w", err)
	}
	if seal.Digest != req.Plan.Seal.Digest {
		return fmt.Errorf("fileversion: the plan seals %q, its rows seal %q: %w",
			req.Plan.Seal.Digest, seal.Digest, ErrApprovalStale)
	}
	if consent.SealDigest != seal.Digest {
		return fmt.Errorf("fileversion: the consent names the plan %q, the rows seal %q: %w",
			consent.SealDigest, seal.Digest, ErrApprovalStale)
	}
	if req.Grant.SourceC != req.Plan.Copy || req.Grant.RegistrationID != req.Plan.Copy.RegistrationID {
		return fmt.Errorf("fileversion: the grant names the copy %q at generation %d, the plan names %q at generation %d: %w",
			req.Grant.SourceC.CopyID, req.Grant.SourceC.Generation,
			req.Plan.Copy.CopyID, req.Plan.Copy.Generation, ErrApprovalStale)
	}
	if req.Grant.SourceV != req.Plan.SourceV {
		return fmt.Errorf("fileversion: the grant names the source %v, the plan saved %v: %w",
			req.Grant.SourceV, req.Plan.SourceV, ErrApprovalStale)
	}
	// A grant that names a target node names the selected target, or it
	// authorizes another switch.
	if req.Grant.TargetNode != nil && *req.Grant.TargetNode != req.Plan.Target.NodeID {
		return fmt.Errorf("fileversion: the grant names the target %v, the plan selected %v: %w",
			*req.Grant.TargetNode, req.Plan.Target.NodeID, ErrApprovalStale)
	}
	if req.Grant.PlanOrScopeDigest != seal.Digest {
		return fmt.Errorf("fileversion: the grant names the plan %q, the rows seal %q: %w",
			req.Grant.PlanOrScopeDigest, seal.Digest, ErrApprovalStale)
	}
	now := timeNow().UnixNano()
	if req.Grant.ExpiryUTCns > 0 && now > req.Grant.ExpiryUTCns {
		return fmt.Errorf("fileversion: the grant expired: %w", ErrApprovalStale)
	}
	if consent.ExpiresUTCns > 0 && now > consent.ExpiresUTCns {
		return fmt.Errorf("fileversion: the consent expired: %w", ErrApprovalStale)
	}
	return nil
}

// switchSelectionDigest digests the selection of a plan.
//
// The digest covers the action, the route, the target, the path and the
// name of the requested line, so an approval of one selection does not
// answer for another.
func switchSelectionDigest(selection Selection) (string, error) {
	payload, err := encodeCanonical(selection)
	if err != nil {
		return "", fmt.Errorf("fileversion: encode the selection of the switch: %w", err)
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

// buildSwitchRows builds the rows of the plan of a switch.
//
// The rows cover the paths the saved source and the target know. A path
// the target holds is restored, a path only the source holds is removed,
// and a path neither of them holds is left alone: a file that leaves the
// known scope is not a deletion instruction.
func (w *Workspace) buildSwitchRows(ctx context.Context, seat *Seat, plan SwitchPlan,
	target []ManifestEntry) ([]switchRow, error) {
	source, err := w.switchSourceEntries(ctx, plan)
	if err != nil {
		return nil, fmt.Errorf("fileversion: read the source of the switch: %w", err)
	}
	desired := map[string]Entry{}
	for _, entry := range target {
		desired[entry.Path] = entry.Entry
	}
	known := map[string]bool{}
	for _, entry := range source {
		known[entry.Path] = true
	}
	for name := range desired {
		known[name] = true
	}
	paths := make([]string, 0, len(known))
	for name := range known {
		paths = append(paths, name)
	}
	slices.Sort(paths)
	paths = switchSelectionPaths(plan.Selection, paths)
	// The frozen scope narrows the selection: a path the rules do not
	// include is neither restored nor deleted, whatever the selection says.
	if len(plan.Scope.Rules.OrdinaryIncludes) > 0 || len(plan.Scope.Rules.Excludes) > 0 || len(plan.Scope.Never) > 0 {
		paths = slices.DeleteFunc(paths, func(name string) bool {
			return plan.Scope.Excluded(name) || !plan.Scope.InScope(name)
		})
	}
	var rows []switchRow
	for _, name := range paths {
		row, ok, err := w.switchRowFor(ctx, seat, plan, name, desired)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		rows = append(rows, row)
	}
	ancestors, err := w.switchAncestorRows(ctx, plan, rows)
	if err != nil {
		return nil, err
	}
	return append(ancestors, rows...), nil
}

// switchRowsFromPlan validates the approved rows of a plan against the
// saved source, the verified target and the selection, and turns them into
// the rows the write service gets.
//
// An approval cannot widen the selection: every file row must belong to
// the exact paths implied by the saved source, the verified target and the
// selection, with the exact desired state of the target (or absent when
// the target omits the path), every parent row must name an ancestor of an
// allowed target file, and every target file in the selection must appear.
// The action of a row is the one action its approval names, and the bytes
// of a row come from the object store of the target, never from the site.
func (w *Workspace) switchRowsFromPlan(ctx context.Context, plan SwitchPlan,
	target []ManifestEntry) ([]switchRow, error) {
	source, err := w.switchSourceEntries(ctx, plan)
	if err != nil {
		return nil, fmt.Errorf("fileversion: read the source of the switch: %w", err)
	}
	desired := map[string]Entry{}
	for _, entry := range target {
		desired[entry.Path] = entry.Entry
	}
	known := map[string]bool{}
	for _, entry := range source {
		known[entry.Path] = true
	}
	sourceOnly := make(map[string]bool, len(source))
	for _, entry := range source {
		sourceOnly[entry.Path] = true
	}
	for name := range desired {
		known[name] = true
		delete(sourceOnly, name)
	}
	allPaths := make([]string, 0, len(known))
	for name := range known {
		allPaths = append(allPaths, name)
	}
	slices.Sort(allPaths)
	selected := switchSelectionPaths(plan.Selection, allPaths)
	// The parents of the selected files come with the files, whatever the
	// scope rules say about the directory itself: the rules name files.
	allowedParents := map[string]bool{}
	for _, name := range selected {
		if plan.Scope.Excluded(name) || (len(plan.Scope.Rules.OrdinaryIncludes) > 0 && !plan.Scope.InScope(name)) {
			continue
		}
		for current := path.Dir(name); current != "." && current != "/"; current = path.Dir(current) {
			allowedParents[current] = true
		}
	}
	// The frozen scope narrows the selection: a path the rules do not
	// include is neither restored nor deleted, whatever the selection says.
	if len(plan.Scope.Rules.OrdinaryIncludes) > 0 {
		selected = slices.DeleteFunc(selected, func(name string) bool {
			return plan.Scope.Excluded(name) || !plan.Scope.InScope(name)
		})
	}
	allowedFiles := make(map[string]bool, len(selected))
	for _, name := range selected {
		allowedFiles[name] = true
	}
	// The paths the frozen scope leaves out are neither restored nor
	// deleted, and they are not "omitted": the switch never touches them.
	inScope := func(name string) bool {
		if plan.Scope.Excluded(name) {
			return false
		}
		return len(plan.Scope.Rules.OrdinaryIncludes) == 0 || plan.Scope.InScope(name) || allowedParents[name]
	}

	// The rows of a plan are in canonical order: parents before the files
	// they hold, and siblings by path. A plan out of order is not the plan
	// the preview sealed.
	for i := 1; i < len(plan.Rows); i++ {
		prev, cur := plan.Rows[i-1], plan.Rows[i]
		prevParent, curParent := prev.AllowedActions[0] == writeActionEnsureParent, cur.AllowedActions[0] == writeActionEnsureParent
		// Canonical order: the parents first, then the files, each by path.
		if (!prevParent && curParent) || (prevParent == curParent && cur.Path < prev.Path) {
			return nil, fmt.Errorf("fileversion: the rows of the plan are out of canonical order at %q: %w", cur.Path, ErrInvalid)
		}
	}
	seen := make(map[string]bool, len(plan.Rows))
	seenFiles := make(map[string]bool, len(plan.Rows))
	rows := make([]switchRow, 0, len(plan.Rows))
	for _, approved := range plan.Rows {
		if len(approved.AllowedActions) != 1 {
			return nil, fmt.Errorf("fileversion: the row of %q names %d actions: %w",
				approved.Path, len(approved.AllowedActions), ErrInvalid)
		}
		if seen[approved.Path] {
			return nil, fmt.Errorf("fileversion: the plan repeats the path %q: %w",
				approved.Path, ErrInvalid)
		}
		seen[approved.Path] = true
		action := approved.AllowedActions[0]
		if err := validateSwitchPlanRow(approved, action, allowedFiles, allowedParents, desired); err != nil {
			return nil, err
		}
		if action != writeActionEnsureParent {
			seenFiles[approved.Path] = true
		}
		row := switchRow{path: approved.Path, action: action, row: approved}
		if action == writeActionEnsureParent {
			// The parent is created with the mode the approval names; the
			// write service proposes exactly that mode.
			if approved.DesiredF == nil || approved.DesiredF.Type != fileTypeDirectory || approved.DesiredF.Mode == 0 {
				return nil, fmt.Errorf("fileversion: the parent row %q names no directory mode: %w",
					approved.Path, ErrInvalid)
			}
			// The parent has to admit the child the plan installs into it: a
			// directory without search and write permission for the owner can
			// never hold the child, whatever the approval says.
			if approved.DesiredF.Mode&0o300 != 0o300 {
				return nil, fmt.Errorf("fileversion: the parent row %q names the mode %o, which cannot admit its child: %w",
					approved.Path, approved.DesiredF.Mode, ErrInvalid)
			}
			row.mode = approved.DesiredF.Mode
		}
		if approved.DesiredF != nil && sameFileState(approved.ExpectedF, *approved.DesiredF) {
			// The site already holds the content of the target: the row is
			// checked, it is not written.
			row.action = ""
		}
		switch row.action {
		case writeActionCreate, writeActionReplace:
			if approved.DesiredF == nil || approved.DesiredF.Blob == nil {
				return nil, fmt.Errorf("fileversion: the row of %q names no content: %w",
					approved.Path, ErrInvalid)
			}
			data, err := w.captureBlob(*approved.DesiredF.Blob)
			if err != nil {
				return nil, fmt.Errorf("fileversion: read the target object of %q: %w", approved.Path, err)
			}
			row.data = data
			row.mode = approved.DesiredF.Mode
		case "":
			// The site already holds the content of the target: the row is
			// checked, it is not written.
		case writeActionDelete, writeActionEnsureParent:
		default:
			return nil, fmt.Errorf("fileversion: the row of %q takes the action %q: %w",
				approved.Path, row.action, ErrInvalid)
		}
		rows = append(rows, row)
	}
	for _, name := range selected {
		if _, inTarget := desired[name]; inTarget && !seenFiles[name] && inScope(name) {
			return nil, fmt.Errorf("fileversion: the plan omits the target path %q: %w", name, ErrInvalid)
		}
	}
	// A whole or directory switch restores the selected subtree exactly:
	// every path the saved source holds and the target does not hold leaves
	// the site. Iterating selected keeps the error deterministic. A deletion
	// is still a write into the scope: a source-only path the frozen scope
	// does not include is never deleted, and it is never a row.
	if plan.Selection.Action == switchActionWhole || plan.Selection.Action == switchActionDirectory {
		for _, name := range selected {
			if sourceOnly[name] && !seenFiles[name] {
				return nil, fmt.Errorf("fileversion: the plan omits the deletion of the source-only path %q: %w",
					name, ErrInvalid)
			}
		}
	}
	// Every row has to be inside the frozen scope: the hash is derived
	// from the rules, so the rules decide what the switch may touch. A
	// parent row is inside through the file it carries.
	for _, row := range rows {
		if plan.Scope.Excluded(row.path) ||
			(len(plan.Scope.Rules.OrdinaryIncludes) > 0 && !plan.Scope.InScope(row.path) && !allowedParents[row.path]) {
			return nil, fmt.Errorf("fileversion: the row %q is outside the frozen scope of the switch: %w",
				row.path, ErrUnsupportedPathType)
		}
	}
	return rows, nil
}

// validateSwitchPlanRow verifies that one approved row belongs to the
// selection implied by the saved source and verified target and names the
// exact desired state of the target.
func validateSwitchPlanRow(approved PlanRow, action string, allowedFiles, allowedParents map[string]bool,
	desired map[string]Entry) error {
	if action == writeActionEnsureParent {
		if !allowedParents[approved.Path] {
			return fmt.Errorf("fileversion: the parent row %q does not belong to the selection: %w",
				approved.Path, ErrInvalid)
		}
		// A parent row names the exact directory the plan creates and the
		// exact absence it expects: no object, no size, a real mode.
		if approved.DesiredF == nil || approved.DesiredF.Type != fileTypeDirectory ||
			approved.DesiredF.Blob != nil || approved.DesiredF.Size != 0 || approved.DesiredF.Mode == 0 || approved.DesiredF.Mode&^0o7777 != 0 {
			return fmt.Errorf("fileversion: the parent row %q does not name an exact directory state: %w",
				approved.Path, ErrInvalid)
		}
		if approved.ExpectedF.Type != fileTypeAbsent || approved.ExpectedF.Blob != nil || approved.ExpectedF.Size != 0 || approved.ExpectedF.Mode != 0 {
			return fmt.Errorf("fileversion: the parent row %q does not expect an exact absence: %w",
				approved.Path, ErrInvalid)
		}
		return nil
	}
	if !allowedFiles[approved.Path] {
		return fmt.Errorf("fileversion: the row %q does not belong to the selected target or source: %w",
			approved.Path, ErrInvalid)
	}
	// The action of a row is the one action its approval names, and the
	// action has to fit the witnessed preimage: a path the plan expects
	// absent is created, a path it expects present is replaced, and the
	// two are never interchanged.
	if action == writeActionCreate && approved.ExpectedF.Type != fileTypeAbsent {
		return fmt.Errorf("fileversion: the row %q creates over an expected present path: %w",
			approved.Path, ErrInvalid)
	}
	if action == writeActionReplace && approved.ExpectedF.Type == fileTypeAbsent {
		return fmt.Errorf("fileversion: the row %q replaces an expected absent path: %w",
			approved.Path, ErrInvalid)
	}
	want, inTarget := desired[approved.Path]
	if !inTarget {
		if action != writeActionDelete {
			return fmt.Errorf("fileversion: the row %q requests %q for a path the target does not hold: %w",
				approved.Path, action, ErrInvalid)
		}
		// A deletion names the exact absent state it wants: a delete row
		// without a desired state proves nothing about the absence.
		if approved.DesiredF == nil || approved.DesiredF != nil && *approved.DesiredF != (FileState{Type: fileTypeAbsent}) {
			return fmt.Errorf("fileversion: the delete row %q names no exact absent desired state: %w",
				approved.Path, ErrInvalid)
		}
		return nil
	}
	if action != writeActionCreate && action != writeActionReplace {
		return fmt.Errorf("fileversion: the row %q requests %q for a path the target holds: %w",
			approved.Path, action, ErrInvalid)
	}
	blob := want.Hash.String()
	wantState := FileState{Type: fileTypeRegular, Blob: &blob, Size: want.Size, Mode: want.Mode}
	if approved.DesiredF == nil || !sameFileState(*approved.DesiredF, wantState) {
		return fmt.Errorf("fileversion: the row %q does not match the target's file state: %w",
			approved.Path, ErrInvalid)
	}
	return nil
}

// switchSelectionPaths narrows the paths of the plan to the selection.
//
// A single file is one path, a directory is the paths under it, and a
// whole tree is every path.
func switchSelectionPaths(selection Selection, paths []string) []string {
	switch selection.Action {
	case switchActionSingleFile:
		return []string{selection.Path}
	case switchActionDirectory:
		prefix := strings.TrimSuffix(selection.Path, "/") + "/"
		var out []string
		for _, name := range paths {
			if strings.HasPrefix(name, prefix) {
				out = append(out, name)
			}
		}
		return out
	default:
		return paths
	}
}

// switchRowFor builds the row of one path.
//
// The row names the state the site holds and the state the target holds.
// A path the site does not hold is created, a path it holds is replaced
// and a path the target does not hold is removed. A path the site
// already holds in the shape of the target is a checked no-write.
func (w *Workspace) switchRowFor(ctx context.Context, seat *Seat, plan SwitchPlan, name string,
	desired map[string]Entry) (switchRow, bool, error) {
	read, err := w.ReadForUpdate(ctx, seat, UpdateRequest{Path: name, Copy: plan.Copy})
	if err != nil {
		return switchRow{}, false, err
	}
	want, held := desired[name]
	if !held {
		if read.Absent {
			if plan.Selection.Action != switchActionSingleFile {
				return switchRow{}, false, nil
			}
			// A path neither the site nor the target holds is an equal
			// absence for a single-file switch: a checked no-write that
			// still carries the provenance of the selected path.
			absent := FileState{Type: fileTypeAbsent}
			row := PlanRow{
				Path:           name,
				AllowedActions: []string{writeActionDelete},
				ExpectedF:      absent,
				DesiredF:       &absent,
				ReadID:         read.Credential.ReadID,
			}
			return switchRow{path: name, row: row}, true, nil
		}
		absent := FileState{Type: fileTypeAbsent}
		row := PlanRow{
			Path:           name,
			AllowedActions: []string{writeActionDelete},
			ExpectedF:      read.Credential.State,
			DesiredF:       &absent,
			ReadID:         read.Credential.ReadID,
		}
		return switchRow{path: name, action: writeActionDelete, row: row}, true, nil
	}
	blob := want.Hash.String()
	state := FileState{Type: fileTypeRegular, Blob: &blob, Size: want.Size, Mode: want.Mode}
	if !read.Absent && sameFileState(read.Credential.State, state) {
		// The site already holds the content of the target: the row is
		// checked after the restore, it is not written.
		row := PlanRow{
			Path:           name,
			AllowedActions: []string{writeActionReplace},
			ExpectedF:      read.Credential.State,
			DesiredF:       &state,
			ReadID:         read.Credential.ReadID,
		}
		return switchRow{path: name, row: row}, true, nil
	}
	data, err := w.captureBlob(blob)
	if err != nil {
		return switchRow{}, false, fmt.Errorf("fileversion: read the target object of %q: %w", name, err)
	}
	action := writeActionReplace
	if read.Absent {
		action = writeActionCreate
	}
	row := PlanRow{
		Path:           name,
		AllowedActions: []string{action},
		ExpectedF:      read.Credential.State,
		DesiredF:       &state,
		MaxNewBytes:    int64(len(data)),
		ReadID:         read.Credential.ReadID,
	}
	return switchRow{path: name, action: action, row: row, data: data, mode: want.Mode}, true, nil
}

// switchAncestorRows builds the rows of the missing ancestors.
//
// A path whose parent does not exist needs the parent first, and the
// write service creates exactly one approved component per call. The
// ancestors are created from the top down, so every one of them has a
// parent by the time it is created.
func (w *Workspace) switchAncestorRows(ctx context.Context, plan SwitchPlan,
	rows []switchRow) ([]switchRow, error) {
	root, err := openWriteDir(w.path)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var ancestors []switchRow
	seen := map[string]bool{}
	for _, row := range rows {
		if row.action == writeActionDelete {
			continue
		}
		parent := path.Dir(row.path)
		if parent == "." || parent == "/" {
			continue
		}
		var missing []string
		for current := parent; current != "." && current != "/"; current = path.Dir(current) {
			info, err := root.Lstat(current)
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					return nil, fmt.Errorf("fileversion: the ancestor %q of %q may not be stat'ed: %w",
						current, row.path, err)
				}
				missing = append(missing, current)
				continue
			}
			if !info.IsDir() {
				return nil, fmt.Errorf("fileversion: the ancestor %q of %q is not a directory: %w",
					current, row.path, ErrUnsupportedPathType)
			}
			break
		}
		slices.Reverse(missing)
		for _, name := range missing {
			if seen[name] {
				continue
			}
			seen[name] = true
			absent := FileState{Type: fileTypeAbsent}
			directory := FileState{Type: fileTypeDirectory, Mode: 0o755}
			ancestors = append(ancestors, switchRow{
				path:   name,
				action: writeActionEnsureParent,
				mode:   0o755,
				row: PlanRow{
					Path:              name,
					AllowedActions:    []string{writeActionEnsureParent},
					ExpectedF:         absent,
					DesiredF:          &directory,
					AllowedNewParents: []string{name},
					ReadID:            readIDOf(UpdateRequest{Path: name, Copy: plan.Copy}, absent),
				},
			})
		}
	}
	return ancestors, nil
}

// preflightSwitch checks every row of the plan of a switch.
//
// The check is all or nothing: the first row that cannot be checked stops
// the whole plan, and a refused plan wrote nothing.
//
// A site path that is a link, a special file or a directory where the
// target holds a file is refused. A site file that is not in the library
// is an original nobody verified: the switch may not overwrite it and it
// may not call it absent either. A site file that is larger than the
// bound of the scope is refused as well.
func (w *Workspace) preflightSwitch(ctx context.Context, req SwitchApplyRequest, rows []switchRow) error {
	root, err := openWriteDir(w.path)
	if err != nil {
		return err
	}
	defer root.Close()
	limit := req.Plan.Scope.Rules.MaxFileBytes
	// The parents the plan creates. A file row whose parent is missing on
	// the site needs one of them, and it has to come before the file.
	parents := map[string]bool{}
	for _, row := range rows {
		if row.action == writeActionEnsureParent {
			parents[row.path] = true
		}
	}
	seenParent := map[string]bool{}
	// The ordinal the write service will give every real write: a checked
	// no-write row takes no number, so the bound on writes is agreed
	// against the real writes before anything is written.
	writes := int64(0)
	if req.Limits.MaxPaths > 0 && int64(len(rows)) > req.Limits.MaxPaths {
		return fmt.Errorf("fileversion: the plan names %d paths, past the bound of %d: %w",
			len(rows), req.Limits.MaxPaths, ErrOutputLimit)
	}
	for i, row := range rows {
		if err := validChangePath(row.path); err != nil {
			return fmt.Errorf("fileversion: the row %q names an unusable path: %w", row.path, ErrInvalid)
		}
		if w.protectedPath(row.path) {
			return fmt.Errorf("fileversion: the path %q is protected: %w", row.path, ErrOutsideScope)
		}
		if row.action != "" {
			writes++
			if req.Limits.MaxWrites > 0 && writes > req.Limits.MaxWrites {
				return fmt.Errorf("fileversion: the row %d of the plan is past the bound of %d writes: %w",
					i+1, req.Limits.MaxWrites, ErrOutputLimit)
			}
		}
		if row.action == writeActionCreate || row.action == writeActionReplace {
			// The same bounds the write service checks at the mutation point.
			pastLimit := req.Limits.MaxFileBytes > 0 && int64(len(row.data)) > req.Limits.MaxFileBytes
			pastRow := row.row.MaxNewBytes > 0 && int64(len(row.data)) > row.row.MaxNewBytes
			if pastLimit || pastRow {
				return fmt.Errorf("fileversion: the new content of %q is %d bytes, past the bound of the row or of the limits: %w",
					row.path, len(row.data), ErrOutputLimit)
			}
		}
		if row.action == writeActionEnsureParent {
			// The parent's own ancestors must exist or be created earlier,
			// the approval must name this parent, and the directory must be
			// absent now.
			if err := preflightAncestors(root, row.path, parents, seenParent); err != nil {
				return err
			}
			if !slices.Contains(row.row.AllowedNewParents, row.path) {
				return fmt.Errorf("fileversion: the approval does not name the parent %q: %w", row.path, ErrApprovalStale)
			}
			if row.row.ExpectedF.Type != fileTypeAbsent {
				return fmt.Errorf("fileversion: the parent row %q expects a non-absent state: %w", row.path, ErrInvalid)
			}
			wantReadID := readIDOf(UpdateRequest{Path: row.path, Copy: req.Plan.Copy}, FileState{Type: fileTypeAbsent})
			if row.row.ReadID != "" && row.row.ReadID != wantReadID {
				return fmt.Errorf("fileversion: the approval of parent %q was built from the read %q: %w",
					row.path, row.row.ReadID, ErrApprovalStale)
			}
			_, err := root.Lstat(row.path)
			switch {
			case err == nil:
				return fmt.Errorf("fileversion: the ancestor %q exists: %w", row.path, ErrWriteConflict)
			case errors.Is(err, fs.ErrNotExist):
			default:
				return fmt.Errorf("fileversion: the ancestor %q may not be stat'ed: %w", row.path, err)
			}
			seenParent[row.path] = true
			continue
		}
		if req.Plan.Scope.Excluded(row.path) && !parents[row.path] {
			return fmt.Errorf("fileversion: the path %q is outside the scope of the switch: %w",
				row.path, ErrUnsupportedPathType)
		}
		// Every component between the root and the file has to be a
		// directory the site holds now or a parent an earlier row of the
		// plan creates.
		if err := preflightAncestors(root, row.path, parents, seenParent); err != nil {
			return err
		}
		read, err := w.ReadForUpdate(ctx, req.Seat, UpdateRequest{Path: row.path, Copy: req.Plan.Copy})
		if err != nil {
			return err
		}
		if read.Credential.State.Type == fileTypeRegular && read.Credential.State.Blob == nil {
			return fmt.Errorf("fileversion: the file %q is not in the library: %w",
				row.path, ErrUnreadablePreimage)
		}
		if limit > 0 && read.Credential.State.Size > uint64(limit) {
			return fmt.Errorf("fileversion: the path %q is %d bytes, past the bound %d: %w",
				row.path, read.Credential.State.Size, limit, ErrOutputLimit)
		}
		if !sameFileState(read.Credential.State, row.row.ExpectedF) {
			return fmt.Errorf("fileversion: the path %q changed under the plan: %w",
				row.path, ErrStaleRead)
		}
		if row.row.ReadID != "" && row.row.ReadID != read.Credential.ReadID {
			return fmt.Errorf("fileversion: the approval of %q was built from the read %q, the site reads %q: %w",
				row.path, row.row.ReadID, read.Credential.ReadID, ErrApprovalStale)
		}
	}
	return nil
}

// preflightAncestors checks that every component between the root and a
// path of the plan is a directory the site holds now or a parent an
// earlier row of the plan creates.
func preflightAncestors(root writeDir, name string, parents, seenParent map[string]bool) error {
	// The whole chain is inspected: the nearest directory that exists does
	// not end the check, because a link or a file further up is still an
	// ancestor the write would install through.
	for current := path.Dir(name); current != "." && current != "/"; current = path.Dir(current) {
		info, err := root.Lstat(current)
		switch {
		case err == nil:
			if info.Mode()&fs.ModeSymlink != 0 {
				return fmt.Errorf("fileversion: the ancestor %q is a link: %w", current, ErrUnsupportedPathType)
			}
			if !info.IsDir() {
				return fmt.Errorf("fileversion: the ancestor %q is not a directory: %w", current, ErrUnsupportedPathType)
			}
		case errors.Is(err, fs.ErrNotExist):
			if !parents[current] {
				return fmt.Errorf("fileversion: the ancestor %q of %q does not exist and the plan creates none: %w",
					current, name, ErrOutsideScope)
			}
			if !seenParent[current] {
				return fmt.Errorf("fileversion: the parent %q is created after the row that needs it: %w",
					current, ErrInvalid)
			}
		default:
			return fmt.Errorf("fileversion: the ancestor %q may not be stat'ed: %w", current, err)
		}
	}
	return nil
}

// reserveSwitchCapacity reserves the space the materialization needs.
//
// The bytes the new content takes, the inodes it needs and the recovery
// space that protects the old content are allocated before the first
// write. A sample of the free space is not a reservation.
func (w *Workspace) reserveSwitchCapacity(ctx context.Context, req SwitchApplyRequest,
	rows []switchRow, conflictRef *RecordRef) ([]string, error) {
	if req.Capacity == nil {
		return nil, fmt.Errorf("fileversion: the switch reserves no capacity: %w", ErrReserveUnavailable)
	}
	var need int64
	var inodes uint64
	var recovery int64
	for _, row := range rows {
		if row.action == writeActionDelete {
			continue
		}
		need += int64(len(row.data))
		inodes++
	}
	// The recovery space protects the old content the writes destroy: the
	// bytes the site holds at every row that really writes, deletions
	// included. A sample of the free space is not a reservation, and
	// neither is a recovery allocation of zero over content that is about
	// to be destroyed. The caller's bound caps the total of both arenas.
	for _, row := range rows {
		if row.action == "" || row.action == writeActionEnsureParent {
			continue
		}
		recovery += int64(row.row.ExpectedF.Size)
	}
	if req.Limits.MaxRecoveryBytes > 0 && recovery > req.Limits.MaxRecoveryBytes {
		return nil, fmt.Errorf("fileversion: the switch needs %d bytes of recovery space, past the bound of %d: %w",
			recovery, req.Limits.MaxRecoveryBytes, ErrOutputLimit)
	}
	if req.Limits.MaxRecoveryBytes > 0 && need+recovery > req.Limits.MaxRecoveryBytes && need > 0 {
		return nil, fmt.Errorf("fileversion: the switch needs %d bytes of new content and %d of recovery, past the bound of %d: %w",
			need, recovery, req.Limits.MaxRecoveryBytes, ErrOutputLimit)
	}
	if req.Limits.MaxRecoveryBytes > 0 && recovery == 0 && need == 0 {
		for _, row := range rows {
			if row.action == writeActionDelete {
				recovery += int64(row.row.ExpectedF.Size)
			}
		}
	}
	allocations := make([]Allocation, 0, 2)
	for _, class := range []string{"workspace", "recovery"} {
		arena, ok := req.Capacity.plan.arenaOf(class)
		if !ok {
			return nil, fmt.Errorf("fileversion: the %s class has no arena: %w", class, ErrUnsupported)
		}
		bytes := need
		if class == "recovery" {
			bytes = recovery
			if bytes < need {
				bytes = need
			}
		}
		allocations = append(allocations, Allocation{
			ReservationID:   switchReservationID(req.Plan.Operation, class),
			FsID:            arena.FsID,
			Class:           class,
			ArenaID:         arena.ArenaID,
			AllocatedBytes:  bytes,
			AllocatedInodes: inodes,
		})
	}
	ask := ReserveAsk{
		Project:     w.project,
		OwnerOp:     req.Plan.Operation,
		Copy:        req.Plan.Copy,
		Limits:      req.Limits,
		Allocations: allocations,
	}
	// The reservation is the first record the application appends, and the
	// capacity is allocated outside the project lock: the lane is read
	// again under the lock of that append.
	out, err := req.Capacity.reserveWith(ctx, w.store, string(switchChildOp(req.Plan.Operation, ":reserve")), ask,
		func(idx *index) error {
			return checkSwitchLaneAuthority(idx, req.Plan.Operation, conflictRef, req.Plan.Obligation, req.Plan.Copy)
		})
	if err != nil {
		return nil, err
	}
	return out.ReservationIDs, nil
}

// commitSwitchStop makes the stop proof of the writers durable.
//
// The proof is written under its own operation and names the preparation
// as its owner: the preparation is the operation whose writers stopped.
func (w *Workspace) commitSwitchStop(ctx context.Context, req SwitchApplyRequest, proof StopProof) (RecordRef, error) {
	// The proof names the operation whose writers stopped. The operation
	// of the switch is the preparation, so an evidence that names no
	// operation at all belongs to it.
	if proof.Stop.OperationID == "" {
		proof.Stop.OperationID = switchPrepareOp(req.Plan.Operation)
	}
	ask := &StoppedAsk{
		Project: w.project,
		OwnerOp: switchPrepareOp(req.Plan.Operation),
		Copy:    req.Plan.Copy,
		Proof:   proof,
	}
	out := &StoppedOut{AtUTCns: timeNow().UnixNano()}
	op := switchChildOp(req.Plan.Operation, ":stopped")
	var ref RecordRef
	err := w.withProject(ctx, func(idx *index) error {
		if _, err := w.appendSwitchRecord(op, ask, out, nil); err != nil {
			return err
		}
		ref = RecordRef{Seq: w.store.idx.seq, Op: string(op), Step: "stopped"}
		return nil
	})
	if err != nil {
		return RecordRef{}, err
	}
	return ref, nil
}

// switchPlanOp names the operation of the plan parts of a switch.
//
// The parts of a plan carry no authority, so they live under an operation
// of their own: the operation of the switch holds the request alone.
func switchPlanOp(op OperationID) OperationID { return switchChildOp(op, ":plan") }

// switchPrepareOp names the operation of the preparation of a switch.
//
// The preparation and the writes of the materialization share it: the
// write service finds the preparation through the operation of the write.
func switchPrepareOp(op OperationID) OperationID { return switchChildOp(op, ":prepare") }

// switchChildOp names a child operation of a switch. The plain suffix is
// kept while the ID stays inside the bound of an operation ID; a longer
// operation gets its suffix digested into a fixed-width tail, so the
// child IDs of a 121-character operation are valid and distinct.
func switchChildOp(op OperationID, suffix string) OperationID {
	if len(op)+len(suffix) <= 128 {
		return op + OperationID(suffix)
	}
	sum := sha256.Sum256([]byte(string(op) + suffix))
	return op[:128-len(suffix)-11] + OperationID("-"+hex.EncodeToString(sum[:5])+suffix)
}

// switchReservationID names the reservation of one class of a switch.
//
// A reservation ID is a file name: it holds the letters, the digits, the
// dot, the dash and the underscore only. A long operation is not cut to
// the bound, which would fold two classes into one ID: its tail is
// digested into a fixed-width suffix, so two classes of one operation
// and two operations never share a reservation ID.
func switchReservationID(op OperationID, class string) string {
	clean := strings.ReplaceAll(string(op), ":", "-")
	name := clean + "-" + class
	if len(name) > 64 {
		sum := sha256.Sum256([]byte(name))
		name = clean[:64-len(class)-12] + "-" + hex.EncodeToString(sum[:5]) + "-" + class
	}
	return name
}

// switchResultImage builds the result image the preparation describes.
//
// For a whole switch the result is the existing target node. For a
// single-file switch the result is a private candidate N derived from the
// saved source P with only the selected path p replaced by the donor S's
// state (or deleted where S omits p): Kind="new", Parent=P, Origin={S,[p]}.
// Any newly staged tree objects are merged into staged and published with
// restore_prepared.
func (w *Workspace) switchResultImage(ctx context.Context, plan SwitchPlan,
	rows []switchRow) (NodeImage, map[Hash]stagedObject, error) {
	if plan.Selection.Action != switchActionSingleFile {
		targetRoot, err := w.nodeRoot(ctx, plan.Target.NodeID)
		if err != nil {
			return NodeImage{}, nil, fmt.Errorf("fileversion: read the tree of the target: %w", err)
		}
		return NodeImage{Kind: "existing", NodeID: plan.Target.NodeID, Tree: targetRoot.String()}, nil, nil
	}
	sourceRoot, err := w.nodeRoot(ctx, plan.Source)
	if err != nil {
		return NodeImage{}, nil, fmt.Errorf("fileversion: read the tree of the saved source: %w", err)
	}
	changes := make([]Change, 0, len(rows))
	origin := &ImageOrigin{NodeID: plan.Target.NodeID, Paths: []string{plan.Selection.Path}}
	for _, row := range rows {
		if row.row.DesiredF == nil || row.action == writeActionEnsureParent {
			continue
		}
		switch row.row.DesiredF.Type {
		case fileTypeAbsent:
			changes = append(changes, Change{Path: row.path, Delete: true})
		case fileTypeRegular:
			if row.row.DesiredF.Blob == nil {
				return NodeImage{}, nil, fmt.Errorf("fileversion: the row of %q names no content: %w", row.path, ErrInvalid)
			}
			data, err := w.captureBlob(*row.row.DesiredF.Blob)
			if err != nil {
				return NodeImage{}, nil, fmt.Errorf("fileversion: read the target object of %q: %w", row.path, err)
			}
			hash, err := parseHash(*row.row.DesiredF.Blob)
			if err != nil {
				return NodeImage{}, nil, err
			}
			changes = append(changes, Change{
				Path: row.path, Src: Source{Data: data}, Hash: hash, Mode: row.row.DesiredF.Mode,
			})
		default:
			return NodeImage{}, nil, fmt.Errorf("fileversion: the row of %q names a %q state: %w",
				row.path, row.row.DesiredF.Type, ErrInvalid)
		}
	}
	staged, root, err := w.store.nodeStage(NodeRequest{Changes: changes}, nodeState{parentRoot: sourceRoot})
	if err != nil {
		return NodeImage{}, nil, fmt.Errorf("fileversion: stage the result of the switch: %w", err)
	}
	image := NodeImage{
		Kind: "new", Parent: plan.Source, Tree: root.String(),
		Origin: origin, Role: "restoreResult",
		// The initial description of the result is part of the candidate:
		// the preparation pins it and the frame installs it as the first
		// revision of the node.
		DescriptionText: rollbackDescription(plan.Target.NodeID, plan.Selection.Path),
	}
	return image, staged, nil
}

// commitRestorePrepared seals the plan of a switch and commits its
// preparation.
//
// The preparation verifies the predicates of the preflight, the seal of
// the plan and the state of the copy. It pins the saved source, the
// target and the actual old site objects, it reserves the line numbers the
// commit lane needs, and it describes the private result of the restore
// as the saved source with the plan's paths replaced.
func (w *Workspace) commitRestorePrepared(ctx context.Context, req SwitchApplyRequest,
	rows []switchRow, reservations []string, conflictRef *RecordRef) (RecordRef, error) {
	planRows := make([]PlanRow, 0, len(rows))
	for _, row := range rows {
		planRows = append(planRows, row.row)
	}
	planID := string(switchPlanOp(req.Plan.Operation))
	seal, err := SealPlanRows(planID, planRows)
	if err != nil {
		return RecordRef{}, err
	}
	siteTree, staged, err := w.switchSiteTree(rows)
	if err != nil {
		return RecordRef{}, err
	}
	sourceRef, err := w.switchSourceRef(ctx, req.Plan)
	if err != nil {
		w.store.discardStaged(staged)
		return RecordRef{}, err
	}
	result, candidateStaged, err := w.switchResultImage(ctx, req.Plan, rows)
	if err != nil {
		w.store.discardStaged(staged)
		return RecordRef{}, err
	}
	// The candidate's tree objects become durable with the preparation.
	for hash, object := range candidateStaged {
		if _, exists := staged[hash]; !exists {
			staged[hash] = object
		} else {
			_ = removeObjectTemp(w.store.fs, object.tmp)
		}
	}
	var requirement *ProgramRequirement
	if req.Load != nil {
		requirement = &ProgramRequirement{
			OperationID: req.Load.LoadOp,
			Target:      req.Load.TargetProgram.EngineeringProjectID,
			Hash:        req.Load.ExpectedTree,
		}
	}
	var prepared RecordRef
	err = w.withProject(ctx, func(idx *index) error {
		// The authority is read again under the lock, right before the
		// preparation lands: the operation was not cancelled, no other lane
		// of its conflict started, the exits of the duty still prove the
		// plan, the seat is still the acquisition of the copy, the holder
		// still owns the duty, and the copy is still bound where the plan
		// found it. A handoff, a claim or a bind between the preflight and
		// this point stops the switch with nothing written.
		if err := checkSwitchLaneAuthority(idx, req.Plan.Operation, conflictRef, req.Plan.Obligation, req.Plan.Copy); err != nil {
			return err
		}
		if err := req.Seat.checkLive(req.Seat, req.Plan.Copy.CopyID); err != nil {
			return err
		}
		if duty, ok := idx.ext.obligations[string(req.Plan.Obligation)]; ok && duty.Owner != req.Plan.Owner {
			return fmt.Errorf("fileversion: the duty %q belongs to the holder %q at the epoch %d, the plan was made by %q at the epoch %d: %w",
				req.Plan.Obligation, duty.Owner.HolderID, duty.Owner.ClaimEpoch, req.Plan.Owner.HolderID, req.Plan.Owner.ClaimEpoch, ErrInvalid)
		}
		if state, ok := idx.ext.copies[req.Plan.Copy.CopyID]; ok {
			bound := req.Plan.Head
			if r, ok := idx.receipts[receiptKey{string(req.Plan.Operation), "switch_request"}]; ok {
				var ask SwitchRequestAsk
				if decodeCanonicalShape(r.ask, &ask) == nil {
					bound = ask.Base.Version.NodeID
				}
			}
			if state.Generation != req.Plan.Generation || (state.Node != 0 && state.Node != req.Plan.Head && state.Node != req.Plan.Source && state.Node != bound) {
				return fmt.Errorf("fileversion: the copy %q moved to v%v/g%d under the plan (made at v%v/g%d): %w",
					req.Plan.Copy.CopyID, state.Node, state.Generation, req.Plan.Head, req.Plan.Generation, ErrBindingConfirmationRequired)
			}
		}
		partAsk := &PlanPartAsk{
			Project: w.project,
			OwnerOp: req.Plan.Operation,
			PlanID:  planID,
			Index:   0,
			Rows:    planRows,
		}
		partOut := &PlanPartOut{
			AtUTCns:  timeNow().UnixNano(),
			Digest:   planPartDigest(planRows),
			RowCount: uint64(len(planRows)),
		}
		if _, err := w.appendSwitchRecord(switchPlanOp(req.Plan.Operation), partAsk, partOut, nil); err != nil {
			return err
		}
		ask := &RestorePreparedAsk{
			Project:            w.project,
			SourceRef:          sourceRef,
			SourceC:            req.Plan.Copy,
			OldG:               req.Plan.Generation,
			NewG:               req.Plan.Generation + 1,
			P:                  req.Plan.Source,
			TargetV:            req.Plan.Target,
			Selection:          req.Plan.Selection,
			SourceScope:        req.Plan.Scope.Rules,
			TargetScope:        req.Plan.Scope.Rules,
			Seal:               seal,
			SiteBeforeTree:     siteTree,
			ResultI:            &result,
			Consent:            req.Consent,
			ReservationIDs:     reservations,
			ProgramRequirement: requirement,
			ConflictRef:        conflictRef,
		}
		out := &RestorePreparedOut{
			AtUTCns:   timeNow().UnixNano(),
			SpareLine: idx.nextLine,
			NewLine:   idx.nextLine + 1,
		}
		if _, err := w.appendSwitchRecord(switchPrepareOp(req.Plan.Operation), ask, out, staged); err != nil {
			return err
		}
		prepared = RecordRef{Seq: w.store.idx.seq, Op: string(switchPrepareOp(req.Plan.Operation)), Step: "restore_prepared"}
		return nil
	})
	if err != nil {
		w.store.discardStaged(staged)
		return RecordRef{}, err
	}
	return prepared, nil
}

// switchSiteTree builds the tree of the old site objects.
//
// The tree holds the bytes the site really holds, not the bytes a paired
// export holds: a program export does not protect the bytes on the disk.
func (w *Workspace) switchSiteTree(rows []switchRow) (string, map[Hash]stagedObject, error) {
	changes := make([]Change, 0, len(rows))
	for _, row := range rows {
		if row.action == "" {
			// The site already holds the content of the target: the row
			// destroys nothing, so its bytes need no recovery reference.
			continue
		}
		if row.row.ExpectedF.Type != fileTypeRegular || row.row.ExpectedF.Blob == nil {
			continue
		}
		hash, err := parseHash(*row.row.ExpectedF.Blob)
		if err != nil {
			return "", nil, err
		}
		data, err := w.captureBlob(*row.row.ExpectedF.Blob)
		if err != nil {
			return "", nil, fmt.Errorf("fileversion: read the old site object of %q: %w", row.path, err)
		}
		changes = append(changes, Change{
			Path: row.path,
			Src:  Source{Data: data},
			Hash: hash,
			Mode: row.row.ExpectedF.Mode,
		})
	}
	staged, root, err := w.store.nodeStage(NodeRequest{Changes: changes}, nodeState{parentRoot: emptyTreeHash})
	if err != nil {
		return "", nil, fmt.Errorf("fileversion: stage the old site tree: %w", err)
	}
	return root.String(), staged, nil
}

// switchSourceRef returns the reference of the boundary save of the
// source of a switch.
func (w *Workspace) switchSourceRef(ctx context.Context, plan SwitchPlan) (RecordRef, error) {
	var ref RecordRef
	err := w.store.withReadIndex(ctx, func(idx *index) error {
		info, ok := idx.ext.records[recordKey(string(plan.Operation)+":source", "boundary_saved")]
		if !ok {
			return fmt.Errorf("fileversion: the switch %q has no source save: %w", plan.Operation, ErrNotFound)
		}
		ref = RecordRef{Seq: info.Seq, Op: string(plan.Operation) + ":source", Step: "boundary_saved"}
		return nil
	})
	return ref, err
}

// materializeSwitch runs the rows of a switch through the write service.
//
// The rows run one after the other. A row whose site changed under the
// plan is refused before it is written, and a write that the service
// refuses stops the materialization: the earlier writes stay real and
// the completion does not happen.
func (w *Workspace) materializeSwitch(ctx context.Context, req SwitchApplyRequest,
	rows []switchRow, conflictRef *RecordRef) ([]WriteReceipt, error) {
	var receipts []WriteReceipt
	// The ordinal is the number of the real write: the write service
	// numbers writes, and a checked no-write row takes no number. The
	// preflight counts the same way against the bound on writes.
	ordinal := uint64(0)
	for _, row := range rows {
		if row.action == "" {
			continue
		}
		ordinal++
		read, err := w.switchRead(ctx, req, row)
		if err != nil {
			return receipts, err
		}
		request := WriteRequest{
			Operation: switchPrepareOp(req.Plan.Operation),
			Ordinal:   ordinal,
			Row:       row.row,
			Read:      read,
			Grant:     req.Grant,
			Limits:    req.Limits,
			Data:      row.data,
			Mode:      row.mode,
		}
		if ordinal == 1 && conflictRef != nil {
			// The first live write is the last point before the site
			// changes: the exits of the duty are read again under the lock
			// of the intent and under the lock of the mutation.
			request.laneGuard = func(idx *index) error {
				return checkConflictDutyExits(idx, req.Plan.Obligation, req.Plan.Copy)
			}
		}
		var receipt WriteReceipt
		switch row.action {
		case writeActionCreate:
			receipt, err = w.Create(ctx, req.Seat, request)
		case writeActionReplace:
			receipt, err = w.Replace(ctx, req.Seat, request)
		case writeActionDelete:
			receipt, err = w.Delete(ctx, req.Seat, request)
		case writeActionEnsureParent:
			receipt, err = w.EnsureParent(ctx, req.Seat, request)
		default:
			err = fmt.Errorf("fileversion: the row of %q takes no action: %w", row.path, ErrInvalid)
		}
		if receipt.Operation != "" {
			receipts = append(receipts, receipt)
		}
		if err != nil {
			return receipts, err
		}
	}
	return receipts, nil
}

// switchRead reads the credential of one row.
//
// A row that creates a missing ancestor has no file to read: the
// credential stands for the witnessed absence of the path. Every other
// row is read again and the state has to be the state the plan sealed.
func (w *Workspace) switchRead(ctx context.Context, req SwitchApplyRequest, row switchRow) (ReadCredential, error) {
	if row.action == writeActionEnsureParent {
		state := FileState{Type: fileTypeAbsent}
		return ReadCredential{
			ReadID:    readIDOf(UpdateRequest{Path: row.path, Copy: req.Plan.Copy}, state),
			HostRunNo: req.Plan.Copy.Generation,
			Copy:      req.Plan.Copy,
			Path:      row.path,
			State:     state,
		}, nil
	}
	read, err := w.ReadForUpdate(ctx, req.Seat, UpdateRequest{Path: row.path, Copy: req.Plan.Copy})
	if err != nil {
		return ReadCredential{}, err
	}
	if !sameFileState(read.Credential.State, row.row.ExpectedF) {
		return ReadCredential{}, fmt.Errorf("fileversion: the path %q changed under the plan: %w",
			row.path, ErrStaleRead)
	}
	return read.Credential, nil
}

// checkSwitchResult checks the final state of the selected paths.
//
// The check covers the paths that changed and the paths that did not: a
// target entry that was already there has to be there as well, and a path
// the restore removed has to be gone. A path that holds a third state
// stops the completion.
func (w *Workspace) checkSwitchResult(ctx context.Context, req SwitchApplyRequest, rows []switchRow) error {
	for _, row := range rows {
		if row.action == writeActionEnsureParent || row.row.DesiredF == nil {
			continue
		}
		read, err := w.ReadForUpdate(ctx, req.Seat, UpdateRequest{Path: row.path, Copy: req.Plan.Copy})
		if err != nil {
			return fmt.Errorf("fileversion: the path %q may not be read after the switch: %w", row.path, err)
		}
		if !sameFileState(read.Credential.State, *row.row.DesiredF) {
			return fmt.Errorf("fileversion: the path %q holds a third state: %w", row.path, ErrWriteConflict)
		}
	}
	return nil
}

// writeReceiptRefs names the durable receipts of the writes of a switch.
func writeReceiptRefs(op OperationID, writes []WriteReceipt) []RecordRef {
	refs := make([]RecordRef, 0, len(writes))
	for _, write := range writes {
		refs = append(refs, RecordRef{
			Op:   writeOpID(op, writePurposeReceipt, write.Ordinal),
			Step: writePurposeReceipt,
		})
	}
	return refs
}

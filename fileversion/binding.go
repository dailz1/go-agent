package fileversion

// The binding transfer moves the binding of a copy: the line it shows, the
// root it belongs to and the expectation of the thread that drives it.
//
// The transfer is one frame. Every effect — the new registration, the new
// version, the thread's expectation, a completed decision and a queued
// notification — is installed together, so a reader never sees half of a
// move. The generation of the copy grows exactly once for a line switch, a
// root switch and a migration; adopting the generation the copy is already
// at updates the actor's expectation without growing it.

import (
	"context"
	"fmt"
)

// The authorized causes of a binding transfer.
const (
	// BindCauseRegister binds a registered copy for the first time.
	BindCauseRegister = "register"

	// BindCauseLineSwitch moves the copy to another line.
	BindCauseLineSwitch = "lineSwitch"

	// BindCauseRootSwitch moves the copy to another registered root.
	BindCauseRootSwitch = "rootSwitch"

	// BindCauseMigration moves the copy to another physical directory.
	BindCauseMigration = "migration"

	// BindCauseAdopt adopts the generation the copy is already at.
	BindCauseAdopt = "adopt"
)

// BindingTransfer is one request to move the binding of a copy.
type BindingTransfer struct {
	// Project names the project ledger the record belongs to.
	Project string

	// CopyID names the copy whose binding moves.
	CopyID string

	// Thread is the initiating thread. Only its own expectation moves.
	Thread ThreadRef

	// Cause is the authorized cause of the transfer.
	Cause string

	// Expectation is the exact state the transfer expects: the copy's
	// generation and line, and the thread's own expectation.
	Expectation Expectation

	// Registration is the root the copy is bound to after the transfer.
	Registration Registration

	// Version is the version the copy shows after the transfer.
	Version VersionRef

	// DecisionID names the decision this transfer completes.
	DecisionID string

	// DecisionFinish is the conflict decision the binding closes, when
	// the transfer lands the decision of a start conflict.
	DecisionFinish *DecisionFinish

	// Outbox is the notification this transfer queues.
	Outbox *OutboxItem

	// Operation names the record. A retry of the same transfer uses the
	// same name and the same content.
	Operation OperationID
}

// BindingResult is what a transfer installed.
type BindingResult struct {
	// Generation is the generation the copy is at after the transfer.
	Generation uint64

	// Expectation is the initiating thread's expectation after the
	// transfer.
	Expectation Expectation

	// AtUTCns is when the record committed.
	AtUTCns int64
}

// TransferBinding moves the binding of a copy.
//
// The transfer compares the exact old copy state and the initiating
// thread's expectation, requires an authorized cause and verifies both
// root registrations. One thread's progress never rewrites another
// thread's stale expectation: only the expectation of the initiating
// thread moves.
//
// The switch lane and the relocation lane call this: the host owns the
// decision, the version layer owns the frame.
func (w *Workspace) TransferBinding(ctx context.Context, req BindingTransfer) (BindingResult, error) {
	var result BindingResult
	err := w.withProject(ctx, func(idx *index) error {
		effect, generation, err := w.planTransfer(idx, req)
		if err != nil {
			return err
		}
		ask := &BindAsk{Project: req.Project, Effect: effect}
		out := &BindOut{AtUTCns: timeNow().UnixNano(), Generation: generation}
		if err := w.store.appendRecord(req.Operation, "bind", ask, out); err != nil {
			return err
		}
		result = BindingResult{
			Generation:  generation,
			Expectation: effect.ExpectedAfter,
			AtUTCns:     out.AtUTCns,
		}
		return nil
	})
	if err != nil {
		return BindingResult{}, err
	}
	return result, nil
}

// planTransfer checks the transfer against the ledger and builds the frame
// it installs.
func (w *Workspace) planTransfer(idx *index, req BindingTransfer) (BindEffect, uint64, error) {
	if req.Project == "" || req.Project != w.project {
		return BindEffect{}, 0, fmt.Errorf("fileversion: the transfer names the project %q, not %q: %w",
			req.Project, w.project, ErrInvalid)
	}
	if req.CopyID == "" {
		return BindEffect{}, 0, fmt.Errorf("fileversion: the transfer names no copy: %w", ErrInvalid)
	}
	if req.Thread.ThreadID == "" {
		return BindEffect{}, 0, fmt.Errorf("fileversion: the transfer names no thread: %w", ErrInvalid)
	}
	state, ok := idx.ext.copies[req.CopyID]
	if !ok {
		return BindEffect{}, 0, fmt.Errorf("fileversion: the copy %q is not registered: %w", req.CopyID, ErrNotFound)
	}
	if err := checkTransferState(idx, req, state); err != nil {
		return BindEffect{}, 0, err
	}
	if err := checkTransferVersion(idx, req); err != nil {
		return BindEffect{}, 0, err
	}
	generation, err := transferGeneration(req, state)
	if err != nil {
		return BindEffect{}, 0, err
	}
	if err := w.verifyTransferRoots(state, req.Registration); err != nil {
		return BindEffect{}, 0, err
	}
	oldGeneration := state.Generation
	effect := BindEffect{
		Reason:        req.Cause,
		CopyID:        req.CopyID,
		OldR:          &state.Registration,
		NewR:          req.Registration,
		OldGeneration: &oldGeneration,
		NewGeneration: generation,
		OldV:          &VersionRef{LineID: state.Line, NodeID: state.Node},
		NewV:          req.Version,
		Thread:        req.Thread,
		ExpectedBefore: &Expectation{
			CopyID:             req.CopyID,
			ExpectedLine:       state.Line,
			ExpectedGeneration: state.Generation,
			AnchorNode:         state.Node,
		},
		ExpectedAfter: Expectation{
			CopyID:             req.CopyID,
			ExpectedLine:       req.Version.LineID,
			ExpectedGeneration: generation,
			AnchorNode:         req.Version.NodeID,
		},
		DecisionID:     req.DecisionID,
		DecisionFinish: req.DecisionFinish,
		Outbox:         req.Outbox,
	}
	return effect, generation, nil
}

// checkTransferState compares the exact old copy state and the initiating
// thread's expectation.
//
// The thread that initiates the transfer must expect the copy to be where
// the copy is. A thread whose expectation is stale does not block the
// transfer, but it is not rewritten either.
func checkTransferState(idx *index, req BindingTransfer, state *copyState) error {
	if req.Expectation.CopyID != "" && req.Expectation.CopyID != req.CopyID {
		return fmt.Errorf("fileversion: the expectation names the copy %q: %w",
			req.Expectation.CopyID, ErrInvalid)
	}
	if req.Expectation.ExpectedGeneration != state.Generation {
		return fmt.Errorf("fileversion: the copy %q is at generation %d: %w",
			req.CopyID, state.Generation, ErrGenerationChanged)
	}
	if req.Expectation.ExpectedLine != state.Line {
		return fmt.Errorf("fileversion: the copy %q is on line %v: %w",
			req.CopyID, state.Line, ErrBindingConfirmationRequired)
	}
	recorded, ok := idx.ext.threads[threadKey(req.Thread)]
	if !ok {
		return fmt.Errorf("fileversion: the thread %q has no expectation: %w",
			req.Thread.ThreadID, ErrBindingConfirmationRequired)
	}
	if recorded.ExpectedGeneration != state.Generation || recorded.ExpectedLine != state.Line {
		return fmt.Errorf("fileversion: the thread %q expects generation %d on line %v: %w",
			req.Thread.ThreadID, recorded.ExpectedGeneration, recorded.ExpectedLine,
			ErrBindingConfirmationRequired)
	}
	return nil
}

// checkTransferVersion checks that the version the copy is moved to is a
// living node on the line the copy is moved to.
func checkTransferVersion(idx *index, req BindingTransfer) error {
	if req.Version.NodeID == 0 {
		return nil
	}
	node, ok := idx.nodes[req.Version.NodeID]
	if !ok || node.deleted {
		return fmt.Errorf("fileversion: the node %v: %w", req.Version.NodeID, ErrNotFound)
	}
	if req.Version.LineID != 0 && node.Line != req.Version.LineID {
		return fmt.Errorf("fileversion: the node %v is on the line %v, not %v: %w",
			req.Version.NodeID, node.Line, req.Version.LineID, ErrInvalid)
	}
	return nil
}

// transferGeneration computes the generation a transfer installs.
//
// A line switch, a root switch and a migration grow the generation exactly
// once. Adopting the generation the copy is already at, and the first
// binding of a registered copy, keep it.
func transferGeneration(req BindingTransfer, state *copyState) (uint64, error) {
	switch req.Cause {
	case BindCauseLineSwitch, BindCauseRootSwitch, BindCauseMigration:
		return state.Generation + 1, nil
	case BindCauseRegister, BindCauseAdopt:
		return state.Generation, nil
	default:
		return 0, fmt.Errorf("fileversion: the cause %q is not an authorized cause of a binding: %w",
			req.Cause, ErrInvalid)
	}
}

// verifyTransferRoots verifies both root registrations.
//
// The root the copy is bound to now and the root it is bound to after the
// transfer must both be registered in the central registry: a binding to
// an unknown root would leave the copy without a physical identity.
func (w *Workspace) verifyTransferRoots(state *copyState, next Registration) error {
	if err := w.verifyRegistration(state.Registration); err != nil {
		return err
	}
	if next.RegistrationID == state.Registration.RegistrationID {
		return nil
	}
	return w.verifyRegistration(next)
}

// verifyRegistration checks that the central registry knows a
// registration.
func (w *Workspace) verifyRegistration(registration Registration) error {
	if registration.RegistrationID == "" {
		return fmt.Errorf("fileversion: the root of the binding has no registration: %w", ErrInvalid)
	}
	if _, err := w.registry.copyIDs(registration.RegistrationID); err != nil {
		return fmt.Errorf("fileversion: the root %q is not registered: %w",
			registration.RegistrationID, ErrNotFound)
	}
	return nil
}

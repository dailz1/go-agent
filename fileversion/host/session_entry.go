package host

// The managed entry points of a session.
//
// The run lane, the switch lane and the outbox lane own the behavior of
// the entries below. This task wires the checks that hold for every
// managed entry point and refuses the entries whose machinery is not
// wired yet, so a caller never reaches half of a workflow.

import (
	"context"
	"fmt"

	"github.com/dailz1/go-agent/fileversion"
)

// NewRun prepares one managed run.
//
// The request must name a durable thread: an ephemeral run, a run without
// a thread and a history-based run are all refused.
//
// The preparation takes no seat and writes nothing: it builds the execution
// object and the barrier of the round-start result, and nothing else.
func (s *Session) NewRun(req RunRequest) (*Run, error) {
	if err := s.checkOpen(); err != nil {
		return nil, err
	}
	if err := requireExplicitThread(req.ThreadID); err != nil {
		return nil, err
	}
	return s.newRun(req), nil
}

// newRun prepares the execution object of one run.
//
// The preparation takes no seat and writes nothing: it builds the execution
// object and the channels of the round-start barrier, and nothing else.
func (s *Session) newRun(req RunRequest) *Run {
	run := &Run{
		session:       s,
		agent:         s.managed,
		request:       req,
		barrier:       newStartBarrier(),
		establishedCh: make(chan struct{}),
		over:          make(chan struct{}),
		scanDone:      make(chan struct{}),
		finished:      make(chan struct{}),
	}
	run.approvals = newApprovalMachine(run)
	run.gate = NewGate(s.registry, run)
	run.slot = s.registry.slot
	return run
}

// Status returns the committed status of the session.
//
// The status is read from the ledger: the outstanding obligations, the
// open conflicts, the operations that need a recovery and the delivery
// state of the notifications.
func (s *Session) Status(ctx context.Context) (SessionStatus, error) {
	if err := s.checkOpen(); err != nil {
		return SessionStatus{}, err
	}
	var ledger fileversion.LedgerState
	err := s.withProject(func() error {
		var err error
		ledger, err = s.ledger.ReadLedger(ctx)
		return err
	})
	if err != nil {
		return SessionStatus{}, err
	}
	status := SessionStatus{
		Namespace:     s.store.Namespace,
		Thread:        s.thread,
		Project:       s.project,
		Copy:          s.copyID,
		Registration:  s.registration,
		Obligations:   ledger.Obligations,
		Conflicts:     ledger.Conflicts,
		Pending:       ledger.Pending,
		Notifications: ledger.Notifications,
	}
	for _, copy := range ledger.Copies {
		if copy.CopyID == s.copyID {
			status.Generation = copy.Generation
			status.Line = copy.Line
		}
	}
	return status, nil
}

// Recover advances the recoverable work of the session.
//
// The recovery is wired by the recovery lane; until then the call
// refuses instead of reporting a recovery it did not do.
func (s *Session) Recover(ctx context.Context) (RecoveryReport, error) {
	if err := s.checkOpen(); err != nil {
		return RecoveryReport{}, err
	}
	return RecoveryReport{}, fmt.Errorf("fileversion/host: the recovery of the session is not wired yet: %w",
		ErrNotWired)
}

// CancelAndRedirect cancels the current run of a thread and moves the
// thread to another version.
//
// The redirect is wired by the redirect lane; until then the call
// refuses instead of freezing a run it cannot settle.
func (s *Session) CancelAndRedirect(ctx context.Context, req RedirectRequest) (OperationStatus, error) {
	if err := s.checkOpen(); err != nil {
		return OperationStatus{}, err
	}
	if err := requireExplicitThread(req.Thread); err != nil {
		return OperationStatus{}, err
	}
	return OperationStatus{}, fmt.Errorf("fileversion/host: the redirect of the thread %q is not wired yet: %w",
		req.Thread, ErrNotWired)
}

// ResolveStartConflict records one decision about a start conflict.
//
// The conflict decisions are wired by the switch lane; until then the
// call refuses instead of recording a decision it cannot act on.
func (s *Session) ResolveStartConflict(ctx context.Context, req ConflictDecision) (OperationStatus, error) {
	if err := s.checkOpen(); err != nil {
		return OperationStatus{}, err
	}
	if err := requireExplicitThread(req.Thread); err != nil {
		return OperationStatus{}, err
	}
	return OperationStatus{}, fmt.Errorf("fileversion/host: the decision about the conflict %q is not wired yet: %w",
		req.ConflictID, ErrNotWired)
}

// WaitOperation waits for one recorded operation.
//
// The delivery of the recorded operations is wired by the outbox lane;
// until then the call refuses instead of waiting for nothing.
func (s *Session) WaitOperation(ctx context.Context, id fileversion.OperationID) (OperationStatus, error) {
	if err := s.checkOpen(); err != nil {
		return OperationStatus{}, err
	}
	if id == "" {
		return OperationStatus{}, fmt.Errorf("fileversion/host: the wait names no operation: %w", ErrInvalidConfig)
	}
	return OperationStatus{}, fmt.Errorf("fileversion/host: the wait for the operation %q is not wired yet: %w",
		id, ErrNotWired)
}

// Close releases the session.
//
// The session closes only after its own work has stopped and the
// obligations permit the release. While work or an obligation is
// outstanding it returns ErrPendingWork and changes nothing: it never
// pretends that the cleanup completed.
//
// The session borrows the session store, so closing the session leaves
// the store and its ownership lease alone.
func (s *Session) Close(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return fmt.Errorf("fileversion/host: the session is closed: %w", ErrSessionClosed)
	}
	work := s.work
	owed := s.owedCaptures
	s.mu.Unlock()
	if work > 0 {
		return fmt.Errorf("fileversion/host: the session still owns %d runs: %w", work, fileversion.ErrPendingWork)
	}
	if owed > 0 {
		return fmt.Errorf("fileversion/host: the session still owes %d prepared records: %w",
			owed, fileversion.ErrPendingWork)
	}
	var ledger fileversion.LedgerState
	err := s.withProject(func() error {
		var err error
		ledger, err = s.ledger.ReadLedger(ctx)
		return err
	})
	if err != nil {
		return err
	}
	if len(ledger.Obligations) > 0 {
		return fmt.Errorf("fileversion/host: the session still owes %d obligations: %w",
			len(ledger.Obligations), fileversion.ErrPendingWork)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return fmt.Errorf("fileversion/host: the session is closed: %w", ErrSessionClosed)
	}
	if err := s.workspace.Close(); err != nil {
		return err
	}
	s.closed = true
	return nil
}

package host

// The run side of the managed session.
//
// The mandatory agent options of the session are installed last and are
// never replaced through managed execution. The hooks they carry hand the
// call to the run that owns the session right now, and they read the
// ledger of the project for the state they check.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/tool"
)

// toolHook is the mandatory tool hook of the session. It hands the call to
// the run that owns the session right now.
func (s *Session) toolHook(ctx context.Context, call agent.ToolHookCall) (string, error) {
	run := s.currentRun()
	if run == nil {
		return "", fmt.Errorf("fileversion/host: no managed run owns the tool call: %w", ErrNotWired)
	}
	return run.ToolHook(ctx, call)
}

// approvalFn is the mandatory approval callback of the session. It refuses
// when no managed run owns the call.
func (s *Session) approvalFn(info tool.ToolInfo, args json.RawMessage) bool {
	run := s.currentRun()
	if run == nil {
		return false
	}
	return run.Approval(info, args)
}

// roundContext is the mandatory round-context provider of the session.
//
// The provider is also the witness that the invocation entered the
// session: the kernel asks for the context only after it opened the thread
// session of the run.
func (s *Session) roundContext(ctx context.Context, req agent.RoundContextRequest) (string, error) {
	run := s.currentRun()
	if run == nil {
		return "", fmt.Errorf("fileversion/host: no managed run owns the round: %w", ErrNotWired)
	}
	if err := run.markDirectRequest(ctx); err != nil {
		return "", err
	}
	run.noteRound(req)
	return run.RoundContext(ctx, req)
}

// runExit is the mandatory exit callback of the session. It only copies the
// credential: the store and the ledger work happens outside it.
func (s *Session) runExit(token agent.SettlementToken) {
	run := s.currentRun()
	if run == nil {
		return
	}
	run.RunExited(token)
}

// currentRun returns the run that owns the session right now.
func (s *Session) currentRun() *Run {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current
}

// adopt makes the run the owner of the session's work.
func (s *Session) adopt(run *Run) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current = run
	s.work++
}

// release gives the session's work back.
func (s *Session) release(run *Run) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current == run {
		s.current = nil
	}
	if s.work > 0 {
		s.work--
	}
}

// threadRef names the durable thread the session serves.
func (s *Session) threadRef() fileversion.ThreadRef {
	return fileversion.ThreadRef{StoreNamespace: s.store.Namespace, ThreadID: s.thread}
}

// withProject runs one call into the version layer under the lock of the
// session.
//
// The workspace of the session refuses a second project lock instead of
// waiting for it: the host serializes its own calls here.
func (s *Session) withProject(fn func() error) error {
	s.projectMu.Lock()
	defer s.projectMu.Unlock()
	return fn()
}

// copySummary returns the registered copy the session drives.
func (s *Session) copySummary(ctx context.Context) (fileversion.CopySummary, error) {
	var ledger fileversion.LedgerState
	err := s.withProject(func() error {
		var err error
		ledger, err = s.ledger.ReadLedger(ctx)
		return err
	})
	if err != nil {
		return fileversion.CopySummary{}, err
	}
	for _, copy := range ledger.Copies {
		if copy.CopyID == s.copyID {
			return copy, nil
		}
	}
	return fileversion.CopySummary{}, fmt.Errorf("fileversion/host: the copy %q is not registered: %w",
		s.copyID, fileversion.ErrNotFound)
}

// threadExpectation returns the expectation of the session's thread.
//
// A thread without an expectation of the copy is refused: the host never
// guesses the state it admits against.
func (s *Session) threadExpectation(ctx context.Context) (fileversion.Expectation, error) {
	var ledger fileversion.LedgerState
	err := s.withProject(func() error {
		var err error
		ledger, err = s.ledger.ReadLedger(ctx)
		return err
	})
	if err != nil {
		return fileversion.Expectation{}, err
	}
	for _, thread := range ledger.Threads {
		if thread.Namespace == s.store.Namespace && thread.ThreadID == s.thread {
			return thread.Expectation, nil
		}
	}
	return fileversion.Expectation{}, fmt.Errorf("fileversion/host: the thread %q expects no copy: %w",
		s.thread, fileversion.ErrBindingConfirmationRequired)
}

// copyState returns the state of the copy the session drives.
func (s *Session) copyState(ctx context.Context) (fileversion.CopyState, error) {
	copy, err := s.copySummary(ctx)
	if err != nil {
		return fileversion.CopyState{}, err
	}
	return fileversion.CopyState{
		CopyID:         copy.CopyID,
		RegistrationID: copy.Registration.RegistrationID,
		Generation:     copy.Generation,
	}, nil
}

// admittedVersion returns the version the copy shows right now.
func (s *Session) admittedVersion(ctx context.Context) (fileversion.VersionRef, error) {
	copy, err := s.copySummary(ctx)
	if err != nil {
		return fileversion.VersionRef{}, err
	}
	return fileversion.VersionRef{LineID: copy.Line, NodeID: copy.Node}, nil
}

// newHolderID names the holder of one session's seat.
//
// The name is fresh for every session: a successor that takes a duty over
// holds a different one, and the exit of the previous holder is refused.
func newHolderID() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("fileversion/host: the holder name is not available: %w", err)
	}
	return "host-" + hex.EncodeToString(raw[:]), nil
}

// copyStateLocked and openDutyLocked read under the lock of the session
// the caller already holds; the lock is not reentrant.
func (s *Session) copyStateLocked(ctx context.Context) (fileversion.CopyState, error) {
	ledger, err := s.ledger.ReadLedger(ctx)
	if err != nil {
		return fileversion.CopyState{}, err
	}
	for _, copy := range ledger.Copies {
		if copy.CopyID == s.copyID {
			return fileversion.CopyState{CopyID: copy.CopyID, RegistrationID: copy.Registration.RegistrationID, Generation: copy.Generation}, nil
		}
	}
	return fileversion.CopyState{}, fmt.Errorf("fileversion/host: the copy %q is not registered: %w",
		s.copyID, fileversion.ErrNotFound)
}

func (s *Session) openDutyLocked(ctx context.Context) (*fileversion.ObligationSummary, error) {
	ledger, err := s.ledger.ReadLedger(ctx)
	if err != nil {
		return nil, err
	}
	for _, obligation := range ledger.Obligations {
		if obligation.Thread.StoreNamespace == s.store.Namespace && obligation.Thread.ThreadID == s.thread {
			found := obligation
			return &found, nil
		}
	}
	return nil, nil
}

// openDuty returns the open duty of the session's thread, if there is one.
func (s *Session) openDuty(ctx context.Context) (*fileversion.ObligationSummary, error) {
	var ledger fileversion.LedgerState
	err := s.withProject(func() error {
		var err error
		ledger, err = s.ledger.ReadLedger(ctx)
		return err
	})
	if err != nil {
		return nil, err
	}
	for _, obligation := range ledger.Obligations {
		if obligation.Thread.StoreNamespace == s.store.Namespace && obligation.Thread.ThreadID == s.thread {
			found := obligation
			return &found, nil
		}
	}
	return nil, nil
}

// neverPaths are the paths a scan of the session's workspace never reads.
func (s *Session) neverPaths() []string {
	if s.store == nil {
		return nil
	}
	return []string{s.store.OwnershipRoot}
}

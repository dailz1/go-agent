package host

// The recovery entry of the session.
//
// A ledger with pending work opens the session as a recovery-only handle:
// the startup refused to go on, the executable agent is still built (the
// settlement of a frozen thread is a kernel call) and every execution
// entry is closed until the recovery cleared what blocks. The bound
// execution agent is exposed only then.
//
// Recover advances what the file side settles on its own through the
// recovery lane of the version layer, walks the frozen redirect of its own
// thread when no live run holds its seat (the previous holder is gone, so
// its duty is adopted by a cold run built from the ledger), and reports
// what remains: every decision with its immutable identifier and the state
// it restates, every notification whose delivery is unconfirmed, the third
// states with their paths and reasons, the pending program loads and the
// lost resident versions shown as unsaved. Nothing replays a tool.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/store"
)

// RecoveryDecision is one decision the recovery still needs, as the owner
// reads it: the identifier to record with, the entry that records it, the
// state the decision must restate and what it is about.
type RecoveryDecision struct {
	// DecisionID is the immutable identifier of the decision.
	DecisionID string `json:"decisionID"`

	// Kind names the decision entry that records it.
	Kind string `json:"kind"`

	// Expected is the canonical state the decision has to restate.
	Expected string `json:"expected"`

	// Report names what the owner decides.
	Report string `json:"report"`

	// Paths and Reasons are what the decision is about.
	Paths   []string `json:"paths,omitempty"`
	Reasons []string `json:"reasons,omitempty"`
}

// RecoveryNotice is one step that stays pending under its own lane: a
// notification whose delivery is unconfirmed, a program load, a branch or
// a relocation that resumes through its lane, or a step that waits for a
// prerequisite.
type RecoveryNotice struct {
	// Kind is the record kind that holds the step open.
	Kind string `json:"kind"`

	// Op names the operation.
	Op string `json:"op"`

	// Action is what the lane does with the step.
	Action fileversion.RecoveryAction `json:"action"`

	// Reports name what is outstanding.
	Reports []string `json:"reports"`

	// Paths are the paths the reports are about.
	Paths []string `json:"paths,omitempty"`
}

// Recover advances the recoverable work of the session and reports the
// decisions it still needs.
//
// The recovery lane of the version layer runs first: it surveys the ledger
// in prerequisite order, observes the pending preparations and advances the
// steps the file side settles itself. The frozen redirect of the thread of
// the session is walked next when the lane reports it as an advance step:
// its writers stopped, and no live run of this session holds the seat, so
// the previous holder is gone and its duty is adopted by a cold run. A
// redirect at W without a token is a decision and stays frozen; the owner
// records it through SettleInspected. A session whose report blocks stays
// recovery-only.
func (s *Session) Recover(ctx context.Context) (RecoveryReport, error) {
	if err := s.checkOpen(); err != nil {
		return RecoveryReport{}, err
	}
	s.recoveryMu.Lock()
	defer s.recoveryMu.Unlock()
	opts := fileversion.RecoveryOptions{
		Thread: s.threadRef(), Rules: s.scopeRules(), Never: s.neverPaths(), Limits: s.recoveryLimits(),
	}
	report, err := s.workspace.Recover(ctx, opts)
	if err != nil {
		return RecoveryReport{}, err
	}
	first := report
	conflict, walked, err := s.recoverRedirect(ctx, report.Steps)
	if err != nil {
		return recoveryReportOf(report, nil), err
	}
	if walked && conflict == nil {
		// The walk settled the redirect: the lane runs again so the report
		// lists what the walk left, and what the first pass settled stays
		// listed.
		if report, err = s.workspace.Recover(ctx, opts); err != nil {
			return RecoveryReport{}, err
		}
		report.Advanced = mergeRecovered(first.Advanced, report.Advanced, "redirect")
	}
	out := recoveryReportOf(report, conflict)
	s.mu.Lock()
	s.recovering = out.Blocking
	s.mu.Unlock()
	return out, nil
}

// mergeRecovered lists the operations two recovery passes settled, each
// once, and ends with the walk of the redirect when it ran.
func mergeRecovered(first, second []string, extra string) []string {
	out := make([]string, 0, len(first)+len(second)+1)
	for _, group := range [][]string{first, second} {
		for _, op := range group {
			if !slices.Contains(out, op) {
				out = append(out, op)
			}
		}
	}
	if extra != "" {
		out = append(out, extra)
	}
	return out
}

// recoveryReportOf renders the report of the lane as the owner reads it.
func recoveryReportOf(report fileversion.RecoveryReport, conflict *RecoveryDecision) RecoveryReport {
	out := RecoveryReport{
		Recovered: report.Advanced, Steps: report.Steps, Blocking: report.Blocking,
	}
	if conflict != nil {
		out.Decisions = append(out.Decisions, *conflict)
		out.Blocking = true
	}
	for _, step := range report.Steps {
		if step.Action == fileversion.RecoveryDecide && step.Decision != nil {
			out.Decisions = append(out.Decisions, RecoveryDecision{
				DecisionID: step.Decision.DecisionID, Kind: step.Decision.Kind, Expected: step.Decision.Expected,
				Report: step.Decision.Report, Paths: step.Decision.Paths, Reasons: step.Decision.Reasons,
			})
			continue
		}
		out.Notices = append(out.Notices, RecoveryNotice{
			Kind: step.Kind, Op: step.Op, Action: step.Action, Reports: step.Reports, Paths: step.Paths,
		})
	}
	return out
}

// recoverRedirect walks the frozen redirect of the thread of the session
// when the survey reports it as an advance step with no prerequisite the
// lane does not settle itself, and no live run of the session holds the
// seat. The walk settles and confirms at W or P and stops at S: which lane
// finishes a frozen S is an explicit decision the report carries. A
// revision conflict at the settlement is returned as that decision. The
// second value says whether a frozen redirect was walked at all.
func (s *Session) recoverRedirect(ctx context.Context, steps []fileversion.RecoveryStep) (*RecoveryDecision, bool, error) {
	var step *fileversion.RecoveryStep
	for i := range steps {
		if steps[i].Kind == "redirect_freeze" && steps[i].Action == fileversion.RecoveryAdvance {
			step = &steps[i]
		}
	}
	if step == nil || s.currentRun() != nil {
		return nil, false, nil
	}
	for _, prerequisite := range step.Prerequisites {
		for _, other := range steps {
			if other.Op == prerequisite && other.Action != fileversion.RecoveryAdvance {
				return nil, false, nil
			}
		}
	}
	var states []fileversion.RedirectState
	var duty *fileversion.ObligationSummary
	err := s.withProject(func() error {
		var err error
		if states, err = s.workspace.RedirectsOfThread(ctx, s.threadRef()); err != nil {
			return err
		}
		duty, err = s.openDutyLocked(ctx)
		return err
	})
	if err != nil || duty == nil {
		return nil, false, err
	}
	var frozen *fileversion.RedirectState
	for i := range states {
		if states[i].Frozen && states[i].Stage != fileversion.RedirectStageD {
			frozen = &states[i]
			break
		}
	}
	if frozen == nil {
		return nil, false, nil
	}
	token, durable := s.recordedExitToken(ctx, *duty)
	if frozen.Stage == fileversion.RedirectStageW && frozen.Token == nil && !durable {
		return nil, false, nil
	}
	run, err := s.coldRun(ctx, *frozen, *duty, token)
	if err != nil {
		return nil, false, err
	}
	lane := &redirectLane{session: s, request: RedirectRequest{Thread: s.thread}, run: run, state: *frozen}
	defer lane.remember()
	// The lane takes the lock of the session itself, across its whole
	// settlement span.
	if err := lane.settle(ctx); err != nil {
		lane.abandon()
		if errors.Is(err, store.ErrRevisionConflict) || errors.Is(err, fileversion.ErrRedirectNeedsDecision) {
			// The exact tuple no longer settles the run: the next target is
			// a new explicit decision, reported with the state it restates.
			expected, _ := json.Marshal(map[string]any{
				"redirectID": frozen.RedirectID, "obligation": duty.Obligation, "stage": frozen.Stage,
				"conflict": true, "cause": err.Error(),
			})
			return &RecoveryDecision{
				DecisionID: "rv-" + fmt.Sprintf("%x", sha256.Sum256(append([]byte("redirect.settle\x00"+frozen.RedirectID+"\x00"), expected...)))[:24],
				Kind:       fileversion.DecisionRedirectSettle, Expected: string(expected),
				Report: fileversion.ReportNeedsDecision,
			}, true, nil
		}
		return nil, true, fmt.Errorf("fileversion/host: the redirect %q of the thread %q stays frozen: %w",
			frozen.RedirectID, s.thread, err)
	}
	// The settlement and the confirmation are durable; the walk stops at S
	// and gives the seat back: the finish is the explicit decision the
	// survey reports.
	redirectSeam(fileversion.RedirectStageS)
	lane.release()
	return nil, true, nil
}

// abandon gives the seat of a cold run back when its walk stopped: the
// duty stays open and frozen exactly as its records hold it.
func (l *redirectLane) abandon() {
	l.run.releaseSeat(context.WithoutCancel(context.Background()))
	l.session.release(l.run)
}

// recordedExitToken reads the original credential the exit record of the
// duty's holder kept.
func (s *Session) recordedExitToken(ctx context.Context, duty fileversion.ObligationSummary) (fileversion.SessionToken, bool) {
	ref, err := s.workspace.ExitOf(ctx, duty.Obligation, duty.Owner)
	if err != nil || ref.Op == "" {
		return fileversion.SessionToken{}, false
	}
	ask, err := s.workspace.RunExitOf(ctx, ref)
	if err != nil {
		return fileversion.SessionToken{}, false
	}
	token, err := fileversion.DecodeSessionToken(ask.ExitToken)
	if err != nil || token.ThreadID != s.thread {
		return fileversion.SessionToken{}, false
	}
	return token, true
}

// coldRun adopts the open duty of the thread for the recovery: a run that
// holds the seat, carries the facts the ledger holds about the duty (the
// establishment, the exit credential and the session expectations), keeps
// the opening the interrupted holder committed and is already joined,
// because the invocation it stood for is gone.
func (s *Session) coldRun(ctx context.Context, state fileversion.RedirectState, duty fileversion.ObligationSummary,
	token fileversion.SessionToken) (*Run, error) {
	seat, err := s.workspace.Acquire(ctx, fileversion.AdmissionRequest{
		CopyID: duty.Copy.CopyID, Thread: s.threadRef(), Mode: "write",
	})
	if err != nil {
		return nil, err
	}
	run := s.newRun(RunRequest{ThreadID: s.thread, HostRequestID: "recovery:" + string(duty.Obligation)})
	// The duty is claimed under a new authority before anything is written
	// in its name: the previous holder is gone, and the records of the
	// recovery name the owner of this process at the next epoch.
	owner := run.owner(duty.Owner.ClaimEpoch + 1)
	if err := s.withProject(func() error {
		return s.workspace.ClaimObligation(ctx, fileversion.ClaimObligationRequest{
			Operation:  fileversion.OperationID(string(duty.Obligation) + ":claim:" + strconv.FormatUint(owner.ClaimEpoch, 10)),
			Obligation: duty.Obligation, Copy: duty.Copy, PreviousOwner: duty.Owner, NewOwner: owner,
		})
	}); err != nil {
		run.releaseSeat(context.WithoutCancel(ctx))
		return nil, err
	}
	run.obligation = fileversion.RunObligation{
		Obligation: duty.Obligation, HostRunNo: duty.RunNo,
		Start:   fileversion.RecordRef{Op: string(duty.Op), Step: "obligation_open"},
		Version: duty.Version, Owner: owner, Thread: duty.Thread,
	}
	run.base = duty.Version
	run.seat = seat
	run.established = duty.Established
	run.adopted = true
	run.frozenBy = state.RedirectID
	run.expectations = map[string]expectedRecord{}
	for _, role := range []string{fileversion.SessionRoleStart, fileversion.SessionRoleTerminal} {
		ref, expect, found, err := s.workspace.SessionExpectationOf(ctx, duty.Obligation, role)
		if err != nil {
			run.releaseSeat(context.WithoutCancel(ctx))
			return nil, err
		}
		if found {
			run.expectations[role] = expectedRecord{ref: ref, id: expect.RecordID, kind: expect.Kind, schema: int(expect.Schema)}
		}
	}
	if state.Token != nil {
		token = state.Token.OriginalToken
	}
	run.token = &agent.SettlementToken{ThreadID: token.ThreadID, RunID: token.RunID, ExpectedHead: token.ExpectedHead}
	// The opening of the interrupted holder is not known to this process:
	// the barrier answers with that fact, and the file finish repeats the
	// opening scan under the same duty.
	run.barrier.complete(StartResult{}, fmt.Errorf("fileversion/host: the opening of the interrupted holder is not known: %w", ErrStartScanFailed))
	if run.established {
		close(run.establishedCh)
	}
	close(run.over)
	close(run.scanDone)
	close(run.finished)
	s.adopt(run)
	return run, nil
}

// scopeRules are the rules of every scan of the session; the preparations
// of the project were planned under them.
func (s *Session) scopeRules() fileversion.Scope { return fileversion.Scope{} }

// recoveryLimits are the bounds of the writes a direction of this session
// makes: the limits of a round of the session.
func (s *Session) recoveryLimits() fileversion.CaptureLimits {
	return fileversion.CaptureLimits{
		MaxPaths: 64, MaxWrites: 64, MaxFileBytes: 1 << 20,
		MaxStageBytes: 1 << 20, MaxPublishedBytes: 1 << 20, MaxRecoveryBytes: 1 << 20,
	}
}

// recoveringNow reports that the session is recovery-only.
func (s *Session) recoveringNow() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recovering
}

// errRecovering is the refusal every execution entry shares while the
// session is recovery-only.
func errRecovering() error {
	return fmt.Errorf("fileversion/host: the session recovers; run Recover and settle its decisions first: %w",
		fileversion.ErrRecoveryRequired)
}

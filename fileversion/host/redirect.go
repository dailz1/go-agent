package host

// The redirect lane of the session: the freeze of the thread, the join of
// its invocation, the settlement with the original kernel token, the
// confirmation of the exact session record, the file finish and the
// unfreeze.
//
// The order is fixed. The freeze is one frame under the lock of the
// session; once it is durable the lock is released and the original
// context of the run is signalled, and the seat stays with the run. The
// run is joined without the lock. Then the lock is taken again and held
// across the revalidation, the token record, the settlement, the lookup of
// the record, its confirmation and the project confirmation: the session
// store is owned by this process, and the settlement runs on a fresh
// bounded context that the cancelled run cannot stop. The file finish
// scans outside the lock and commits its frame under it; the frame
// carries the completion of the redirect, which lifts the freeze in the
// same write. Only after that frame is durable is the seat released.
//
// Two exceptions need positive evidence instead of a token: a natural end
// (the kernel's own terminal record of this invocation, confirmed before
// the project confirmation) and a never-established invocation (proved
// from the sealed launch domain and the admission baseline). A terminal
// text, another run's Done, a missing callback or an empty history prove
// nothing: the redirect stays frozen and reports that a new explicit
// recovery decision is needed.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/store"
)

// The reports of a redirect that did not complete.
const (
	// ReportNeedsDecision: the lane can neither settle the original run
	// nor prove one of the two exceptions; the user decides.
	ReportNeedsDecision = "需新的显式恢复决定"

	// ReportSettlementUnconfirmed: the settlement or the confirmation of
	// its record did not reach the disk; the redirect stays in P.
	ReportSettlementUnconfirmed = "结算尚未确认落盘"
)

// The kinds of the records the lane writes under the operation ID the
// status names.
const (
	redirectKindFreeze = "redirect_freeze"
	redirectKindToken  = "redirect_token"
)

// The seams of the lane: the kernel calls a test observes, the durable
// boundaries a test cuts the process at, and the bound of the settlement.
var (
	settleThread = func(ctx context.Context, a *agent.Agent, token agent.SettlementToken) error {
		return a.SettleThread(ctx, token)
	}

	settlementTarget = func(ctx context.Context, a *agent.Agent, thread string) (*agent.SettlementToken, error) {
		return a.SettlementTarget(ctx, thread)
	}

	// redirectSeam is called after each durable step with the stage the
	// step reached ("joined" after the join).
	redirectSeam = func(stage string) {}

	// settleBound bounds the settlement and its confirmation, which run
	// on a context independent of the cancelled run.
	settleBound = 30 * time.Second

	// keepExitToken reports whether the exit record of a run keeps the
	// credential the kernel copied; a host that never observed the exit
	// callback keeps none.
	keepExitToken = func() bool { return true }

	// beforeExpectation runs before the session expectation of a lifecycle
	// record is written; a test holds or refuses it there.
	beforeExpectation = func(context.Context, store.Record) error { return nil }

	// runStopped is called when the original context of a run is
	// signalled; a test orders the stop against the durable boundaries.
	runStopped = func(*Run) {}
)

// ErrRedirectSubject is returned when the thread has no open duty a
// redirect could freeze, or when the open duty has no seat holder in this
// session.
var ErrRedirectSubject = errors.New("fileversion/host: no open duty to redirect")

// expectSession records the session expectation of one lifecycle record
// the kernel proposed for the invocation of the run. The record is
// written under the lock of the session, outside every thread lock of
// the store, and before the kernel's record is forwarded.
func (r *Run) expectSession(ctx context.Context, role string, record store.Record) error {
	if err := beforeExpectation(ctx, record); err != nil {
		return err
	}
	// Only the lifecycle records of this invocation belong to its duty: a
	// second start, or a terminal of another run, is another invocation's
	// business even while this run is still the admitted one.
	owns, err := r.ownsKernelRun(ctx, role, trimRunSuffix(record.ID))
	if err != nil {
		return err
	}
	if !owns {
		return nil
	}
	r.mu.Lock()
	duty := r.obligation
	r.mu.Unlock()
	if duty.Obligation == "" {
		return fmt.Errorf("fileversion/host: the invocation of thread %q has no duty to expect a session write for",
			record.ID)
	}
	sum := sha256.Sum256(record.Payload)
	var ref fileversion.RecordRef
	err = r.session.withProject(func() error {
		var err error
		ref, err = r.session.workspace.RecordSessionExpect(ctx, fileversion.SessionExpectRequest{
			Obligation: duty.Obligation, HostRunNo: duty.HostRunNo, Thread: r.session.threadRef(),
			Role: role, KernelRunID: trimRunSuffix(record.ID),
			RecordID: record.ID, Kind: record.Kind, Schema: uint64(record.Schema),
			PayloadSHA256: hex.EncodeToString(sum[:]),
		})
		return err
	})
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.expectations[role] = expectedRecord{ref: ref, id: record.ID, kind: record.Kind, schema: record.Schema}
	r.mu.Unlock()
	return nil
}

// ownsKernelRun reports whether a lifecycle record of the kernel run
// belongs to the invocation of this run: a start is the run's own only
// while the run recorded none, and a terminal must name the run the
// recorded start named.
func (r *Run) ownsKernelRun(ctx context.Context, role, runID string) (bool, error) {
	r.mu.Lock()
	start, hasStart := r.expectations[fileversion.SessionRoleStart]
	r.mu.Unlock()
	switch role {
	case fileversion.SessionRoleStart:
		return !hasStart, nil
	case fileversion.SessionRoleTerminal:
		if hasStart {
			return trimRunSuffix(start.id) == runID, nil
		}
		// A resumed invocation reuses the run of its original start: the
		// ledger holds that start.
		r.mu.Lock()
		duty := r.obligation
		r.mu.Unlock()
		if duty.Obligation == "" {
			return false, nil
		}
		expect, err := r.session.workspace.ExpectationOf(ctx, duty.Obligation, fileversion.SessionRoleStart, "")
		if err != nil {
			return false, err
		}
		return expect != nil && expect.KernelRunID == runID, nil
	}
	return true, nil
}

// trimRunSuffix derives the kernel run ID from the identifier of a
// lifecycle record.
func trimRunSuffix(recordID string) string {
	for _, suffix := range []string{"-start", "-done", "-closed"} {
		if id, ok := cutSuffix(recordID, suffix); ok {
			return id
		}
	}
	return recordID
}

// cutSuffix cuts one suffix.
func cutSuffix(text, suffix string) (string, bool) {
	if len(text) > len(suffix) && text[len(text)-len(suffix):] == suffix {
		return text[:len(text)-len(suffix)], true
	}
	return text, false
}

// expectedRecord is one session expectation the kernel proposed and the
// run recorded before the record was forwarded.
type expectedRecord struct {
	ref    fileversion.RecordRef
	id     string
	kind   string
	schema int
}

// setResumedStart records the start record of the original run a resumed
// duty continues.
func (r *Run) setResumedStart(ref *fileversion.RecordRef) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resumedStart = ref
}

// freeze marks the run as held by a redirect. From here on the finishing
// work of the run keeps the seat and writes no savepoint: the file side
// belongs to the redirect.
func (r *Run) freeze(redirectID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.frozenBy = redirectID
}

// frozenByNow returns the redirect that holds the run, empty when none does.
func (r *Run) frozenByNow() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.frozenBy
}

// joined reports that the invocation of the run ended and its finishing
// work settled.
func (r *Run) joined() bool {
	select {
	case <-r.finished:
		return true
	default:
		return false
	}
}

// exitTokenNow returns the credential the kernel copied, nil when it
// copied none.
func (r *Run) exitTokenNow() *agent.SettlementToken {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.token == nil {
		return nil
	}
	copied := *r.token
	return &copied
}

// stop signals the original context of the invocation. It runs after the
// freeze is durable and with the lock of the session released.
func (r *Run) stop() {
	r.mu.Lock()
	cancel := r.cancel
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	runStopped(r)
}

// ambiguousNow reports that the evidence cannot tell a failed setup from
// an established invocation.
func (r *Run) ambiguousNow() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ambiguous
}

// cancelledReadOnlyNow reports that the run was a cancelled read-only
// resume of a settled thread.
func (r *Run) cancelledReadOnlyNow() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cancelledReadOnly
}

// owedCaptureNow reports that a prepared record of the run is still owed:
// a writer may not have stopped.
func (r *Run) owedCaptureNow() bool {
	r.session.mu.Lock()
	owed := r.session.owedCaptures
	r.session.mu.Unlock()
	return owed > 0 || r.owedCapture()
}

// writerAdmittedNow reports that a tool call of the run entered its
// execution slot.
func (r *Run) writerAdmittedNow() bool {
	return r.slot.enteredNow()
}

// headBeforeNow returns the thread revision before the invocation.
func (r *Run) headBeforeNow() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.headBefore
}

// sessionProofNow returns the session record that proved the invocation.
func (r *Run) sessionProofNow() *fileversion.SessionRef {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessionProof
}

// setSessionProof records the session record the lane confirmed through
// SyncThreadRecord; the finish frame of the duty carries it.
func (r *Run) setSessionProof(proof *fileversion.SessionRef) {
	r.mu.Lock()
	defer r.mu.Unlock()
	copied := *proof
	r.sessionProof = &copied
}

// expectationOf returns the session expectation the run recorded for a
// role.
func (r *Run) expectationOf(role string) (expectedRecord, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	expect, ok := r.expectations[role]
	return expect, ok
}

// CancelAndRedirect cancels the current run of the thread of the session
// and completes its redirect through the four stages.
//
// The thread must be the one the session serves and must have an open
// duty whose seat the current run of the session holds; otherwise nothing
// is frozen. A retry while the redirect is frozen continues it from the
// stage its records reached: it never settles or runs a second time, and
// a stage that needs the user returns Done false with the report.
//
// The replacement prompt is not steering input and not a new run: this
// call neither enqueues nor resumes anything.
func (s *Session) CancelAndRedirect(ctx context.Context, req RedirectRequest) (OperationStatus, error) {
	if err := s.checkOpen(); err != nil {
		return OperationStatus{}, err
	}
	if err := requireExplicitThread(req.Thread); err != nil {
		return OperationStatus{}, err
	}
	if req.Thread != s.thread {
		return OperationStatus{}, fmt.Errorf("fileversion/host: the session serves the thread %q, not %q: %w",
			s.thread, req.Thread, fileversion.ErrNotFound)
	}
	lane := &redirectLane{session: s, request: req}
	s.redirectMu.Lock()
	defer s.redirectMu.Unlock()
	status, err := lane.walk(ctx)
	if err != nil {
		return status, err
	}
	return status, nil
}

// RedirectStatus returns the durable state of the redirect of the thread
// of the session, if the ledger holds one.
func (s *Session) RedirectStatus(ctx context.Context, redirectID string) (fileversion.RedirectState, error) {
	if err := s.checkOpen(); err != nil {
		return fileversion.RedirectState{}, err
	}
	var state fileversion.RedirectState
	err := s.withProject(func() error {
		var err error
		state, err = s.workspace.Redirect(ctx, redirectID)
		return err
	})
	return state, err
}

// redirectLane is one call of the redirect entry: the session, the request
// and the run the lane works on.
type redirectLane struct {
	session *Session
	request RedirectRequest

	// run is the run that holds the seat of the open duty.
	run *Run

	// state is the redirect as its records hold it.
	state fileversion.RedirectState

	// cancelConfirmed identifies the run_cancelled record the lane
	// confirmed through SyncThreadRecord, zero when none was.
	cancelConfirmed fileversion.SessionRef

	// terminalConfirmed identifies the natural terminal record the lane
	// confirmed through SyncThreadRecord, zero when none was.
	terminalConfirmed fileversion.SessionRef

	// savepoint is what the file side committed at D.
	savepoint SavepointResult

	// decisionTerminal is the terminal expectation a decision without a
	// token recorded for the cancellation it caused.
	decisionTerminal *fileversion.RecordRef
}

// RedirectFacts are the confirmations of the last redirect call of the
// session, reported apart from the operation status.
type RedirectFacts struct {
	// RedirectID names the redirect.
	RedirectID string

	// Stage is the stage the call left the redirect at.
	Stage string

	// Origin is the origin of the confirmation, empty before S.
	Origin string

	// CancelConfirmed identifies the run_cancelled record confirmed
	// durable before the project confirmation, zero when none was.
	CancelConfirmed fileversion.SessionRef

	// TerminalConfirmed identifies the natural terminal record confirmed
	// durable before the project confirmation, zero when none was.
	TerminalConfirmed fileversion.SessionRef

	// Savepoint is what the file side committed, zero before D.
	Savepoint SavepointResult
}

// LastRedirect returns the confirmations of the last redirect call.
func (s *Session) LastRedirect() RedirectFacts {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastRedirect == nil {
		return RedirectFacts{}
	}
	return *s.lastRedirect
}

// remember stores the facts of the lane for the report.
func (l *redirectLane) remember() {
	facts := RedirectFacts{
		RedirectID: l.state.RedirectID, Stage: l.state.Stage, CancelConfirmed: l.cancelConfirmed,
		TerminalConfirmed: l.terminalConfirmed, Savepoint: l.savepoint,
	}
	if l.state.Confirmed != nil {
		facts.Origin = l.state.Confirmed.Origin
	}
	l.session.mu.Lock()
	l.session.lastRedirect = &facts
	l.session.mu.Unlock()
}

// walk goes through the lane from the stage its records reached.
func (l *redirectLane) walk(ctx context.Context) (OperationStatus, error) {
	if err := l.subject(ctx); err != nil {
		return OperationStatus{}, err
	}
	defer l.remember()
	if l.state.RedirectID == "" {
		if err := l.freeze(ctx); err != nil {
			return OperationStatus{}, err
		}
		redirectSeam(fileversion.RedirectStageW)
		// The freeze is durable: the original context is signalled with
		// the lock released, and the seat stays with the run.
		l.run.stop()
		if ctx.Err() != nil {
			return l.status(fileversion.RedirectStageW, ctx.Err()), nil
		}
	}
	if l.run != nil && !l.run.joined() {
		select {
		case <-l.run.finished:
		case <-ctx.Done():
			return l.status(fileversion.RedirectStageW, ctx.Err()), nil
		}
	}
	redirectSeam("joined")
	if ctx.Err() != nil {
		return l.status(l.state.Stage, ctx.Err()), nil
	}
	switch l.state.Stage {
	case fileversion.RedirectStageW, fileversion.RedirectStageP:
		if err := l.settle(ctx); err != nil {
			return l.status(l.state.Stage, err), nil
		}
		redirectSeam(fileversion.RedirectStageS)
		fallthrough
	case fileversion.RedirectStageS:
		if err := l.reproveSession(ctx); err != nil {
			return l.status(fileversion.RedirectStageS, err), nil
		}
		if err := l.finishFiles(ctx); err != nil {
			return l.status(fileversion.RedirectStageS, err), nil
		}
		if err := l.reread(ctx); err != nil {
			return l.status(fileversion.RedirectStageS, err), nil
		}
		redirectSeam(fileversion.RedirectStageD)
	case fileversion.RedirectStageD:
		// The existing completion is returned: no second save and no
		// second settlement. A seat this session still holds is given
		// back here, as a call cut between D and its release left it.
	}
	l.release()
	return l.status(fileversion.RedirectStageD, nil), nil
}

// status renders the stage the lane stopped at. The operation is done only
// at D; a report names what the owner has to decide or repair.
func (l *redirectLane) status(stage string, cause error) OperationStatus {
	status := OperationStatus{
		ID:   fileversion.OperationID(l.state.Freeze.Op),
		Kind: redirectKindFreeze,
		Done: stage == fileversion.RedirectStageD,
		Err:  cause,
	}
	if cause != nil {
		switch {
		case errors.Is(cause, fileversion.ErrRedirectNeedsDecision):
			status.Err = fmt.Errorf("%s: %w", ReportNeedsDecision, cause)
		case errors.Is(cause, fileversion.ErrRedirectSettlementUnconfirmed):
			status.Err = fmt.Errorf("%s: %w", ReportSettlementUnconfirmed, cause)
		}
	}
	return status
}

// subject resolves the open duty of the thread, the redirect that already
// holds it (if one does) and the run of the session that holds its seat.
// A thread without an open duty has nothing to redirect; an open duty
// whose seat no run of this session holds needs a new explicit decision.
func (l *redirectLane) subject(ctx context.Context) error {
	s := l.session
	run := s.currentRun()
	var duty *fileversion.ObligationSummary
	var frozen bool
	var state fileversion.RedirectState
	err := s.withProject(func() error {
		var err error
		duty, err = s.openDutyLocked(ctx)
		if err != nil || duty == nil {
			return err
		}
		state, frozen, err = s.workspace.RedirectOfDuty(ctx, duty.Obligation)
		return err
	})
	if err != nil {
		return err
	}
	if duty == nil {
		states, err := s.workspace.RedirectsOfThread(ctx, s.threadRef())
		if err != nil {
			return err
		}
		if len(states) > 0 && states[0].Stage == fileversion.RedirectStageD {
			// The retry of a completed redirect returns the completion.
			l.state = states[0]
			return nil
		}
		return fmt.Errorf("fileversion/host: the thread %q has no open duty to redirect: %w", s.thread, ErrRedirectSubject)
	}
	l.run = run
	if frozen {
		if state.RedirectID != l.requestID(duty.Obligation) {
			return fmt.Errorf("%w: the duty %q is held by the redirect %q; a request with another target or reason is a competing request: %w",
				fileversion.ErrRedirectConflict, duty.Obligation, state.RedirectID, fileversion.ErrPendingWork)
		}
		l.state = state
		if run != nil && run.frozenByNow() != state.RedirectID {
			return fmt.Errorf("fileversion/host: the redirect %q of the duty %q is held by another run of this session: %w",
				state.RedirectID, duty.Obligation, fileversion.ErrRedirectNeedsDecision)
		}
		if run == nil {
			// The records of the redirect are the authority: a fresh
			// session takes the duty over and continues from its stage.
			return l.reclaim(ctx, duty, state)
		}
		return nil
	}
	if run == nil || !run.holdsDuty(duty.Obligation) {
		return l.reclaim(ctx, duty, fileversion.RedirectState{})
	}
	return nil
}

// reclaim takes a duty no run of this session holds over from its
// records: the duty is claimed under a new epoch of this holder, the
// seat of the copy is taken again, and a run object is rebuilt from the
// ledger with the opening the duty committed. The old process is gone
// (this process holds the ownership lease of the store), and the claim
// is the new completion authority; nothing of the old executor is reused
// as evidence.
func (l *redirectLane) reclaim(ctx context.Context, duty *fileversion.ObligationSummary, state fileversion.RedirectState) error {
	s := l.session
	owner := fileversion.Owner{HolderID: s.holderID, ClaimEpoch: duty.Owner.ClaimEpoch + 1}
	copyState := fileversion.CopyState{CopyID: duty.Copy.CopyID, RegistrationID: s.registration.RegistrationID, Generation: duty.Copy.Generation}
	admission, admissionRef, err := s.workspace.AdmissionOf(ctx, duty.Obligation)
	if err != nil {
		return err
	}
	err = s.withProject(func() error {
		return s.workspace.ClaimObligation(ctx, fileversion.ClaimObligationRequest{
			Operation:  fileversion.OperationID("rd:" + string(duty.Obligation) + ":claim:" + fmt.Sprint(owner.ClaimEpoch)),
			Obligation: duty.Obligation, Copy: copyState, PreviousOwner: duty.Owner, NewOwner: owner,
		})
	})
	if err != nil {
		return err
	}
	seat, err := s.workspace.Acquire(ctx, fileversion.AdmissionRequest{
		CopyID: s.copyID, Thread: s.threadRef(),
		Expect: &fileversion.Expectation{CopyID: s.copyID, ExpectedLine: duty.Version.LineID, ExpectedGeneration: duty.Copy.Generation},
		Mode:   "write",
	})
	if err != nil {
		return fmt.Errorf("fileversion/host: the seat of the copy %q for the duty %q: %w", s.copyID, duty.Obligation, err)
	}
	run := &Run{
		session: s, slot: s.registry.slot, request: RunRequest{ThreadID: s.thread, HostRequestID: "recover:" + string(duty.Obligation)},
		barrier: newStartBarrier(), establishedCh: make(chan struct{}), over: make(chan struct{}), scanDone: make(chan struct{}),
		finished: make(chan struct{}), seat: seat, base: duty.Version, expectations: map[string]expectedRecord{},
		obligation: fileversion.RunObligation{
			Obligation: duty.Obligation, HostRunNo: duty.RunNo, Start: admissionRef, Version: duty.Version, Owner: owner, Thread: s.threadRef(),
		},
		established: duty.Established, resumedStart: admission.ResumedStartRef,
	}
	close(run.over)
	close(run.scanDone)
	close(run.establishedCh)
	close(run.finished)
	expectations, err := s.workspace.SessionExpectationsOf(ctx, duty.Obligation)
	if err != nil {
		return err
	}
	for role, records := range expectations {
		if len(records) == 0 {
			continue
		}
		last := records[len(records)-1]
		run.expectations[role] = expectedRecord{ref: last.Ref, id: last.Ask.RecordID, kind: last.Ask.Kind, schema: int(last.Ask.Schema)}
	}
	run.approvals = newApprovalMachine(run)
	run.adopted = true
	// The committed opening of the duty, when it published one; otherwise
	// the file side repeats the opening scan under the same duty.
	if start, ok, err := run.reuseOpening(ctx); err == nil && ok {
		run.barrier.complete(start, nil)
	} else {
		run.barrier.complete(StartResult{}, errNoCommittedOpening)
	}
	s.adopt(run)
	run.freeze(state.RedirectID)
	l.run = run
	return nil
}

// errNoCommittedOpening completes the barrier of a reclaimed run whose
// duty committed no opening.
var errNoCommittedOpening = errors.New("fileversion/host: the duty committed no opening")

// holdsDuty reports that the run serves the duty.
func (r *Run) holdsDuty(obligation fileversion.ObligationID) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.obligation.Obligation == obligation
}

// freeze commits the redirect_freeze frame under the lock of the session.
// The request names the duty, the seat, the original thread, the source
// version and the host run of the duty; a different redirect for the same
// duty is refused by the frame.
func (l *redirectLane) freeze(ctx context.Context) error {
	s, run := l.session, l.run
	run.mu.Lock()
	duty := run.obligation
	base := run.base
	startRef := run.resumedStart
	run.mu.Unlock()
	// The identity of the redirect follows from the duty and from the
	// request: the retry of the same request finds the frame, and a
	// request with another target or reason is another redirect, which the
	// freeze of a frozen duty refuses.
	redirectID := l.requestID(duty.Obligation)
	operation := fileversion.OperationID(redirectID + ":freeze")
	state, err := s.copyState(ctx)
	if err != nil {
		return err
	}
	var frozen fileversion.RedirectState
	err = s.withProject(func() error {
		var err error
		frozen, err = s.workspace.FreezeRedirect(ctx, fileversion.RedirectFreezeRequest{
			Operation: operation, RedirectID: redirectID, Seat: run.seatOf(),
			Obligation: duty.Obligation, HostRunNo: duty.HostRunNo, Thread: s.threadRef(), Owner: duty.Owner,
			SourceC: state, SourceV: base, OpeningOp: fileversion.OpeningOperation(duty.Obligation),
			SaveOp: fileversion.SaveOperation(duty.Obligation), StartRef: startRef,
			KernelRunID: run.kernelRunIDNow(),
		})
		return err
	})
	if err != nil {
		return err
	}
	run.freeze(redirectID)
	l.state = frozen
	return nil
}

// requestID is the identity of the redirect a request names for a duty:
// the duty and the digest of the target and the reason of the request.
func (l *redirectLane) requestID(obligation fileversion.ObligationID) string {
	digest := sha256.Sum256([]byte(fmt.Sprint(l.request.Target.LineID) + "/" + fmt.Sprint(l.request.Target.NodeID) + "\x00" + l.request.Reason))
	return "rd:" + string(obligation) + ":" + hex.EncodeToString(digest[:6])
}

// kernelRunIDNow returns the kernel run the run proved, empty while none
// is proved.
func (r *Run) kernelRunIDNow() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sessionProof == nil {
		return ""
	}
	return trimRunSuffix(r.sessionProof.RecordID)
}

// settle moves the redirect from W or P to S with the evidence the joined
// run left: the original token, the natural terminal, or the proof that
// the invocation never entered the session.
func (l *redirectLane) settle(ctx context.Context) error {
	run := l.run
	established := run.establishedNow()
	if !established {
		if run.ambiguousNow() {
			return fmt.Errorf("fileversion/host: the establishment of the run is ambiguous: %w", fileversion.ErrRedirectNeedsDecision)
		}
		origin := fileversion.RedirectNeverEstablished
		if run.cancelledReadOnlyNow() {
			origin = fileversion.RedirectCancelledReadOnly
		}
		return l.underProject(ctx, func(hctx context.Context) error { return l.confirmNeverEstablished(hctx, origin) })
	}
	if terminal, ok := run.expectationOf(fileversion.SessionRoleTerminal); ok {
		return l.underProject(ctx, func(hctx context.Context) error { return l.confirmNatural(hctx, terminal) })
	}
	return l.underProject(ctx, func(hctx context.Context) error { return l.settleOriginal(hctx) })
}

// contextWithoutCancelWithDeadline bounds work that must outlive the
// caller's context.
func contextWithoutCancelWithDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), settleBound)
}

// underProject runs the settlement span with the real project lock of the
// session's workspace and the ownership of the session store held
// throughout: the revalidation, the kernel settlement, the lookup of the
// record, its sync and the project confirmation see one state. The lock
// of the session serializes the host's own calls; the workspace calls the
// span makes run under the hold through the marked context.
func (l *redirectLane) underProject(ctx context.Context, span func(context.Context) error) error {
	s := l.session
	return s.withProject(func() error {
		return s.workspace.UnderProject(ctx, func(held context.Context) error {
			if err := s.store.Verify(); err != nil {
				return fmt.Errorf("%w: the session store: %w", fileversion.ErrRedirectSettlementUnconfirmed, err)
			}
			return span(held)
		})
	})
}

// settleOriginal promotes the redirect to P with the token the run_exit
// record of this invocation kept, then settles the run with that exact
// token and confirms the exact run_cancelled record before the project
// confirmation. The caller holds the lock of the session.
func (l *redirectLane) settleOriginal(ctx context.Context) error {
	s := l.session
	if l.run.owedCaptureNow() {
		// The join could not prove that a writer of the run stopped: the
		// token preserves no undrained writer, and the duty waits.
		return fmt.Errorf("fileversion/host: a writer of the duty %q is not known to have stopped: %w",
			l.state.Obligation, fileversion.ErrRedirectNeedsDecision)
	}
	if l.state.Stage == fileversion.RedirectStageW {
		token, exit, ok, err := l.recordedToken(ctx)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("fileversion/host: the invocation of the duty %q left no original exit credential: %w",
				l.state.Obligation, fileversion.ErrRedirectNeedsDecision)
		}
		start, ok, err := l.startOf(ctx)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("fileversion/host: the start of the invocation of the duty %q is not recorded: %w",
				l.state.Obligation, fileversion.ErrRedirectNeedsDecision)
		}
		state, err := s.copyStateLocked(ctx)
		if err != nil {
			return err
		}
		next, err := s.workspace.RecordRedirectToken(ctx, fileversion.RedirectTokenRequest{
			Operation: fileversion.OperationID(l.state.RedirectID + ":token"), RedirectID: l.state.RedirectID,
			Obligation: l.state.Obligation, Thread: s.threadRef(), HostRunNo: l.state.HostRunNo,
			StartRef: start, LastC: state, Owner: l.owner(), Token: token, ExitRef: exit, StopRefs: l.stopRefs(ctx),
		})
		if err != nil {
			return err
		}
		l.state = next
		redirectSeam(fileversion.RedirectStageP)
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	if l.state.Token == nil {
		return fmt.Errorf("fileversion/host: the redirect %q holds no token: %w", l.state.RedirectID, fileversion.ErrRedirectNeedsDecision)
	}
	return l.settleWith(ctx, l.state.Token.OriginalToken, fileversion.RedirectOriginalCancel, "")
}

// settleWith settles the run with one exact token, looks the record the
// settlement wrote up in the whole log of the thread, confirms that record
// durable and only then appends and syncs the project confirmation. The
// settlement runs on a fresh bounded context: the cancelled run cannot
// stop it. A revision conflict needs a new explicit decision; a failure of
// the confirmation leaves the redirect in P.
func (l *redirectLane) settleWith(ctx context.Context, token fileversion.SessionToken, origin, decisionID string) error {
	s, run := l.session, l.run
	work, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleBound)
	defer cancel()
	err := settleThread(work, s.managed, agent.SettlementToken{
		ThreadID: token.ThreadID, RunID: token.RunID, ExpectedHead: token.ExpectedHead,
	})
	var row store.Record
	switch {
	case err == nil:
		row, err = cancelledRowAt(work, s.store.Store, token)
	case errors.Is(err, agent.ErrNothingToSettle):
		// The run is not incomplete any more: either the cancellation
		// of this token already landed without its acknowledgement, or
		// the run ended on its own. The row decides; ErrNothingToSettle
		// alone confirms nothing.
		row, err = cancelledRowAt(work, s.store.Store, token)
		if err != nil {
			if terminal, ok := run.expectationOf(fileversion.SessionRoleTerminal); ok {
				return l.confirmNatural(ctx, terminal)
			}
			return fmt.Errorf("fileversion/host: the thread %q holds nothing to settle and no terminal of this invocation: %w: %w",
				token.ThreadID, fileversion.ErrRedirectNeedsDecision, err)
		}
	case errors.Is(err, store.ErrRevisionConflict):
		return fmt.Errorf("fileversion/host: the revision of the run %q moved past the head %d: %w: %w",
			token.RunID, token.ExpectedHead, fileversion.ErrRedirectNeedsDecision, err)
	case err != nil:
		return fmt.Errorf("fileversion/host: the settlement of the run %q: %w: %w",
			token.RunID, fileversion.ErrRedirectSettlementUnconfirmed, err)
	}
	if err != nil {
		return fmt.Errorf("fileversion/host: the record of the settlement of the run %q: %w: %w",
			token.RunID, fileversion.ErrRedirectSettlementUnconfirmed, err)
	}
	if err := s.store.Store.SyncThreadRecord(work, token.ThreadID, row); err != nil {
		return fmt.Errorf("fileversion/host: the record %q at seq %d of thread %q: %w: %w",
			row.ID, row.Seq, token.ThreadID, fileversion.ErrRedirectSettlementUnconfirmed, err)
	}
	l.cancelConfirmed = sessionRefOf(s.threadRef(), row)
	run.setSessionProof(&l.cancelConfirmed)
	redirectSeam("synced")
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if origin == fileversion.RedirectDecisionCancel && l.state.Token == nil {
		// A decision that settled without an original token names the
		// cancellation it caused as the terminal of the duty: the
		// confirmation carries that proof.
		sum := sha256.Sum256(row.Payload)
		ref, err := s.workspace.RecordSessionExpect(ctx, fileversion.SessionExpectRequest{
			Obligation: l.state.Obligation, HostRunNo: l.state.HostRunNo, Thread: s.threadRef(), Role: fileversion.SessionRoleTerminal,
			KernelRunID: trimRunSuffix(row.ID), RecordID: row.ID, Kind: row.Kind, Schema: uint64(row.Schema),
			PayloadSHA256: hex.EncodeToString(sum[:]),
		})
		if err != nil {
			return err
		}
		l.decisionTerminal = &ref
	}
	state, err := s.copyStateLocked(ctx)
	if err != nil {
		return err
	}
	// The confirmation names the start and the exit the token recorded,
	// or the start the decision recorded when the redirect holds no token.
	// The exit record is also the terminal a handoff of the duty reads as
	// the proof of the cancelled session.
	var start fileversion.RecordRef
	var exit, terminal *fileversion.RecordRef
	if l.state.Token != nil {
		start, exit, terminal = l.state.Token.StartRef, &l.state.Token.ExitRef, &l.state.Token.ExitRef
	}
	if origin == fileversion.RedirectDecisionCancel {
		if decision, ok := l.decision(ctx, decisionID); ok {
			start = decision.StartRef
		}
		if l.decisionTerminal != nil {
			terminal = l.decisionTerminal
		}
	}
	next, err := s.workspace.ConfirmRedirect(ctx, fileversion.RedirectConfirmRequest{
		Operation: fileversion.OperationID(l.state.RedirectID + ":confirmed"), RedirectID: l.state.RedirectID,
		Obligation: l.state.Obligation, Thread: s.threadRef(), HostRunNo: l.state.HostRunNo,
		Owner: l.owner(), LastC: state, Origin: origin, DecisionID: decisionID,
		StartRef: &start, TerminalRef: terminal, ExitRef: exit, StopRefs: l.stopRefs(ctx),
	})
	if err != nil {
		return err
	}
	l.state = next
	return nil
}

// confirmNatural confirms the terminal record of this invocation the
// kernel wrote, then moves the redirect to S with origin natural. The row
// must be the one the wrapper fingerprinted: the same identifier, kind,
// schema and payload digest; the history must show the one original start
// of the duty's run before it, no intervening start and no conflicting
// terminal. The caller holds the lock of the session and the project.
func (l *redirectLane) confirmNatural(ctx context.Context, terminal expectedRecord) error {
	s, run := l.session, l.run
	work, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleBound)
	defer cancel()
	records, err := s.store.Store.History(work, s.thread, 0)
	if err != nil {
		return fmt.Errorf("fileversion/host: the log of the thread %q: %w: %w", s.thread, fileversion.ErrRedirectSettlementUnconfirmed, err)
	}
	expect, err := s.workspace.ExpectationOf(ctx, l.state.Obligation, fileversion.SessionRoleTerminal, terminal.id)
	if err != nil {
		return err
	}
	if expect == nil {
		return fmt.Errorf("fileversion/host: the duty %q recorded no terminal expectation for the record %q: %w",
			l.state.Obligation, terminal.id, fileversion.ErrRedirectNeedsDecision)
	}
	var found []int
	for i, record := range records {
		if record.ID == terminal.id {
			found = append(found, i)
		}
	}
	if len(found) != 1 || records[found[0]].Kind != expect.Kind || int(records[found[0]].Schema) != int(expect.Schema) {
		return fmt.Errorf("fileversion/host: the thread %q holds %d records %q of the terminal of this invocation, want exactly one of the fingerprinted kind and schema: %w",
			s.thread, len(found), terminal.id, fileversion.ErrRedirectNeedsDecision)
	}
	row := records[found[0]]
	sum := sha256.Sum256(row.Payload)
	if hex.EncodeToString(sum[:]) != expect.PayloadSHA256 {
		return fmt.Errorf("fileversion/host: the terminal record %q of thread %q does not carry the bytes the kernel proposed: %w",
			row.ID, s.thread, fileversion.ErrRedirectNeedsDecision)
	}
	var envelope envelopeType
	if err := json.Unmarshal(row.Payload, &envelope); err != nil || envelope.Type != "done" {
		return fmt.Errorf("fileversion/host: the terminal record %q of thread %q is no Done envelope: %w",
			row.ID, s.thread, fileversion.ErrRedirectNeedsDecision)
	}
	// The one original start of the duty's run, before the terminal, with
	// nothing that starts or ends a run in between.
	startExpect, err := s.workspace.ExpectationOf(ctx, l.state.Obligation, fileversion.SessionRoleStart, "")
	if err != nil {
		return err
	}
	originalRun := expect.KernelRunID
	if startExpect != nil && startExpect.KernelRunID != originalRun {
		return fmt.Errorf("fileversion/host: the start %q of the duty %q belongs to the run %q, while the terminal belongs to the run %q: %w",
			startExpect.RecordID, l.state.Obligation, startExpect.KernelRunID, originalRun, fileversion.ErrRedirectNeedsDecision)
	}
	startRow := -1
	for i, record := range records[:found[0]] {
		switch record.Kind {
		case store.KindRunStarted:
			if startExpect != nil && record.ID == startExpect.RecordID {
				startSum := sha256.Sum256(record.Payload)
				if startRow >= 0 || hex.EncodeToString(startSum[:]) != startExpect.PayloadSHA256 {
					return fmt.Errorf("fileversion/host: the start record %q of the duty %q does not match its fingerprint or is not unique: %w",
						startExpect.RecordID, l.state.Obligation, fileversion.ErrRedirectNeedsDecision)
				}
				startRow = i
				continue
			}
			return fmt.Errorf("fileversion/host: the thread %q holds the run start %q before the terminal of the run %q: %w",
				s.thread, record.ID, originalRun, fileversion.ErrRedirectNeedsDecision)
		case store.KindAgentEvent, store.KindRunClosed, store.KindRunCancelled:
			if record.ID != terminal.id {
				return fmt.Errorf("fileversion/host: the thread %q holds the terminal %q before the terminal of the run %q: %w",
					s.thread, record.ID, originalRun, fileversion.ErrRedirectNeedsDecision)
			}
		}
	}
	if startRow < 0 && startExpect != nil {
		return fmt.Errorf("fileversion/host: the start record %q of the duty %q is not in the log of the thread: %w",
			startExpect.RecordID, l.state.Obligation, fileversion.ErrRedirectNeedsDecision)
	}
	if err := s.store.Store.SyncThreadRecord(work, s.thread, row); err != nil {
		return fmt.Errorf("fileversion/host: the terminal record %q at seq %d of thread %q: %w: %w",
			row.ID, row.Seq, s.thread, fileversion.ErrRedirectSettlementUnconfirmed, err)
	}
	l.terminalConfirmed = sessionRefOf(s.threadRef(), row)
	run.setSessionProof(&l.terminalConfirmed)
	redirectSeam("synced")
	if ctx.Err() != nil {
		return ctx.Err()
	}
	state, err := s.copyStateLocked(ctx)
	if err != nil {
		return err
	}
	exit, ok, err := l.exitRef(ctx)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("fileversion/host: the joined run of the duty %q recorded no exit: %w", l.state.Obligation, fileversion.ErrRedirectNeedsDecision)
	}
	start, ok, err := l.startOf(ctx)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("fileversion/host: the start of the invocation of the duty %q is not recorded: %w", l.state.Obligation, fileversion.ErrRedirectNeedsDecision)
	}
	ref := terminal.ref
	next, err := s.workspace.ConfirmRedirect(ctx, fileversion.RedirectConfirmRequest{
		Operation: fileversion.OperationID(l.state.RedirectID + ":confirmed"), RedirectID: l.state.RedirectID,
		Obligation: l.state.Obligation, Thread: s.threadRef(), HostRunNo: l.state.HostRunNo,
		Owner: l.owner(), LastC: state, Origin: fileversion.RedirectNatural,
		StartRef: &start, TerminalRef: &ref, ExitRef: &exit, StopRefs: l.stopRefs(ctx),
	})
	if err != nil {
		return err
	}
	l.state = next
	return nil
}

// confirmNeverEstablished moves the redirect to S with the proof that the
// invocation never entered the session: the launch domain is sealed (the
// run is joined), no writer of the duty is unaccounted for, the ledger
// holds no start expectation for the duty, the log of the thread holds no
// run_started at or after the admission baseline, the duty was not
// resumed from an earlier run, and the duty has no establishment witness.
// A start expectation whose row is missing is ambiguous. A cancelled
// read-only resume instead names the previously confirmed cancellation of
// the thread: that row is confirmed again and recorded as the terminal
// expectation of the duty. The caller holds the lock and the project.
func (l *redirectLane) confirmNeverEstablished(ctx context.Context, origin string) error {
	s, run := l.session, l.run
	if run.owedCaptureNow() || run.writerAdmittedNow() {
		return fmt.Errorf("fileversion/host: the duty %q admitted a writer: %w", l.state.Obligation, fileversion.ErrRedirectNeedsDecision)
	}
	admission, _, err := s.workspace.AdmissionOf(ctx, l.state.Obligation)
	if err != nil {
		return err
	}
	var terminal *fileversion.RecordRef
	work, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleBound)
	defer cancel()
	switch origin {
	case fileversion.RedirectNeverEstablished:
		if admission.ResumedStartRef != nil {
			return fmt.Errorf("fileversion/host: the duty %q continues the resumed run: the absence of a new start is no proof: %w",
				l.state.Obligation, fileversion.ErrRedirectNeedsDecision)
		}
		expect, err := s.workspace.ExpectationOf(ctx, l.state.Obligation, fileversion.SessionRoleStart, "")
		if err != nil {
			return err
		}
		if expect != nil {
			return fmt.Errorf("fileversion/host: the duty %q expected a start the log does not hold: %w",
				l.state.Obligation, fileversion.ErrRedirectNeedsDecision)
		}
		records, err := s.store.Store.History(work, s.thread, run.headBeforeNow())
		if err != nil {
			return err
		}
		for _, record := range records {
			if record.Kind == store.KindRunStarted {
				return fmt.Errorf("fileversion/host: the thread %q holds a run start at or after the admission baseline %d: %w",
					s.thread, run.headBeforeNow(), fileversion.ErrRedirectNeedsDecision)
			}
		}
	case fileversion.RedirectCancelledReadOnly:
		records, err := s.store.Store.History(work, s.thread, 0)
		if err != nil {
			return err
		}
		cancelled := -1
		for i, record := range records {
			if record.Kind == store.KindRunCancelled {
				cancelled = i
			}
		}
		if cancelled < 0 {
			return fmt.Errorf("fileversion/host: the thread %q holds no confirmed cancellation for the read-only resume of the duty %q to reference: %w",
				s.thread, l.state.Obligation, fileversion.ErrRedirectNeedsDecision)
		}
		row := records[cancelled]
		if err := s.store.Store.SyncThreadRecord(work, s.thread, row); err != nil {
			return fmt.Errorf("fileversion/host: the cancellation record %q at seq %d of thread %q: %w: %w",
				row.ID, row.Seq, s.thread, fileversion.ErrRedirectSettlementUnconfirmed, err)
		}
		sum := sha256.Sum256(row.Payload)
		ref, err := s.workspace.RecordSessionExpect(ctx, fileversion.SessionExpectRequest{
			Obligation: l.state.Obligation, HostRunNo: l.state.HostRunNo, Thread: s.threadRef(), Role: fileversion.SessionRoleTerminal,
			KernelRunID: trimRunSuffix(row.ID), RecordID: row.ID, Kind: row.Kind, Schema: uint64(row.Schema),
			PayloadSHA256: hex.EncodeToString(sum[:]),
		})
		if err != nil {
			return err
		}
		terminal = &ref
		confirmed := sessionRefOf(s.threadRef(), row)
		l.terminalConfirmed = confirmed
		run.setSessionProof(&confirmed)
		redirectSeam("synced")
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	state, err := s.copyStateLocked(ctx)
	if err != nil {
		return err
	}
	baseline := l.baseline(ctx)
	next, err := s.workspace.ConfirmRedirect(ctx, fileversion.RedirectConfirmRequest{
		Operation: fileversion.OperationID(l.state.RedirectID + ":confirmed"), RedirectID: l.state.RedirectID,
		Obligation: l.state.Obligation, Thread: s.threadRef(), HostRunNo: l.state.HostRunNo,
		Owner: l.owner(), LastC: state, Origin: origin, TerminalRef: terminal, NoStartProof: &baseline, StopRefs: l.stopRefs(ctx),
	})
	if err != nil {
		return err
	}
	l.state = next
	return nil
}

// finishFiles does the file side of the redirect in S and moves it to D:
// the established run reuses its opening or repeats the opening scan
// under the same duty, the distinct end-of-round scan runs even for a run
// without tools, and the frame that closes the duty carries the
// completion. A run that never established closes its duty with the
// completion and no node. The frame is the unfreeze: nothing else writes
// it.
func (l *redirectLane) finishFiles(ctx context.Context) error {
	s := l.session
	run := l.run
	if !run.establishedNow() {
		state, err := s.copyStateLocked(ctx)
		if err != nil {
			return err
		}
		reason := fileversion.FinishSetupNotEstablished
		if l.state.Confirmed != nil && l.state.Confirmed.Origin == fileversion.RedirectCancelledReadOnly {
			reason = fileversion.FinishCancelledReadOnlyResume
		}
		run.mu.Lock()
		duty := run.obligation
		run.mu.Unlock()
		return s.withProject(func() error {
			return s.workspace.CloseObligation(ctx, fileversion.CloseObligationRequest{
				Operation: run.finishOperation(duty), Obligation: duty.Obligation, Owner: l.owner(),
				LastC: state, SaveOp: fileversion.SaveOperation(duty.Obligation), Reason: reason,
				SessionProof: run.sessionProofNow(), Redirect: l.completion(),
			})
		})
	}
	if run.owedCapture() {
		return fmt.Errorf("fileversion/host: a writer of the duty %q is not known to have stopped: %w",
			l.state.Obligation, fileversion.ErrRedirectNeedsDecision)
	}
	outcome, err := run.finishFiles(ctx, l.completion())
	l.savepoint = outcome
	return err
}

// release gives the seat back and the run's ownership of the session
// after the completion is durable, so the queued work may proceed. A run
// the session no longer owns was released already.
func (l *redirectLane) release() {
	if l.run == nil || l.session.currentRun() != l.run {
		return
	}
	l.run.releaseSeat(context.WithoutCancel(context.Background()))
	l.session.release(l.run)
}

// completion is the effect the finish frame carries.
func (l *redirectLane) completion() *fileversion.RedirectCompletion {
	if l.state.Confirmed == nil {
		return nil
	}
	return &fileversion.RedirectCompletion{RedirectID: l.state.RedirectID, Confirmed: l.state.ConfirmedRef}
}

// owner is the holder that closes the duty.
func (l *redirectLane) owner() fileversion.Owner {
	l.run.mu.Lock()
	defer l.run.mu.Unlock()
	return l.run.obligation.Owner
}

// stopRefs names the durable stop records of the writers the duty
// admitted, read from the ledger: the planner refuses a token or a
// confirmation that leaves a prepared capture neither stopped nor
// landed.
func (l *redirectLane) stopRefs(ctx context.Context) []fileversion.RecordRef {
	refs, err := l.session.workspace.WriterStopsOf(ctx, l.state.Obligation)
	if err != nil {
		return nil
	}
	return refs
}

// recordedToken reads the original credential the run_exit record of this
// duty kept. The record is the durable token; the lane never collects a
// token from another invocation or reconstructs one from the thread.
func (l *redirectLane) recordedToken(ctx context.Context) (fileversion.SessionToken, fileversion.RecordRef, bool, error) {
	exit, ok, err := l.exitRef(ctx)
	if err != nil || !ok {
		return fileversion.SessionToken{}, fileversion.RecordRef{}, false, err
	}
	ask, err := l.session.workspace.RunExitOf(ctx, exit)
	if err != nil {
		return fileversion.SessionToken{}, fileversion.RecordRef{}, false, err
	}
	token, err := fileversion.DecodeSessionToken(ask.ExitToken)
	if err != nil || token.ThreadID != l.session.thread {
		return fileversion.SessionToken{}, fileversion.RecordRef{}, false, nil
	}
	return token, exit, true, nil
}

// exitRef names the run_exit record of the duty of the run.
func (l *redirectLane) exitRef(ctx context.Context) (fileversion.RecordRef, bool, error) {
	run := l.run
	run.mu.Lock()
	duty := run.obligation
	run.mu.Unlock()
	ref, err := l.session.workspace.ExitOf(ctx, duty.Obligation, l.owner())
	if errors.Is(err, fileversion.ErrNotFound) {
		// No exit record of this holder: the invocation left no durable
		// credential, which proves nothing.
		return fileversion.RecordRef{}, false, nil
	}
	if err != nil {
		return fileversion.RecordRef{}, false, err
	}
	return ref, ref.Op != "", nil
}

// startOf names the record that proves the start of the invocation: the
// session expectation of the start, else the establishment of the duty.
func (l *redirectLane) startOf(ctx context.Context) (fileversion.RecordRef, bool, error) {
	if expect, ok := l.run.expectationOf(fileversion.SessionRoleStart); ok {
		return expect.ref, true, nil
	}
	ref, err := l.session.workspace.EstablishmentOf(ctx, l.state.Obligation)
	if errors.Is(err, fileversion.ErrNotFound) {
		return fileversion.RecordRef{}, false, nil
	}
	if err != nil {
		return fileversion.RecordRef{}, false, err
	}
	return ref, ref.Op != "", nil
}

// decision reads one recorded decision of the redirect.
func (l *redirectLane) decision(ctx context.Context, decisionID string) (fileversion.RedirectDecisionAsk, bool) {
	if decisionID == "" {
		return fileversion.RedirectDecisionAsk{}, false
	}
	decision, err := l.session.workspace.RedirectDecision(ctx, l.state.RedirectID, decisionID)
	if err != nil {
		return fileversion.RedirectDecisionAsk{}, false
	}
	return decision, true
}

// baseline names the obligation_open record of the duty.
func (l *redirectLane) baseline(ctx context.Context) fileversion.RecordRef {
	l.run.mu.Lock()
	start := l.run.obligation.Start
	l.run.mu.Unlock()
	return start
}

// cancelledRowAt finds the record the settlement of one token wrote: the
// row at the token's expected head, which is the next assignable sequence
// before the settlement, must be the run_cancelled record of schema 2
// whose ID is the run ID with the -cancel suffix.
func cancelledRowAt(ctx context.Context, durable DurableStore, token fileversion.SessionToken) (store.Record, error) {
	records, err := durable.History(ctx, token.ThreadID, 0)
	if err != nil {
		return store.Record{}, fmt.Errorf("fileversion/host: read the log of the thread %q: %w", token.ThreadID, err)
	}
	head := token.ExpectedHead
	if head < 0 || head >= int64(len(records)) {
		return store.Record{}, fmt.Errorf("fileversion/host: the thread %q holds no record at the head %d of the run %q",
			token.ThreadID, head, token.RunID)
	}
	row := records[head]
	if row.Seq != head || row.Kind != store.KindRunCancelled || row.Schema != store.SchemaV2 || row.ID != token.RunID+"-cancel" {
		return store.Record{}, fmt.Errorf("fileversion/host: the record at the head %d of the thread %q is a %s of schema %d with the ID %q, "+
			"not the run_cancelled record of the run %q", head, token.ThreadID, row.Kind, row.Schema, row.ID, token.RunID)
	}
	return row, nil
}

// SettlementInspection is what the user sees before an explicit decision:
// the still-incomplete original run and its revision, as the kernel and
// the ledger hold them.
type SettlementInspection struct {
	// RedirectID names the frozen redirect.
	RedirectID string

	// Obligation names the duty.
	Obligation fileversion.ObligationID

	// Stage is the stage of the redirect.
	Stage string

	// OriginalRun is the kernel run the duty's invocation is: the run a
	// decision may settle.
	OriginalRun string

	// Target is the current incomplete run of the thread and its head:
	// the exact tuple a decision authorizes. Nil when the thread holds no
	// incomplete run.
	Target *fileversion.SessionToken

	// OriginalToken is the token the redirect recorded, nil when none is
	// durable. A decision never fills or revises it.
	OriginalToken *fileversion.SessionToken
}

// InspectSettlement shows the exact still-incomplete original run and its
// revision. It writes nothing. A completed redirect has nothing to
// inspect and is refused as such.
func (s *Session) InspectSettlement(ctx context.Context) (SettlementInspection, error) {
	if err := s.checkOpen(); err != nil {
		return SettlementInspection{}, err
	}
	lane := &redirectLane{session: s, request: RedirectRequest{Thread: s.thread}}
	s.redirectMu.Lock()
	defer s.redirectMu.Unlock()
	if err := lane.subject(ctx); err != nil {
		return SettlementInspection{}, err
	}
	if lane.state.RedirectID == "" || lane.run == nil || lane.state.Stage == fileversion.RedirectStageD {
		return SettlementInspection{}, fmt.Errorf("fileversion/host: the thread %q holds no frozen redirect to inspect: %w",
			s.thread, fileversion.ErrNotFound)
	}
	if !lane.run.joined() {
		return SettlementInspection{}, fmt.Errorf("fileversion/host: the run of the duty %q is not joined yet: %w",
			lane.state.Obligation, fileversion.ErrRedirectNeedsDecision)
	}
	target, err := settlementTarget(ctx, s.managed, s.thread)
	if err != nil && !errors.Is(err, agent.ErrNothingToSettle) {
		return SettlementInspection{}, err
	}
	original, err := s.workspace.OriginalRunOf(ctx, lane.state.Obligation)
	if err != nil {
		return SettlementInspection{}, err
	}
	inspection := SettlementInspection{
		RedirectID: lane.state.RedirectID, Obligation: lane.state.Obligation, Stage: lane.state.Stage, OriginalRun: original,
	}
	if target != nil && target.RunID == original {
		// Only the original run of the duty is shown as its target; a
		// successor on the same thread is another run's business.
		inspection.Target = &fileversion.SessionToken{ThreadID: target.ThreadID, RunID: target.RunID, ExpectedHead: target.ExpectedHead}
	}
	if lane.state.Token != nil {
		token := lane.state.Token.OriginalToken
		inspection.OriginalToken = &token
	}
	return inspection, nil
}

// SettlementDecision is one explicit decision after an inspection.
type SettlementDecision struct {
	// DecisionID is the immutable identifier of the decision. A retry with
	// the same identifier authorizes nothing new.
	DecisionID string

	// Expected is the tuple the user saw and confirmed: the run and the
	// head the decision authorizes. A target that moved on is refused.
	Expected fileversion.SessionToken

	// Choice is settleInspectedRun or quarantineThread.
	Choice string

	// Supersedes names the decision this one replaces, empty for the
	// first one.
	Supersedes string
}

// SettleInspected records the decision and settles with its own exact
// target.
//
// The decision is persisted before the settlement runs. Under the lock,
// the ownership of the store and the project are held while the tuple is
// checked against the kernel and against the original run of the duty: a
// successor's tuple, or a target that moved on, is refused and nothing is
// recorded. Only the latest decision of a redirect may act; a superseded
// identifier authorizes nothing, and its retry is a status. The
// settlement uses the same session-sync protocol as the original token,
// and the confirmation carries the decision's identifier; the original
// token of the redirect is never filled or revised. A quarantine keeps
// the thread isolated: the decision is recorded and the redirect stays
// frozen.
func (s *Session) SettleInspected(ctx context.Context, decision SettlementDecision) (OperationStatus, error) {
	if err := s.checkOpen(); err != nil {
		return OperationStatus{}, err
	}
	if decision.DecisionID == "" {
		return OperationStatus{}, fmt.Errorf("fileversion/host: the decision has no identifier: %w", ErrInvalidConfig)
	}
	lane := &redirectLane{session: s, request: RedirectRequest{Thread: s.thread}}
	s.redirectMu.Lock()
	defer s.redirectMu.Unlock()
	if err := lane.subject(ctx); err != nil {
		return OperationStatus{}, err
	}
	if lane.state.RedirectID == "" || lane.run == nil {
		return OperationStatus{}, fmt.Errorf("fileversion/host: the thread %q is not frozen by a redirect this session holds: %w", s.thread, fileversion.ErrNotFound)
	}
	if lane.state.Stage == fileversion.RedirectStageD {
		return lane.status(fileversion.RedirectStageD, nil), nil
	}
	if !lane.run.joined() {
		return OperationStatus{}, fmt.Errorf("fileversion/host: the run of the duty %q is not joined yet: %w",
			lane.state.Obligation, fileversion.ErrRedirectNeedsDecision)
	}
	defer lane.remember()
	var status OperationStatus
	err := s.withProject(func() error {
		return s.workspace.UnderProject(ctx, func(held context.Context) error {
			if err := s.store.Verify(); err != nil {
				return fmt.Errorf("%w: the session store: %w", fileversion.ErrRedirectSettlementUnconfirmed, err)
			}
			var err error
			status, err = lane.decide(held, decision)
			return err
		})
	})
	if err != nil || lane.state.Stage != fileversion.RedirectStageS {
		return status, err
	}
	redirectSeam(fileversion.RedirectStageS)
	if err := lane.reproveSession(ctx); err != nil {
		return lane.status(fileversion.RedirectStageS, err), nil
	}
	if err := lane.finishFiles(ctx); err != nil {
		return lane.status(fileversion.RedirectStageS, err), nil
	}
	if err := lane.reread(ctx); err != nil {
		return lane.status(fileversion.RedirectStageS, err), nil
	}
	redirectSeam(fileversion.RedirectStageD)
	lane.release()
	return lane.status(fileversion.RedirectStageD, nil), nil
}

// reread reads the redirect back from the ledger after the completion
// frame, so the reported stage is the committed one.
func (l *redirectLane) reread(ctx context.Context) error {
	state, err := l.session.workspace.Redirect(ctx, l.state.RedirectID)
	if err != nil {
		return err
	}
	l.state = state
	return nil
}

// reproveSession sets the session proof the finish frame carries: the
// row the confirmation of the redirect relied on, read again from the
// log of the thread and confirmed durable once more. A session that
// resumes a redirect at S has no memory of the row the old process
// synced; the records of the redirect name it.
func (l *redirectLane) reproveSession(ctx context.Context) error {
	s, run := l.session, l.run
	if run.sessionProofNow() != nil {
		return nil
	}
	confirmed := l.state.Confirmed
	if confirmed == nil {
		return fmt.Errorf("fileversion/host: the redirect %q reached S without a confirmation: %w", l.state.RedirectID, fileversion.ErrRedirectConflict)
	}
	if confirmed.Origin == fileversion.RedirectNeverEstablished {
		// No run started: the duty closes without a session proof.
		return nil
	}
	work, cancel := contextWithoutCancelWithDeadline(ctx)
	defer cancel()
	records, err := s.store.Store.History(work, s.thread, 0)
	if err != nil {
		return fmt.Errorf("fileversion/host: the log of the thread %q: %w: %w", s.thread, fileversion.ErrRedirectSettlementUnconfirmed, err)
	}
	var row *store.Record
	switch confirmed.Origin {
	case fileversion.RedirectNatural, fileversion.RedirectCancelledReadOnly:
		if confirmed.TerminalRef == nil {
			return fmt.Errorf("fileversion/host: the confirmation of the redirect %q names no terminal: %w", l.state.RedirectID, fileversion.ErrRedirectConflict)
		}
		expect, err := s.workspace.ExpectationOf(ctx, l.state.Obligation, fileversion.SessionRoleTerminal, "")
		if err != nil {
			return err
		}
		if expect == nil {
			return fmt.Errorf("fileversion/host: the terminal expectation of the duty %q is not recorded: %w", l.state.Obligation, fileversion.ErrRedirectConflict)
		}
		for i := range records {
			if records[i].ID == expect.RecordID {
				row = &records[i]
			}
		}
	case fileversion.RedirectOriginalCancel:
		settled, err := s.workspace.OriginalRunOf(ctx, l.state.Obligation)
		if err != nil {
			return err
		}
		for i := range records {
			if records[i].Kind == store.KindRunCancelled && records[i].ID == settled+"-cancel" {
				row = &records[i]
			}
		}
	case fileversion.RedirectDecisionCancel:
		decision, ok := l.decision(ctx, confirmed.DecisionID)
		if !ok {
			return fmt.Errorf("fileversion/host: the confirmation of the redirect %q names no recorded decision: %w", l.state.RedirectID, fileversion.ErrRedirectConflict)
		}
		target, err := fileversion.DecodeSessionToken(decision.ExactTarget)
		if err != nil {
			return err
		}
		for i := range records {
			if records[i].Kind == store.KindRunCancelled && records[i].ID == target.RunID+"-cancel" {
				row = &records[i]
			}
		}
	}
	if row == nil {
		return fmt.Errorf("fileversion/host: the record the confirmation of the redirect %q relied on is not in the log of the thread %q: %w",
			l.state.RedirectID, s.thread, fileversion.ErrRedirectConflict)
	}
	if err := s.store.Store.SyncThreadRecord(work, s.thread, *row); err != nil {
		return fmt.Errorf("fileversion/host: the record %q at seq %d of thread %q: %w: %w",
			row.ID, row.Seq, s.thread, fileversion.ErrRedirectSettlementUnconfirmed, err)
	}
	proof := sessionRefOf(s.threadRef(), *row)
	run.setSessionProof(&proof)
	return nil
}

// decide records the decision and runs the settlement it authorizes. The
// caller holds the lock of the session and the project; the file finish
// runs after the lock is released.
func (l *redirectLane) decide(ctx context.Context, decision SettlementDecision) (OperationStatus, error) {
	s := l.session
	// The decision binds the original run of the duty: a successor's tuple
	// on the same thread never settles under the old redirect.
	original, err := s.workspace.OriginalRunOf(ctx, l.state.Obligation)
	if err != nil {
		return OperationStatus{}, err
	}
	if original == "" || decision.Expected.RunID != original {
		return OperationStatus{}, fmt.Errorf("fileversion/host: the decision authorizes the run %q, while the duty %q is the run %q: %w",
			decision.Expected.RunID, l.state.Obligation, original, fileversion.ErrRedirectConflict)
	}
	latest, hasLatest, err := s.workspace.LatestDecision(ctx, l.state.RedirectID)
	if err != nil {
		return OperationStatus{}, err
	}
	if prior, recorded := l.decision(ctx, decision.DecisionID); recorded {
		// A recorded decision acts only while it is the latest one; a
		// superseded identifier authorizes nothing.
		if hasLatest && latest.DecisionID != decision.DecisionID {
			return l.status(l.state.Stage, fmt.Errorf("fileversion/host: the decision %q is superseded by %q: %w",
				decision.DecisionID, latest.DecisionID, fileversion.ErrRedirectConflict)), nil
		}
		if prior.ExactTarget != decision.Expected.Encode() {
			return l.status(l.state.Stage, fmt.Errorf("fileversion/host: the decision %q authorized another tuple: %w",
				decision.DecisionID, fileversion.ErrOperationMismatch)), nil
		}
		if prior.Choice == DecisionQuarantineHost || l.state.Stage != fileversion.RedirectStageW && l.state.Stage != fileversion.RedirectStageP {
			return l.status(l.state.Stage, nil), nil
		}
		return l.settleByDecision(ctx, decision)
	}
	if hasLatest && decision.Supersedes != latest.DecisionID {
		return OperationStatus{}, fmt.Errorf("fileversion/host: the decision %q supersedes %q, while the decision %q is the latest one: %w",
			decision.DecisionID, decision.Supersedes, latest.DecisionID, fileversion.ErrRedirectConflict)
	}
	target, err := settlementTarget(ctx, s.managed, s.thread)
	if err != nil {
		return OperationStatus{}, fmt.Errorf("fileversion/host: the thread %q holds no incomplete run to decide on: %w", s.thread, err)
	}
	if target.RunID != decision.Expected.RunID || target.ExpectedHead != decision.Expected.ExpectedHead {
		return OperationStatus{}, fmt.Errorf("fileversion/host: the target of the decision moved on: the thread %q now holds the run %q at the head %d: %w",
			s.thread, target.RunID, target.ExpectedHead, fileversion.ErrRedirectConflict)
	}
	start, ok, err := l.startOf(ctx)
	if err != nil {
		return OperationStatus{}, err
	}
	if !ok {
		return OperationStatus{}, fmt.Errorf("fileversion/host: the start of the invocation of the duty %q is not recorded: %w",
			l.state.Obligation, fileversion.ErrRedirectNeedsDecision)
	}
	state, err := s.copyStateLocked(ctx)
	if err != nil {
		return OperationStatus{}, err
	}
	_, err = s.workspace.RecordRedirectDecision(ctx, fileversion.RedirectDecisionRequest{
		Operation:  fileversion.OperationID(l.state.RedirectID + ":decision:" + decision.DecisionID),
		DecisionID: decision.DecisionID, RedirectID: l.state.RedirectID, Obligation: l.state.Obligation,
		Thread: s.threadRef(), Owner: l.owner(), LastC: state, StartRef: start,
		Choice: decision.Choice, ExactTarget: decision.Expected, SupersedesDecisionID: decision.Supersedes,
	})
	if err != nil {
		return OperationStatus{}, err
	}
	if decision.Choice == DecisionQuarantineHost {
		return l.status(l.state.Stage, nil), nil
	}
	return l.settleByDecision(ctx, decision)
}

// settleByDecision settles with the decision's own target and confirms
// with origin decisionCancel. The caller holds the lock of the session.
func (l *redirectLane) settleByDecision(ctx context.Context, decision SettlementDecision) (OperationStatus, error) {
	if l.state.Stage == fileversion.RedirectStageS || l.state.Stage == fileversion.RedirectStageD {
		return l.status(l.state.Stage, nil), nil
	}
	if err := l.settleWith(ctx, decision.Expected, fileversion.RedirectDecisionCancel, decision.DecisionID); err != nil {
		return l.status(l.state.Stage, err), nil
	}
	return l.status(fileversion.RedirectStageS, nil), nil
}

// DecisionQuarantineHost is the host's name of the quarantine choice.
const DecisionQuarantineHost = fileversion.DecisionQuarantineThread

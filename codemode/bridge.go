package codemode

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dailz1/go-agent/tool"
)

// nestedExecKey is the private context marker carried by every nested tool
// call. It is unexported: host code cannot forge it, only forward it.
type nestedExecKey struct{}

// hardAgentError wraps a hard fault for the Agent loop with a bounded,
// non-blocking Error(): the category text only. The cause stays reachable
// via Unwrap for diagnostics that choose to format it.
type hardAgentError struct {
	category string
	cause    error
}

func (e *hardAgentError) Error() string { return "codemode: " + e.category }
func (e *hardAgentError) Unwrap() error { return e.cause }

// execResponse is what supervise hands back to runCodeTool.Execute.
type execResponse struct {
	result            *tool.ToolResult
	hardErr           error
	cleanupIncomplete bool
}

// runResult is the buffered owner-done signal.
type runResult struct {
	outcome RunOutcome
	err     error
}

// hardFault is a hard error: it selects the terminal cause when none is
// registered and interrupts the Agent round via a wrapped Go error.
type hardFault struct {
	err     error
	message string
}

type completion struct {
	callID  uint64
	value   json.RawMessage
	failure *Failure
}

type hostJob struct {
	callID     uint64
	name       string
	args       json.RawMessage
	acceptedAt time.Time
}

type approvalCountdown struct {
	name     string
	deadline time.Time
	callback approvalCallbackState
}

// These states apply only after the countdown moves out of the slot queue.
type approvalCallbackState uint8

const (
	approvalUncommitted approvalCallbackState = iota
	approvalCommitted
	approvalDeadlinePassed
)

// execution is one admitted run_code run and everything it owns: admission
// and delivery gates, counters, host workers, the inbox, the image table
// and the stdout budget. e.mu is the short critical section shared by the
// stop transition and the delivery reservation; it is never held
// across user code, tool calls, approval callbacks or resolver entries.
type execution struct {
	id       string
	gen      *generation
	mode     *CodeMode
	executor Executor
	source   *tool.Registry
	limits   Limits
	ctx      context.Context
	cancel   context.CancelFunc

	mu                 *sync.Mutex
	admOpen            bool
	deliveryOpen       bool
	stopReq            bool
	stoppedAt          time.Time
	settled            bool
	causeSet           bool
	cause              FailureKind
	causeMsg           string
	callsSubmitted     int
	pendingCalls       int
	deliveriesInFlight int
	hostOutstanding    int
	vmExited           bool
	cleanupComplete    bool
	terminalPublished  bool
	interruptFn        func()
	outcome            *RunOutcome
	callSeq            uint64
	hostDataBytes      int
	imagesAccepted     int
	record             *runRecord
	stopCaller         func() bool
	stopLifetime       func() bool
	listeners          sync.WaitGroup

	// Credited wall clock and approval countdowns share mu with cause selection.
	wallStarted   time.Time
	wallCredit    time.Duration
	wallWindow    time.Time
	wallApproving int
	wallTimer     hostTimer
	wallGen       uint64
	wallFire      chan struct{}
	wallChanged   chan struct{}
	wallQuit      chan struct{}

	approvalWaitTimeout time.Duration
	countdowns          map[uint64]approvalCountdown
	callbackCountdowns  map[uint64]approvalCountdown
	abandonedCalls      map[uint64]struct{}
	countdownTimer      hostTimer
	countdownChanged    chan struct{}

	jobs        chan hostJob
	inbox       chan completion
	stopCh      chan struct{}
	drainCh     chan struct{}
	drainOnce   sync.Once
	workersWG   sync.WaitGroup
	ownerWG     sync.WaitGroup
	ownerDone   chan runResult
	hardErrCh   chan hardFault
	hardPending atomic.Bool

	imagesMu sync.Mutex
	images   map[string]tool.Image
	imageSeq int

	stdoutMu   sync.Mutex
	stdoutBuf  []byte
	stdoutFull bool
}

// newExecution builds the record under the CodeMode admission and ledger locks.
func (m *CodeMode) newExecution(t *runCodeTool, parent context.Context, started time.Time, record *runRecord) *execution {
	// The nested-execution marker rides the call ctx: any wrapper that
	// forwards ctx into another run_code Execute is rejected.
	values := parent
	if record != nil {
		values = context.WithoutCancel(parent)
	}
	ctx, cancel := context.WithCancel(context.WithValue(values, nestedExecKey{}, struct{}{}))
	e := &execution{
		id:                  fmt.Sprintf("exec-%d", m.seq.Add(1)),
		mu:                  new(sync.Mutex),
		record:              record,
		gen:                 t.gen,
		mode:                m,
		executor:            m.executor,
		source:              m.source,
		ctx:                 ctx,
		cancel:              cancel,
		wallStarted:         started,
		wallTimer:           m.runtime.Clock.NewTimer(m.cfg.wallClock - m.runtime.Clock.Now().Sub(started)),
		wallFire:            make(chan struct{}),
		wallChanged:         make(chan struct{}),
		wallQuit:            make(chan struct{}),
		approvalWaitTimeout: m.cfg.approvalWaitTimeout,
		countdowns:          make(map[uint64]approvalCountdown),
		callbackCountdowns:  make(map[uint64]approvalCountdown),
		abandonedCalls:      make(map[uint64]struct{}),
		countdownChanged:    make(chan struct{}),
		jobs:                make(chan hostJob, m.cfg.maxCalls),
		inbox:               make(chan completion, m.cfg.maxCalls),
		stopCh:              make(chan struct{}),
		drainCh:             make(chan struct{}),
		ownerDone:           make(chan runResult, 1),
		hardErrCh:           make(chan hardFault, 1),
		images:              make(map[string]tool.Image),
	}
	if record != nil {
		e.id = record.id
		e.mu = &record.mu
		record.execution = e
		e.listeners.Add(2)
		e.stopCaller = context.AfterFunc(parent, func() {
			defer e.listeners.Done()
			e.mu.Lock()
			if !record.transferred && e.registerCauseLocked(FailureCancelled, "parent context cancelled") {
				e.stopLocked()
			}
			e.mu.Unlock()
		})
		e.stopLifetime = context.AfterFunc(m.bg.lifetime, func() {
			defer e.listeners.Done()
			e.requestStop(FailureCancelled, "background lifetime cancelled")
		})
	}
	e.limits = Limits{
		WallClock:          m.cfg.wallClock,
		VMExitTimeout:      m.cfg.vmExitTimeout,
		HostDrainTimeout:   m.cfg.hostDrainTimeout,
		MaxCalls:           m.cfg.maxCalls,
		MaxHostConcurrency: m.cfg.maxHostConcurrency,
		SourceBytes:        m.cfg.sourceBytes,
		ArgsBytes:          m.cfg.argsBytes,
		HostResultBytes:    m.cfg.hostResultBytes,
		HostDataBytes:      m.cfg.hostDataBytes,
		MaxImages:          m.cfg.maxImages,
		StdoutBytes:        m.cfg.stdoutBytes,
		OutputBytes:        m.cfg.outputBytes,
		ProjectionDepth:    m.cfg.projectionDepth,
		ProjectionElements: m.cfg.projectionElements,
		GuestSteps:         m.cfg.guestSteps,
		GuestMemoryBytes:   m.cfg.guestMemoryBytes,
	}
	e.mu.Lock()
	e.admOpen = !e.stopReq
	e.deliveryOpen = !e.stopReq
	e.mu.Unlock()
	return e
}

func (e *execution) start(t *runCodeTool, code string) {
	m := e.mode
	e.workersWG.Add(m.cfg.maxHostConcurrency)
	e.ownerWG.Add(1)
	go e.wallDriver()
	go e.countdownDriver()
	go func() {
		defer e.ownerWG.Done()
		// A panic from any Executor implementation (custom backends included)
		// must not escape the owner goroutine: the Agent's Tool.Execute
		// recovery cannot catch it across this boundary. Route it through the
		// normal completion path as an infrastructure fault.
		var outcome RunOutcome
		var runErr error
		defer func() {
			if recovered := recover(); recovered != nil {
				outcome = RunOutcome{}
				runErr = fmt.Errorf("executor panicked: %v", recovered)
			}
			e.ownerDone <- runResult{outcome: outcome, err: runErr}
		}()
		req := RunRequest{
			Source:     code,
			Generation: t.gen.version,
			Tools:      cloneDescriptors(t.gen.tools),
			Host:       hostAdapter{e},
			Limits:     e.limits,
			Control:    &executionControl{e},
		}
		switch exec := e.executor.(type) {
		case *GojaExecutor:
			rank := rankDiscovery(e.gen.searchIndex, e.gen.discovery, req.Control.StopRequested)
			outcome, runErr = exec.RunWithDiscovery(e.ctx, req, e.gen.discovery, rank)
		case *SubprocessExecutor:
			outcome, runErr = exec.runWithDiscovery(e.ctx, req, e.gen.searchCorpus)
		case optedDiscoveryExecutor:
			rank := rankDiscovery(e.gen.searchIndex, e.gen.discovery, req.Control.StopRequested)
			outcome, runErr = exec.RunWithDiscovery(e.ctx, req, cloneDiscovery(e.gen.discovery), rank)
		default:
			outcome, runErr = exec.Run(e.ctx, req)
		}
	}()
	for range m.cfg.maxHostConcurrency {
		go func() {
			defer e.workersWG.Done()
			e.workerLoop()
		}()
	}
}

// hostAdapter adapts the execution to the executor-facing Host interface.
type hostAdapter struct{ e *execution }

// cloneDescriptors deep-copies the descriptor slice including schema bytes:
// a custom Executor must not be able to reach or mutate the generation's
// canonical bytes through RunRequest.
func cloneDescriptors(tools []ToolDescriptor) []ToolDescriptor {
	out := make([]ToolDescriptor, len(tools))
	for i, desc := range tools {
		out[i] = ToolDescriptor{
			Name:        desc.Name,
			Description: desc.Description,
			InputSchema: append(json.RawMessage(nil), desc.InputSchema...),
		}
	}
	return out
}

// Submit admits one nested call on the VM owner goroutine. It
// validates, counts and enqueues without touching the tool.
func (h hostAdapter) Submit(name string, args json.RawMessage) (uint64, *Failure) {
	e := h.e
	e.mu.Lock()
	if !e.admOpen || e.stopReq {
		e.mu.Unlock()
		return 0, &Failure{Kind: FailureInternal, Message: "execution no longer accepts calls"}
	}
	e.callsSubmitted++
	if e.callsSubmitted > e.limits.MaxCalls {
		e.registerCauseLocked(FailureCallLimit, fmt.Sprintf("more than %d submit attempts", e.limits.MaxCalls))
		e.stopLocked()
		e.mu.Unlock()
		return 0, &Failure{Kind: FailureCallLimit, Message: fmt.Sprintf("more than %d submit attempts; execution terminated", e.limits.MaxCalls)}
	}
	if !e.gen.allowSet[name] {
		e.mu.Unlock()
		return 0, &Failure{Kind: FailureNotFound, Message: fmt.Sprintf("tool %q is not exposed to this execution", name)}
	}
	if len(args) == 0 || args[0] != '{' || !json.Valid(args) || len(args) > e.limits.ArgsBytes {
		e.mu.Unlock()
		return 0, &Failure{Kind: FailureArgsInvalid, Message: fmt.Sprintf("arguments must be one JSON object within %d bytes", e.limits.ArgsBytes)}
	}
	e.pendingCalls++
	e.callSeq++
	id := e.callSeq
	select {
	case e.jobs <- hostJob{callID: id, name: name, args: copyRaw(args), acceptedAt: e.mode.runtime.Clock.Now()}:
	default:
		e.pendingCalls--
		e.mu.Unlock()
		return 0, &Failure{Kind: FailureInternal, Message: "host job queue full"}
	}
	// queued is emitted while still holding e.mu so its sequence number is
	// assigned before any worker can emit approving/started for this job.
	e.mode.emit(CallEvent{ExecID: e.id, Generation: e.gen.version, CallID: id, Tool: name, State: CallQueued})
	e.mu.Unlock()
	return id, nil
}

// workerLoop pulls jobs until stop. Every job runs the same fixed ordering:
// resolve the live handle once, read Info from that same handle once,
// authorize from the live metadata, then execute the authorized handle.
func (e *execution) workerLoop() {
	for {
		select {
		case job := <-e.jobs:
			e.runJob(job)
		case <-e.stopCh:
			return
		case <-e.drainCh:
			return
		}
	}
}

func (e *execution) runJob(job hostJob) {
	e.mu.Lock()
	if e.stopReq || e.ctx.Err() != nil {
		e.pendingCalls--
		e.mu.Unlock()
		e.mode.emit(CallEvent{ExecID: e.id, Generation: e.gen.version, CallID: job.callID, Tool: job.name, State: CallCancelledBeforeStart})
		return
	}
	e.hostOutstanding++
	e.mu.Unlock()

	t, ok := e.source.Get(job.name)
	if !ok {
		e.rejectJob(job, &Failure{Kind: FailureNotFound, Message: fmt.Sprintf("tool %q not found", job.name)})
		return
	}
	if isCodeModeWrapper(t) {
		// Recursion guard: no codemode wrapper of any instance is callable
		// from script, even under a custom name.
		e.rejectJob(job, &Failure{Kind: FailureNotFound, Message: "codemode wrappers cannot be called from scripts"})
		return
	}
	info, err := safeInfo(t)
	if err != nil {
		e.hardExit(err, "tool info failed")
		return
	}
	if info.Name != job.name {
		e.rejectJob(job, &Failure{Kind: FailureCatalogStale, Message: fmt.Sprintf("tool at %q reports a different name %q; Refresh required", job.name, info.Name)})
		return
	}
	liveSchema, err := json.Marshal(info.Parameters)
	if err != nil || string(liveSchema) != e.gen.paramsFP[job.name] {
		e.rejectJob(job, &Failure{Kind: FailureCatalogStale, Message: fmt.Sprintf("tool %q parameters changed since the advertised catalog; Refresh required", job.name)})
		return
	}

	if info.RequiresApproval {
		e.beginApproval(job)
		if e.mode.approval == nil {
			if e.endApproval(job, nil) {
				e.rejectJob(job, &Failure{Kind: FailureDenied, Message: fmt.Sprintf("tool %q requires approval but no approval callback is configured", job.name)})
			}
			return
		}
		release, ok := e.mode.acquireApproval(e.ctx)
		if !ok {
			if e.endApproval(job, nil) {
				e.cancelBeforeStart(job)
			}
			return
		}
		e.mode.reach("before_approval_callback_admission", e.id)
		if !e.admitApprovalCallback(job.callID) {
			release()
			if e.endApproval(job, nil) {
				e.cancelBeforeStart(job)
			}
			return
		}
		approvalArgs := copyRaw(job.args)
		e.mode.reach("before_approval_callback_commit", e.id)
		if committed, denialNote := e.commitApprovalCallback(job.callID); !committed {
			release()
			if e.endApproval(job, nil) {
				if denialNote != "" {
					e.mu.Lock()
					e.hostOutstanding--
					e.mu.Unlock()
					e.deliverAutoDenial(CallEvent{ExecID: e.id, Generation: e.gen.version,
						CallID: job.callID, Tool: job.name, State: CallDenied, Note: denialNote})
				} else {
					e.cancelBeforeStart(job)
				}
			}
			return
		}
		approved, aerr := safeApprove(e.mode.approval, *info, approvalArgs)
		release()
		if !e.endApproval(job, aerr) {
			return
		}
		if aerr != nil {
			e.hardExit(aerr, "approval callback panicked")
			return
		}
		if !approved {
			e.rejectJob(job, &Failure{Kind: FailureDenied, Message: fmt.Sprintf("tool %q execution rejected by user", job.name)})
			return
		}
	}

	// Linearization point: the short lock decides whether this approved
	// call may start. Cancel winning the lock forbids the
	// start; a cancel arriving after started is an in-flight cancellation
	// that cannot revoke admitted work.
	e.mu.Lock()
	if e.stopReq || e.ctx.Err() != nil {
		e.pendingCalls--
		e.hostOutstanding--
		e.mu.Unlock()
		e.mode.emit(CallEvent{ExecID: e.id, Generation: e.gen.version, CallID: job.callID, Tool: job.name, State: CallCancelledBeforeStart})
		return
	}
	e.mu.Unlock()
	e.mode.emit(CallEvent{ExecID: e.id, Generation: e.gen.version, CallID: job.callID, Tool: job.name, State: CallStarted})

	result, exErr := safeExecute(t, e.ctx, job.args)
	if exErr != nil {
		e.hardExit(exErr, fmt.Sprintf("tool %q failed", job.name))
		return
	}
	e.deliverResult(job, result)
}

// Taking the slot is not permission to prompt. Under the same lock as
// auto-denial, revoke the queued timer and transfer its deadline to the
// uncommitted callback. A separate commit decides whether it may run.
func (e *execution) admitApprovalCallback(id uint64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, abandoned := e.abandonedCalls[id]
	if abandoned || e.stopReq || e.terminalPublished || e.ctx.Err() != nil {
		return false
	}
	if entry, ok := e.countdowns[id]; ok {
		delete(e.countdowns, id)
		e.callbackCountdowns[id] = entry
		e.rearmCountdownLocked()
	}
	return true
}

// commitApprovalCallback is the invocation linearization point. A tick
// winning before commit only marks expiry; the worker then denies without
// invoking. A tick winning after commit can abandon the in-flight callback.
func (e *execution) commitApprovalCallback(id uint64) (committed bool, denialNote string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopReq || e.terminalPublished || e.ctx.Err() != nil {
		return false, ""
	}
	entry, ok := e.callbackCountdowns[id]
	if !ok {
		return false, ""
	}
	if entry.callback == approvalDeadlinePassed {
		return false, e.autoDenialNote(entry, e.mode.runtime.Clock.Now())
	}
	entry.callback = approvalCommitted
	e.callbackCountdowns[id] = entry
	return true, ""
}

func (e *execution) beginApproval(job hostJob) {
	e.mu.Lock()
	now := e.mode.runtime.Clock.Now()
	e.mode.emit(CallEvent{ExecID: e.id, Generation: e.gen.version, CallID: job.callID, Tool: job.name, State: CallApproving})
	opened := e.wallBeginApprovedLocked(now)
	registered := !e.stopReq && !e.terminalPublished
	if registered {
		e.countdowns[job.callID] = approvalCountdown{name: job.name, deadline: now.Add(e.approvalWaitTimeout)}
		e.rearmCountdownLocked()
	}
	e.mu.Unlock()
	if opened {
		e.mode.reach("wall_window_opened", e.id)
	}
	if registered {
		e.mode.reach("approval_countdown_created", e.id)
	}
}

// endApproval arbitrates worker settlement against the countdown driver.
// A late worker owns only its host slot: the driver already settled delivery
// and the approval window.
func (e *execution) endApproval(job hostJob, callbackErr error) bool {
	e.mu.Lock()
	if _, ok := e.countdowns[job.callID]; ok {
		delete(e.countdowns, job.callID)
		e.rearmCountdownLocked()
	} else if _, ok := e.callbackCountdowns[job.callID]; ok {
		delete(e.callbackCountdowns, job.callID)
		e.rearmCountdownLocked()
	}
	if _, abandoned := e.abandonedCalls[job.callID]; abandoned {
		delete(e.abandonedCalls, job.callID)
		e.hostOutstanding--
		e.mu.Unlock()
		note := "approval worker returned after auto-denial; diagnostics only"
		if callbackErr != nil {
			note = "approval callback panicked after auto-denial; diagnostics only"
		}
		e.mode.emit(CallEvent{ExecID: e.id, Generation: e.gen.version, CallID: job.callID, Tool: job.name, State: CallLateFinished, Note: note})
		return false
	}
	closed, rearmed := e.wallEndApprovedLocked(e.mode.runtime.Clock.Now())
	e.mu.Unlock()
	e.reachWallEnd(closed, rearmed)
	return true
}

func (e *execution) rearmCountdownLocked() {
	if e.countdownTimer != nil {
		e.countdownTimer.Stop()
		e.countdownTimer = nil
	}
	var earliest time.Time
	for _, entries := range []map[uint64]approvalCountdown{e.countdowns, e.callbackCountdowns} {
		for _, entry := range entries {
			if entry.callback == approvalDeadlinePassed {
				continue // the worker owns settlement; do not rearm an expired timer
			}
			if earliest.IsZero() || entry.deadline.Before(earliest) {
				earliest = entry.deadline
			}
		}
	}
	if !earliest.IsZero() {
		e.countdownTimer = e.mode.runtime.Clock.NewTimer(earliest.Sub(e.mode.runtime.Clock.Now()))
	}
	close(e.countdownChanged)
	e.countdownChanged = make(chan struct{})
}

func (e *execution) countdownDriver() {
	defer e.mode.reach("countdown_driver_exited", e.id)
	for {
		e.mu.Lock()
		timer, changed := e.countdownTimer, e.countdownChanged
		e.mu.Unlock()
		var tick <-chan time.Time
		if timer != nil {
			tick = timer.C()
		}
		select {
		case <-tick:
			e.mode.reach("approval_countdown_fired", e.id)
			e.settleCountdowns(timer)
		case <-changed:
		case <-e.wallQuit:
			return
		}
	}
}

func (e *execution) settleCountdowns(timer hostTimer) {
	e.mu.Lock()
	if e.countdownTimer != timer {
		e.mu.Unlock()
		return
	}
	now := e.mode.runtime.Clock.Now()
	var closed, rearmed bool
	var denied []CallEvent
	for _, phase := range []struct {
		entries  map[uint64]approvalCountdown
		callback bool
	}{{e.countdowns, false}, {e.callbackCountdowns, true}} {
		entries := phase.entries
		for id, entry := range entries {
			if now.Before(entry.deadline) {
				continue
			}
			if e.stopReq || e.terminalPublished {
				delete(entries, id)
				continue
			}
			if phase.callback && entry.callback != approvalCommitted {
				entry.callback = approvalDeadlinePassed
				entries[id] = entry
				continue
			}
			delete(entries, id)
			e.abandonedCalls[id] = struct{}{}
			if c, r := e.wallEndApprovedLocked(now); c {
				closed, rearmed = c, r
			}
			denied = append(denied, CallEvent{
				ExecID: e.id, Generation: e.gen.version, CallID: id, Tool: entry.name,
				State: CallDenied, Note: e.autoDenialNote(entry, now),
			})
		}
	}
	e.rearmCountdownLocked()
	e.mu.Unlock()
	e.reachWallEnd(closed, rearmed)

	// Delivery takes mu itself. The registry and abandonment flag above
	// already prevent a worker from settling this call again.
	for _, event := range denied {
		e.deliverAutoDenial(event)
	}
}

func (e *execution) autoDenialNote(entry approvalCountdown, now time.Time) string {
	waited := now.Sub(entry.deadline.Add(-e.approvalWaitTimeout))
	return "auto-denied (" + approvalWaitNote(waited) + ")"
}

func (e *execution) deliverAutoDenial(event CallEvent) {
	e.dropOrInbox(completion{callID: event.CallID, failure: &Failure{
		Kind: FailureDenied, Message: fmt.Sprintf("tool %q approval %s", event.Tool, event.Note),
	}})
	e.mode.emit(event)
}

// rejectJob delivers a recoverable rejection to the script and closes the
// job's host slot. The completion stays pending until its owner-side
// reservation: a rejection the script can catch is still a
// delivery.
func (e *execution) rejectJob(job hostJob, failure *Failure) {
	e.mu.Lock()
	e.hostOutstanding--
	e.mu.Unlock()
	e.dropOrInbox(completion{callID: job.callID, failure: failure})
	e.mode.emit(CallEvent{ExecID: e.id, Generation: e.gen.version, CallID: job.callID, Tool: job.name, State: stateFor(failure.Kind)})
	if failure.Kind == FailureCatalogStale {
		e.mode.notifyAutoRefresh()
	}
}

func (e *execution) cancelBeforeStart(job hostJob) {
	e.mu.Lock()
	e.pendingCalls--
	e.hostOutstanding--
	e.mu.Unlock()
	e.mode.emit(CallEvent{ExecID: e.id, Generation: e.gen.version, CallID: job.callID, Tool: job.name, State: CallCancelledBeforeStart})
}

// hardExit settles a worker's call without a script reply. It selects the
// terminal cause under the same lock and is diagnostics-only after a prior cause.
func (e *execution) hardExit(err error, message string) {
	e.mu.Lock()
	e.hostOutstanding--
	e.pendingCalls--
	first := e.raiseHardLocked(err, message)
	e.mu.Unlock()
	if !first {
		e.observeLateMsg(message + " (after cause; diagnostics only)")
	}
}

// raiseHard registers a hard fault without touching host-slot accounting
// (owner-side faults have no host slot). Cause registration, the pending
// flag and the stop transition happen under one short lock so no
// submission can be admitted between a registered fault and the closed
// gates; the single buffered hand-off is part of that same transition.
// The cause is registered only if none was; the fault is buffered for the
// supervisor and the run is stopped either way.
func (e *execution) raiseHard(err error, message string) {
	e.mu.Lock()
	first := e.raiseHardLocked(err, message)
	e.mu.Unlock()
	if !first {
		e.observeLateMsg(message + " (after cause; diagnostics only)")
	}
}

func (e *execution) raiseHardLocked(err error, message string) bool {
	first := e.registerCauseLocked(FailureInternal, message)
	if first {
		e.hardPending.Store(true)
		e.hardErrCh <- hardFault{err: err, message: message}
		e.stopLocked()
	}
	return first
}

// deliverResult bounds and converts one ToolResult, mints image tokens and
// hands the completion to the inbox. Cumulative budget overrun
// is terminal: nothing is delivered and the run stops.
func (e *execution) deliverResult(job hostJob, res *tool.ToolResult) {
	payload := resultPayloadBytes(res)
	e.mu.Lock()
	if payload > e.limits.HostResultBytes {
		e.hostOutstanding--
		e.mu.Unlock()
		e.rejectJobAfterSlot(job, &Failure{Kind: FailureBridgeLimit, Message: fmt.Sprintf("tool %q result is %d bytes, over the %d-byte single-result limit", job.name, payload, e.limits.HostResultBytes)})
		return
	}
	if e.hostDataBytes+payload > e.limits.HostDataBytes {
		e.registerCauseLocked(FailureBridgeLimit, fmt.Sprintf("cumulative bridged payload over %d bytes", e.limits.HostDataBytes))
		e.hostOutstanding--
		e.pendingCalls-- // terminal: this call is never delivered
		e.stopLocked()
		e.mu.Unlock()
		e.mode.emit(CallEvent{ExecID: e.id, Generation: e.gen.version, CallID: job.callID, Tool: job.name, State: CallFinished})
		return
	}
	e.hostDataBytes += payload
	if e.imagesAccepted+len(res.Images) > e.limits.MaxImages {
		e.hostOutstanding--
		e.mu.Unlock()
		e.rejectJobAfterSlot(job, &Failure{Kind: FailureBridgeLimit, Message: fmt.Sprintf("tool %q would push the execution over the %d-image cap (%d already accepted + %d new); the result cannot be converted", job.name, e.limits.MaxImages, e.imagesAccepted, len(res.Images))})
		return
	}
	refs, err := e.mintImages(res.Images)
	if err != nil {
		e.hostOutstanding--
		e.mu.Unlock()
		e.rejectJobAfterSlot(job, &Failure{Kind: FailureBridgeLimit, Message: err.Error()})
		return
	}
	e.hostOutstanding--
	e.mu.Unlock()

	tv, terr := newToolValue(res, refs)
	if terr != nil {
		// Quota is consumed only after the result validates: an invalid Data
		// must not permanently burn image/payload budget.
		if f, ok := terr.(*Failure); ok {
			e.rejectJobAfterSlot(job, f)
			return
		}
		e.rejectJobAfterSlot(job, &Failure{Kind: FailureInternal, Message: terr.Error()})
		return
	}
	e.mu.Lock()
	e.imagesAccepted += len(res.Images)
	e.mu.Unlock()
	encoded, merr := json.Marshal(tv)
	if merr != nil {
		e.rejectJobAfterSlot(job, &Failure{Kind: FailureInternal, Message: "encode tool value"})
		return
	}
	comp := completion{callID: job.callID}
	if res.IsError() {
		// An errored tool result rejects the script-side promise
		// with {kind, message, result} so catch can branch on it. The
		// encoded ToolValue travels once, in the failure; a resolver reads
		// Value only on the success branch, so filling both would double
		// the per-reply memory for nothing.
		comp.failure = &Failure{
			Kind:    FailureToolError,
			Message: truncateMessage(res.Content),
			Value:   encoded,
		}
	} else {
		comp.value = encoded
	}
	e.dropOrInbox(comp)
	e.mu.Lock()
	late := e.terminalPublished || e.stopReq
	e.mu.Unlock()
	if late {
		e.mode.emit(CallEvent{ExecID: e.id, Generation: e.gen.version, CallID: job.callID, Tool: job.name, State: CallLateFinished, Duration: e.mode.runtime.Clock.Now().Sub(job.acceptedAt)})
	} else {
		e.mode.emit(CallEvent{ExecID: e.id, Generation: e.gen.version, CallID: job.callID, Tool: job.name, State: CallFinished})
	}
}

// rejectJobAfterSlot enqueues a rejection for a path that already
// decremented hostOutstanding inside its locked section.
func (e *execution) rejectJobAfterSlot(job hostJob, failure *Failure) {
	e.dropOrInbox(completion{callID: job.callID, failure: failure})
	e.mode.emit(CallEvent{ExecID: e.id, Generation: e.gen.version, CallID: job.callID, Tool: job.name, State: stateFor(failure.Kind)})
}

// dropOrInbox hands a completion to the inbox without ever blocking a
// worker. After the delivery gate closed there is no owner left to reserve
// the data, so it is dropped and its pending slot settled right here:
// every accepted call is settled exactly once, at reservation or drop.
func (e *execution) dropOrInbox(comp completion) {
	e.mu.Lock()
	if !e.deliveryOpen || e.stopReq {
		e.pendingCalls--
		e.mu.Unlock()
		return
	}
	select {
	case e.inbox <- comp:
		e.mu.Unlock()
	default:
		e.pendingCalls--
		e.mu.Unlock()
		e.observeLateMsg(fmt.Sprintf("completion %d dropped: inbox full", comp.callID))
	}
}

// mintImages copies image payloads under the images lock and returns opaque
// refs for this execution only.
func (e *execution) mintImages(imgs []tool.Image) ([]ImageRef, error) {
	e.imagesMu.Lock()
	defer e.imagesMu.Unlock()
	refs := make([]ImageRef, 0, len(imgs))
	for i, img := range imgs {
		e.imageSeq++
		token := fmt.Sprintf("%s-img-%d", e.id, e.imageSeq)
		e.images[token] = tool.Image{
			URL:      img.URL,
			MIMEType: img.MIMEType,
			Data:     append([]byte(nil), img.Data...),
		}
		refs = append(refs, ImageRef{Token: token})
		_ = i
	}
	return refs, nil
}

// lookupImage resolves one ref inside this execution; cross-execution or
// forged tokens fail here.
func (e *execution) lookupImage(token string) (tool.Image, bool) {
	e.imagesMu.Lock()
	defer e.imagesMu.Unlock()
	img, ok := e.images[token]
	return img, ok
}

// Reserve runs on the VM owner goroutine: it blocks for one
// completion and, under the shared short lock, either reserves a delivery
// (incrementing DeliveriesInFlight and removing the call from PendingCalls)
// or drops the data because the gate already closed. A reserved completion
// must enter its one resolver call even if the gate closes afterwards.
func (h hostAdapter) Reserve() (CallReply, bool) {
	e := h.e
	for {
		var comp completion
		select {
		case comp = <-e.inbox:
		case <-e.stopCh:
			e.mu.Lock()
			open := e.deliveryOpen
			e.mu.Unlock()
			if !open {
				return CallReply{}, false
			}
			continue
		}
		e.mu.Lock()
		if !e.deliveryOpen {
			e.pendingCalls--
			e.mu.Unlock()
			continue
		}
		e.deliveriesInFlight++
		e.pendingCalls--
		reply := CallReply{CallID: comp.callID, Value: comp.value, Failure: comp.failure}
		e.mu.Unlock()
		return reply, true
	}
}

// FinishDelivery reports that the one resolver entry for callID returned or
// aborted; a delivery finishing after stop is metadata only.
func (h hostAdapter) FinishDelivery(callID uint64) {
	h.e.finishDelivery(callID)
}

// finishDelivery decrements the in-flight counter after the resolver entry
// returned or aborted; a delivery finishing after stop is metadata only.
func (e *execution) finishDelivery(callID uint64) {
	e.mu.Lock()
	e.deliveriesInFlight--
	late := e.terminalPublished || e.stopReq
	e.mu.Unlock()
	if late {
		e.mode.emit(CallEvent{ExecID: e.id, Generation: e.gen.version, CallID: callID, State: CallLateDeliveryFinished})
	}
}

// registerCauseLocked selects the terminal cause exactly once; the
// first registration in this short lock wins. Caller holds e.mu.
func (e *execution) registerCauseLocked(kind FailureKind, msg string) bool {
	if e.causeSet || e.terminalPublished {
		return false
	}
	e.causeSet = true
	e.cause = kind
	e.causeMsg = msg
	return true
}

// requestStop performs the one-way stop transition inside the shared short
// critical section: close admission, cancel the run context, close the
// delivery gate, and fire the registered non-blocking interrupt. It never
// waits for user code. Re-registration of a cause after the first is
// diagnostics-only.
func (e *execution) requestStop(kind FailureKind, msg string) {
	e.mu.Lock()
	first := e.registerCauseLocked(kind, msg)
	if first {
		e.stopLocked()
	}
	e.mu.Unlock()
	if !first {
		e.observeLateMsg(fmt.Sprintf("cause %q (%s) registered after selected cause; diagnostics only", kind, msg))
	}
}

// stopLocked performs the stop transitions; caller holds e.mu. Idempotent:
// once stopped, later terminal causes and completion paths must not re-close
// stopCh. Emitting under the lock is safe: the observer queue never
// blocks.
func (e *execution) stopLocked() {
	if e.stopReq {
		return
	}
	e.admOpen = false
	e.stopReq = true
	e.replaceWallTimerLocked(nil)
	e.cancel()
	e.deliveryOpen = false
	e.discardInboxLocked()
	close(e.stopCh)
	if e.record != nil {
		e.stoppedAt = e.mode.runtime.Clock.Now()
		e.record.changedLocked()
	}
	if e.interruptFn != nil {
		e.interruptFn()
	}
	e.mode.emit(CallEvent{ExecID: e.id, Generation: e.gen.version, State: CallStopping})
}

// Only queued completions are discarded here. If Reserve already took an
// item from the channel, it owns that item's accounting, even after stop.
func (e *execution) discardInboxLocked() {
	for {
		select {
		case <-e.inbox:
			e.pendingCalls--
		default:
			return
		}
	}
}

// observeLateMsg records a post-response or post-cause fact as execution-
// level metadata with the bounded diagnostic text.
func (e *execution) observeLateMsg(message string) {
	e.mode.emit(CallEvent{ExecID: e.id, Generation: e.gen.version, State: CallLateFinished, Note: truncateMessage(message)})
}

// acquireApproval serializes nested approvals on one slot per CodeMode.
// A cancelled run ctx releases the waiter; a job already inside the
// callback keeps it.
func (m *CodeMode) acquireApproval(ctx context.Context) (release func(), ok bool) {
	select {
	case m.approvalSlot <- struct{}{}:
		return func() { <-m.approvalSlot }, true
	case <-ctx.Done():
		return nil, false
	}
}

func stateFor(kind FailureKind) CallState {
	switch kind {
	case FailureNotFound:
		return CallNotFound
	case FailureDenied:
		return CallDenied
	case FailureCatalogStale:
		return CallCatalogStale
	}
	return CallFinished
}

// snapshots used by CodeMode.Snapshot; each reads under e.mu.
func (e *execution) hostOutstandingSnapshot() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.hostOutstanding
}

func (e *execution) deliveriesSnapshot() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.deliveriesInFlight
}

func (e *execution) vmNotExitedSnapshot() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.vmExited {
		return 0
	}
	return 1
}

// executionControl implements Control on top of the execution record.
type executionControl struct{ e *execution }

func (c *executionControl) RegisterInterrupt(fn func()) {
	e := c.e
	e.mu.Lock()
	if e.stopReq {
		e.mu.Unlock()
		fn()
		return
	}
	e.interruptFn = fn
	e.mu.Unlock()
}

func (c *executionControl) StopRequested() bool {
	c.e.mu.Lock()
	defer c.e.mu.Unlock()
	return c.e.stopReq
}

// ExecutorFailed routes a backend-detected infrastructure fault into the
// supervisor the moment it is found. It accepts only non-nil errors and
// never reaps anything: stopping and cause selection are raiseHard's job,
// delivery settlement stays with the proxy owner.
func (c *executionControl) ExecutorFailed(err error) {
	if err == nil {
		return
	}
	c.e.raiseHard(err, truncateMessage("executor infrastructure fault: "+err.Error()))
}

// ScriptSettled closes further submissions unconditionally (after the
// top-level continuation, terminal-value encoding can still run script
// getters, and they must not admit new side effects); admitted calls
// that were never awaited select the unawaited_calls cause and stop the run.
func (c *executionControl) ScriptSettled() {
	e := c.e
	e.mu.Lock()
	if e.settled {
		e.mu.Unlock()
		return
	}
	e.settled = true
	e.admOpen = false
	if e.record != nil {
		e.record.changedLocked()
	}
	if e.pendingCalls > 0 {
		e.registerCauseLocked(FailureUnawaited, fmt.Sprintf("script settled with %d admitted calls never awaited", e.pendingCalls))
		e.stopLocked()
	}
	e.mu.Unlock()
}

func (c *executionControl) PrintString(s string) (written int, exhausted bool) {
	e := c.e
	e.stdoutMu.Lock()
	defer e.stdoutMu.Unlock()
	if e.stdoutFull {
		return 0, true
	}
	remaining := e.limits.StdoutBytes - len(e.stdoutBuf)
	if remaining <= 0 {
		e.stdoutFull = true
		return 0, true
	}
	chunk := s
	if len(chunk) > remaining {
		chunk = cutAtRuneBoundary(chunk, remaining)
	}
	e.stdoutBuf = append(e.stdoutBuf, chunk...)
	written = len(chunk)
	// Foreground historically leaves any bytes a clipped rune could not
	// fill available to a later write (including console.log's newline).
	if len(e.stdoutBuf) >= e.limits.StdoutBytes || (e.record != nil && len(chunk) < len(s)) {
		e.stdoutFull = true
		exhausted = true
	}
	return written, exhausted
}

func cutAtRuneBoundary(s string, max int) string {
	if max >= len(s) {
		return s
	}
	cut := max
	for cut > 0 && !isRuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func isRuneStart(b byte) bool {
	return b&0xC0 != 0x80
}

func copyRaw(raw json.RawMessage) json.RawMessage {
	return append(json.RawMessage(nil), raw...)
}

// resultPayloadBytes measures one ToolResult the way the bridge budgets it:
// Content + Data bytes plus per-image payload, URL and MIME bytes and a
// fixed 128-byte per-image accounting overhead.
func resultPayloadBytes(res *tool.ToolResult) int {
	// Status is encoded verbatim into the script-visible ToolValue, so a
	// non-standard status string counts against the result budget like
	// any other field.
	n := len(res.Content) + len(res.Data) + len(res.Status)
	for _, img := range res.Images {
		n += len(img.Data) + len(img.URL) + len(img.MIMEType) + 128
	}
	return n
}

func safeInfo(t tool.Tool) (info *tool.ToolInfo, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("tool info panicked: %v", recovered)
		}
	}()
	i := t.Info()
	return &i, nil
}

func safeApprove(fn ApprovalFunc, info tool.ToolInfo, args json.RawMessage) (approved bool, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("approval callback panicked: %v", recovered)
		}
	}()
	return fn(info, args), nil
}

func safeExecute(t tool.Tool, ctx context.Context, args json.RawMessage) (result *tool.ToolResult, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			result = tool.NewErrorResult("tool panicked: %v", recovered)
			err = nil
		}
	}()
	res, exErr := t.Execute(ctx, args)
	if exErr != nil {
		return nil, exErr
	}
	if res == nil {
		return tool.NewErrorResult("tool returned nil result"), nil
	}
	return res, nil
}

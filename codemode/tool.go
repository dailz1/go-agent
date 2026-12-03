package codemode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/dailz1/go-agent/tool"
)

// runCodeTool is the single model-facing tool bound to one immutable
// generation. It never reads the CodeMode's current pointer at
// execution time; Refresh swaps whole wrappers, so an in-flight g1 wrapper
// keeps running with g1's catalog, allow-set and declarations.
type runCodeTool struct {
	mode *CodeMode
	gen  *generation
}

func (t *runCodeTool) Info() tool.ToolInfo {
	return tool.ToolInfo{
		Name:             t.mode.name,
		Description:      t.gen.description,
		Parameters:       outerParameters(),
		RequiresApproval: t.mode.outerApprovalRequired,
	}
}

// outerParameters is fixed for every generation: exactly code and
// catalog_version, no additional properties. Limits are not exposed to
// the model.
func outerParameters() tool.ParameterSchema {
	ps := tool.NewParameterSchema()
	ps.Properties["code"] = tool.Property{
		Type:        "string",
		Description: "Script source in the documented entry syntax.",
	}
	ps.Properties["catalog_version"] = tool.Property{
		Type:        "string",
		Description: "Copy the catalog version string from this tool's description.",
	}
	ps.Required = []string{"code", "catalog_version"}
	noExtra := false
	ps.AdditionalProperties = &noExtra
	return ps
}

type outerArgs struct {
	Code           string `json:"code"`
	CatalogVersion string `json:"catalog_version"`
}

func (t *runCodeTool) Execute(ctx context.Context, args json.RawMessage) (*tool.ToolResult, error) {
	if ctx.Value(nestedExecKey{}) != nil {
		// Recursion guard: a call that carries a codemode execution marker
		// is already running inside a script; alias wrappers forwarding ctx
		// cannot re-enter.
		return tool.NewErrorResult("recursive codemode call is rejected"), nil
	}
	var in outerArgs
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return tool.NewErrorResult("run_code arguments must be exactly {code, catalog_version}: %v", err), nil
	}
	if dec.More() {
		// Trailing JSON values or garbage after the object must be rejected,
		// not silently ignored. A second Decode is the reliable probe: a
		// well-formed stream ends with io.EOF, and Decoder.More can report
		// false for an invalid trailing token.
		var extra json.RawMessage
		if err := dec.Decode(&extra); err == nil {
			return tool.NewErrorResult("run_code arguments must be exactly one {code, catalog_version} object"), nil
		}
	}
	if in.Code == "" {
		return tool.NewErrorResult("run_code requires a non-empty code argument"), nil
	}
	if len(in.Code) > t.mode.cfg.sourceBytes {
		return tool.NewErrorResult("script source is %d bytes, over the %d-byte limit", len(in.Code), t.mode.cfg.sourceBytes), nil
	}
	if in.CatalogVersion != t.gen.version {
		// Boundary: the rejection carries the wrapper's own version
		// only — never another generation's declarations.
		return tool.NewErrorResult(
			"catalog_version %q is not current for this description (%s); re-read the run_code description and resubmit with its catalog_version",
			in.CatalogVersion, t.gen.version), nil
	}
	m := t.mode
	if m.bg != nil {
		return t.admitBackground(ctx, in.Code)
	}
	// WallClock starts at admission and credits nested approval waits.
	m.admissionMu.Lock()
	m.liveMu.Lock()
	if m.closed.Load() {
		m.liveMu.Unlock()
		m.admissionMu.Unlock()
		return tool.NewErrorResult("run_code is closed"), nil
	}
	live := len(m.live)
	if live >= m.cfg.maxLiveRuns {
		m.liveMu.Unlock()
		m.admissionMu.Unlock()
		return tool.NewErrorResult("run_code is busy: %d executions are still live (MaxLiveRuns)", live), nil
	}
	e := m.newExecution(t, ctx, m.runtime.Clock.Now(), nil)
	m.live[e] = struct{}{}
	m.lifeWG.Add(1)
	m.liveMu.Unlock()
	m.admissionMu.Unlock()

	m.reach("wall_timer_created", e.id)
	e.start(t, in.Code)
	resp := e.supervise()
	return resp.result, resp.hardErr
}

// supervise drives one execution to its response under the three
// execution clocks and the first-registered-cause rule (the first cause
// registered wins); it then keeps supervising in the background until real
// cleanup completes. Execute returns as soon as the response is settled.
func (e *execution) supervise() execResponse {
	defer e.wallStop()
	ownerDone := e.ownerDone

	// Hard faults win whenever they are already buffered: the cause was
	// registered before the clock/cancel stop ran.
	select {
	case h := <-e.hardErrCh:
		return e.hardResponse(h)
	default:
	}

	select {
	case res := <-ownerDone:
		e.onRunReturned(res)
		e.drainWorkers()
	case <-e.ctx.Done():
		e.mu.Lock()
		if !e.stopReq && e.registerCauseLocked(FailureCancelled, "parent context cancelled") {
			e.stopLocked()
		}
		e.mu.Unlock()
		e.awaitBoundedDrain()
	case <-e.wallFire:
		e.awaitBoundedDrain()
	case h := <-e.hardErrCh:
		// Hard error before any terminal cause interrupts the Agent round;
		// stop everything, then propagate.
		return e.hardResponse(h)
	}

	// Freeze publication and check for a hard fault in the same section:
	// the drivers must not select a cause between assembly and publication.
	e.mu.Lock()
	if h, ok := e.takeHardFault(); ok {
		e.mu.Unlock()
		return e.hardResponse(h)
	}
	e.terminalPublished = true
	note := approvalWaitNote(e.approvalWaitLocked(e.mode.runtime.Clock.Now()))
	timedOut := e.cause == FailureTimeout
	e.mu.Unlock()

	// The response settles here; cleanup may still be draining and keeps
	// its ledger slot. The response_returned event is emitted before
	// the ledger slot can be released, so Close can never close the queue
	// under a pending emit.
	resp := e.assembleResponse()
	if timedOut {
		resp.result.Content += " (" + note + ")"
	}
	e.mode.emit(CallEvent{ExecID: e.id, Generation: e.gen.version, State: CallResponseReturned, Note: note})

	if !resp.cleanupIncomplete {
		// Finalize only after owner and workers have actually joined: the
		// counter snapshot alone does not prove the pool exited.
		go e.awaitRealExit(false)
	} else {
		go e.awaitRealExit(true)
	}
	return resp
}

// hardResponse turns a buffered hard fault into the outer Go error via the
// bounded-category wrapper, releases response bookkeeping, and
// keeps the ledger slot until real cleanup.
func (e *execution) hardResponse(h hardFault) execResponse {
	e.raiseHard(h.err, h.message)
	e.mu.Lock()
	e.terminalPublished = true
	note := approvalWaitNote(e.approvalWaitLocked(e.mode.runtime.Clock.Now()))
	e.mu.Unlock()
	e.mode.emit(CallEvent{ExecID: e.id, Generation: e.gen.version, State: CallResponseReturned, Note: note})
	go e.awaitRealExit(true)
	return execResponse{hardErr: &hardAgentError{category: h.message, cause: h.err}}
}

func approvalWaitNote(wait time.Duration) string {
	return fmt.Sprintf("approval_wait_ms=%d", wait.Milliseconds())
}

// wallBeginApprovedLocked opens a union window on the first approving call.
func (e *execution) wallBeginApprovedLocked(now time.Time) bool {
	e.wallApproving++
	if e.wallApproving != 1 || e.causeSet || e.terminalPublished {
		return false
	}
	if e.wallRemainingLocked(now) <= 0 {
		e.fireWallLocked()
		return false
	}
	e.replaceWallTimerLocked(nil)
	e.wallWindow = now
	return true
}

// wallEndApprovedLocked settles the call even after timers are frozen.
func (e *execution) wallEndApprovedLocked(now time.Time) (closed, rearmed bool) {
	e.wallApproving--
	if e.wallApproving != 0 || e.wallWindow.IsZero() {
		return false, false
	}
	e.wallCredit += now.Sub(e.wallWindow)
	e.wallWindow = time.Time{}
	if e.causeSet || e.terminalPublished {
		return true, false
	}
	remaining := e.wallRemainingLocked(now)
	if remaining <= 0 {
		e.fireWallLocked()
		return true, false
	}
	e.replaceWallTimerLocked(e.mode.runtime.Clock.NewTimer(remaining))
	return true, true
}

func (e *execution) reachWallEnd(closed, rearmed bool) {
	if closed {
		e.mode.reach("wall_window_closed", e.id)
	}
	if rearmed {
		e.mode.reach("wall_rearmed", e.id)
	}
}

func (e *execution) approvalWaitLocked(now time.Time) time.Duration {
	if !e.wallWindow.IsZero() {
		return e.wallCredit + now.Sub(e.wallWindow)
	}
	return e.wallCredit
}

func (e *execution) wallRemainingLocked(now time.Time) time.Duration {
	return max(0, e.limits.WallClock-(now.Sub(e.wallStarted)-e.approvalWaitLocked(now)))
}

func (e *execution) replaceWallTimerLocked(timer hostTimer) {
	e.wallGen++
	if old := e.wallTimer; old != nil && !old.Stop() {
		select {
		case <-old.C():
		default:
		}
	}
	e.wallTimer = timer
	close(e.wallChanged)
	e.wallChanged = make(chan struct{})
}

func (e *execution) fireWallLocked() {
	if e.registerCauseLocked(FailureTimeout, "wall clock deadline") {
		e.stopLocked()
		close(e.wallFire)
	}
}

func (e *execution) wallDriver() {
	defer e.mode.reach("wall_driver_exited", e.id)
	for {
		e.mu.Lock()
		gen, timer, changed := e.wallGen, e.wallTimer, e.wallChanged
		e.mu.Unlock()
		var tick <-chan time.Time
		if timer != nil {
			tick = timer.C()
		}
		select {
		case <-tick:
			e.mode.reach("wall_tick_seen", e.id)
			e.mu.Lock()
			current := e.wallGen == gen
			if current && !e.causeSet && !e.terminalPublished {
				e.fireWallLocked()
			}
			e.mu.Unlock()
			if current {
				return
			}
		case <-changed:
		case <-e.wallQuit:
			return
		}
	}
}

func (e *execution) wallStop() {
	e.mu.Lock()
	e.replaceWallTimerLocked(nil)
	if e.countdownTimer != nil {
		e.countdownTimer.Stop()
		e.countdownTimer = nil
	}
	clear(e.countdowns)
	clear(e.callbackCountdowns)
	close(e.wallQuit)
	e.mu.Unlock()
}

// takeHardFault drains a buffered fault without blocking.
func (e *execution) takeHardFault() (hardFault, bool) {
	select {
	case h := <-e.hardErrCh:
		e.hardPending.Store(false)
		return h, true
	default:
		return hardFault{}, false
	}
}

// onRunReturned folds a completed Executor.Run into the cause set: script
// and encoding failures are registrable causes competing in the same
// short lock with deadline/cancel/host faults.
func (e *execution) onRunReturned(res runResult) {
	e.mu.Lock()
	e.vmExited = true
	e.mu.Unlock()
	if res.err != nil {
		e.reportOwnerError(res.err)
		return
	}
	e.mu.Lock()
	e.outcome = &res.outcome
	e.mu.Unlock()
	f := res.outcome.Failure
	if f == nil {
		return
	}
	switch f.Kind {
	case FailureScript, FailureEncoding:
		e.requestStop(f.Kind, f.Message)
	default:
		// The owner holds no host slot either way; raiseHard registers the
		// fault without touching host accounting.
		e.raiseHard(nil, f.Message)
	}
}

func (e *execution) reportOwnerError(err error) {
	if err != nil {
		e.raiseHard(err, "executor infrastructure fault")
	}
}

// drainWorkers releases the worker pool after the owner already returned:
// by then the script settled, so no new submissions are possible and the job
// queue is empty (unawaited calls stopped the run before reaching here);
// workers exit through the drain gate instead of lingering until Close.
func (e *execution) drainWorkers() {
	e.drainOnce.Do(func() { close(e.drainCh) })
	hostTimer := e.mode.timer(e.limits.HostDrainTimeout, "host_drain_timer_created", e.id)
	defer hostTimer.Stop()
	drained := make(chan struct{})
	go func() {
		e.workersWG.Wait()
		e.drainAbandonedJobs()
		close(drained)
	}()
	select {
	case <-drained:
	case <-hostTimer.C():
		e.observeLateMsg("host drain wait exhausted")
	}
}

// awaitBoundedDrain runs the VM-exit wait and the host-drain wait in
// parallel, each with its own clock, so the response waits at most
// max(VMExitTimeout, HostDrainTimeout) after the stop, never their sum.
// Each wait's own expiry clears its pending flag; the overall bound
// returns early. It never claims a stopped VM or drained host that has not
// stopped.
func (e *execution) awaitBoundedDrain() {
	type vmSignal struct {
		res    runResult
		hasRes bool
	}
	vmDone := make(chan vmSignal, 1)
	go func() {
		vmTimer := e.mode.timer(e.limits.VMExitTimeout, "vm_drain_timer_created", e.id)
		defer vmTimer.Stop()
		sig := vmSignal{}
		select {
		case res := <-e.ownerDone:
			sig.res, sig.hasRes = res, true
		case <-vmTimer.C():
			e.observeLateMsg("vm exit wait exhausted")
		}
		vmDone <- sig
	}()
	hostDone := make(chan struct{})
	go func() {
		hostTimer := e.mode.timer(e.limits.HostDrainTimeout, "host_drain_timer_created", e.id)
		defer hostTimer.Stop()
		e.workersWG.Wait()
		e.drainAbandonedJobs()
		close(hostDone)
	}()
	bound := maxDuration(e.limits.VMExitTimeout, e.limits.HostDrainTimeout)
	boundTimer := e.mode.timer(bound, "drain_bound_timer_created", e.id)
	defer boundTimer.Stop()
	vmWaiting, hostWaiting := true, true
	var late runResult
	hasLate := false
	for vmWaiting || hostWaiting {
		select {
		case sig := <-vmDone:
			if sig.hasRes {
				late, hasLate = sig.res, true
			}
			vmWaiting = false // its own expiry or delivery clears the flag
		case <-hostDone:
			hostWaiting = false
		case <-boundTimer.C():
			e.observeLateMsg("bounded drain wait exhausted")
			return
		}
	}
	// A received result is folded in whenever it arrived, including the
	// empty outcome of an interrupted VM: the old content-based test
	// skipped onRunReturned for it and left vmExited unset until nothing
	// else set it.
	if hasLate {
		e.onRunReturned(late)
	}
}

// drainAbandonedJobs settles the pendingCalls of jobs still queued when the
// workers exited on stop: they are cancelled before start and never execute.
func (e *execution) drainAbandonedJobs() {
	for {
		select {
		case job := <-e.jobs:
			e.mu.Lock()
			e.pendingCalls--
			e.mu.Unlock()
			e.mode.emit(CallEvent{ExecID: e.id, Generation: e.gen.version, CallID: job.callID, Tool: job.name, State: CallCancelledBeforeStart})
		default:
			return
		}
	}
}

func maxDuration(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}

// awaitRealCleanup runs after a cleanup_incomplete response: it waits for
// the VM, reserved deliveries and host work to really exit, then reports
// cleanup_complete and releases the ledger slot. There is no deadline on
// this wait — Close waits with it.
func (e *execution) awaitRealCleanup() {
	e.awaitRealExit(true)
}

// awaitRealExit waits for the owner goroutine and the worker pool to
// actually join, marks cleanup complete, optionally reports the
// cleanup_complete event, and only then releases the ledger slot: the
// counter snapshot used for the response does not prove the pool exited.
func (e *execution) awaitRealExit(reportCleanup bool) {
	e.ownerWG.Wait()
	// The owner goroutine has joined: the VM exit is now a fact even when
	// no result was folded in earlier (bounded wait exhausted before the
	// owner returned).
	e.mu.Lock()
	e.vmExited = true
	e.mu.Unlock()
	e.workersWG.Wait()
	e.drainAbandonedJobs()
	e.cancel() // release ctx resources on every exit path, success included
	e.mu.Lock()
	e.cleanupComplete = true
	e.mu.Unlock()
	if reportCleanup {
		e.mode.emit(CallEvent{ExecID: e.id, Generation: e.gen.version, State: CallCleanupComplete})
	}
	e.finalizeLedger()
}

// finalizeLedger releases the live slot; late events after this point only
// hit the observer, never the returned ToolResult.
func (e *execution) finalizeLedger() {
	m := e.mode
	m.liveMu.Lock()
	delete(m.live, e)
	m.liveMu.Unlock()
	m.lifeWG.Done()
}

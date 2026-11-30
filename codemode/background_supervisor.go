package codemode

import "time"

// superviseBackground consumes execution signals and publishes the terminal
// record. Operations snapshot and commit their own observations, while the
// independent join path releases live capacity at real exit.
func (e *execution) superviseBackground() {
	m := e.mode
	defer m.bg.supervisors.Done()
	defer m.reach("before_supervisor_exit", e.id)
	defer e.wall.Stop()
	defer func() {
		e.unregisterListener(e.stopCaller)
		e.unregisterListener(e.stopLifetime)
		e.listeners.Wait()
	}()

	ownerJoined, workersJoined := e.startBackgroundJoin()
	owner, workers := (<-chan struct{})(ownerJoined), (<-chan struct{})(workersJoined)
	run, stop, wall := e.ownerDone, (<-chan struct{})(e.stopCh), e.wall.C()
	defer func() {
		if run != nil {
			// Terminal publication is bounded; supervision still owns the
			// final owner result. Report only faults here, never a new outcome.
			e.reportOwnerError((<-run).err)
		}
	}()
	var vmDrain, hostDrain, bound hostTimer
	defer func() {
		for _, t := range []hostTimer{vmDrain, hostDrain, bound} {
			if t != nil {
				t.Stop()
			}
		}
	}()
	var vmTick, hostTick, boundTick <-chan time.Time
	var stopped bool
	for {
		if (run == nil || (stopped && owner == nil)) && workers == nil && (owner == nil || !stopped) {
			e.publishBackground(nil)
			return
		}
		select {
		case res := <-run:
			run = nil
			e.onRunReturned(res)
			e.drainOnce.Do(func() { close(e.drainCh) })
		case <-owner:
			owner = nil
		case <-workers:
			workers = nil
		case <-wall:
			wall = nil
			e.requestStop(FailureTimeout, "wall clock deadline")
		case <-stop:
			stop = nil
			stopped = true
			e.mu.Lock()
			at := e.stoppedAt
			e.mu.Unlock()
			if owner != nil {
				vmDrain = m.timer(at.Add(e.limits.VMExitTimeout).Sub(m.runtime.Clock.Now()), "vm_drain_timer_created", e.id)
				vmTick = vmDrain.C()
			}
			if workers != nil {
				hostDrain = m.timer(at.Add(e.limits.HostDrainTimeout).Sub(m.runtime.Clock.Now()), "host_drain_timer_created", e.id)
				hostTick = hostDrain.C()
			}
			bound = m.timer(at.Add(maxDuration(e.limits.VMExitTimeout, e.limits.HostDrainTimeout)).Sub(m.runtime.Clock.Now()), "drain_bound_timer_created", e.id)
			boundTick = bound.C()
		case <-vmTick:
			vmTick = nil
			e.observeLateMsg("vm exit wait exhausted")
			// This timer ends the bounded VM observation, not ownership.
			owner = nil
		case <-hostTick:
			hostTick = nil
			e.observeLateMsg("host drain wait exhausted")
			workers = nil
		case <-boundTick:
			e.observeLateMsg("bounded drain wait exhausted")
			e.publishBackground(nil)
			return
		case h := <-e.hardErrCh:
			e.publishBackground(&h)
			return
		}
	}
}

func (e *execution) unregisterListener(stop func() bool) {
	if stop != nil && stop() {
		e.listeners.Done()
	}
}

func (e *execution) startBackgroundJoin() (ownerJoined, workersJoined chan struct{}) {
	m, r := e.mode, e.record
	ownerJoined, workersJoined = make(chan struct{}), make(chan struct{})
	go func() {
		e.ownerWG.Wait()
		e.mu.Lock()
		e.vmExited = true
		e.mu.Unlock()
		m.reach("owner_joined", e.id)
		close(ownerJoined)
	}()
	go func() {
		e.workersWG.Wait()
		e.drainAbandonedJobs()
		m.reach("workers_joined", e.id)
		close(workersJoined)
	}()
	go func() {
		<-ownerJoined
		<-workersJoined
		e.cancel()
		m.reach("before_live_release", e.id)
		m.liveMu.Lock()
		e.mu.Lock()
		e.cleanupComplete = true
		r.realExit = true
		if r.published {
			r.execution = nil
		}
		delete(m.live, e)
		removed := m.reclaimLocked(r)
		e.mu.Unlock()
		m.liveMu.Unlock()
		m.expiryChanged()
		m.emit(CallEvent{ExecID: e.id, Generation: r.generation, State: CallCleanupComplete})
		if removed {
			m.reach("record_released", e.id)
		}
		m.reach("after_live_release", e.id)
		m.reach("live_done", e.id)
		m.lifeWG.Done()
	}()
	return ownerJoined, workersJoined
}

func (e *execution) publishBackground(h *hardFault) {
	m, r := e.mode, e.record
	m.reach("before_terminal_publish", e.id)
	for {
		e.mu.Lock()
		if !m.runtime.Clock.Now().Before(r.started.Add(e.limits.WallClock)) &&
			e.registerCauseLocked(FailureTimeout, "wall clock deadline") {
			e.stopLocked()
		}
		version, cursor := r.version, r.cursor
		failure := e.failureLocked()
		outcome := e.outcome
		e.mu.Unlock()

		payload, encodeFailure := e.freezePayload(outcome, failure, cursor)

		e.mu.Lock()
		if version != r.version || cursor != r.cursor ||
			(!e.causeSet && !m.runtime.Clock.Now().Before(r.started.Add(e.limits.WallClock))) {
			e.mu.Unlock()
			continue
		}
		if encodeFailure != nil && e.registerCauseLocked(FailureEncoding, encodeFailure.Message) {
			failure = encodeFailure
		}
		if e.cause == FailureInternal {
			if h == nil {
				// The first-cause transition sends the buffered fault while
				// holding this same lock, before opening the stop signal.
				fault := <-e.hardErrCh
				h = &fault
			}
			r.hard = &hardAgentError{category: failure.Message, cause: h.err}
		}
		e.terminalPublished = true
		r.published, r.terminal, r.cause = true, payload, failure
		r.expires = m.runtime.Clock.Now().Add(m.bg.retention)
		if r.realExit {
			r.execution = nil
		}
		r.changedLocked()
		note := "completed"
		if failure != nil {
			note = failure.Kind
		}
		m.emit(CallEvent{ExecID: e.id, Generation: r.generation, State: CallTerminalRecorded, Note: note})
		e.mu.Unlock()
		m.expiryChanged()
		m.reach("terminal_published", e.id)
		return
	}
}

// failureLocked snapshots the first cause. The size bound is applied when
// projecting it, independently of its source (script, host, or executor).
func (e *execution) failureLocked() *runFailure {
	if !e.causeSet {
		return nil
	}
	return &runFailure{Kind: string(e.cause), Message: boundJSONMessage(e.causeMsg)}
}

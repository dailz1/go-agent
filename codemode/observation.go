package codemode

import (
	"context"
	"time"

	"github.com/dailz1/go-agent/tool"
)

type observationSnapshot struct {
	env     observationEnvelope
	stdout  []byte
	pinned  pinnedResult
	hard    error
	version uint64
	expired bool
	missing bool
}

func (m *CodeMode) observe(ctx context.Context, r *runRecord, pinned pinnedResult, deadline time.Time, first bool) (*tool.ToolResult, error) {
	defer func() {
		r.mu.Lock()
		r.observing = false
		r.mu.Unlock()
	}()
	m.reach("observation_registered", r.id)
	var timer hostTimer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	ctxDone := ctx.Done()
	due := false
	for {
		r.mu.Lock()
		callerCancelled := false
		if ctx.Err() != nil {
			if !first {
				r.mu.Unlock()
				return m.commitCancelledObservation(r)
			}
			// The first caller owns cancellation until the yield commit.
			// Do not return a stale running reply even if its AfterFunc
			// has not been scheduled yet.
			r.cancelFirstLocked()
			ctxDone = nil
			callerCancelled = true
		}
		now := m.runtime.Clock.Now()
		due = due || !now.Before(deadline)
		e := r.execution
		if !r.published && (callerCancelled || !due && !e.stopReq) {
			change := r.change
			r.mu.Unlock()
			var tick <-chan time.Time
			if !due && !callerCancelled {
				if timer == nil {
					timer = m.timer(deadline.Sub(m.runtime.Clock.Now()), "observation_timer_created", r.id)
					if !m.runtime.Clock.Now().Before(deadline) {
						due = true
						continue
					}
				}
				tick = timer.C()
			}
			select {
			case <-change:
			case <-ctxDone:
			case <-tick:
				due = true
			}
			continue
		}
		s := m.snapshotObservationLocked(r, now, pinned)
		pinned = s.pinned
		r.mu.Unlock()

		m.reach("before_observation_encode", r.id)
		result, to, note := m.encodeObservation(s)
		m.reach("before_observation_commit", r.id)
		m.liveMu.Lock()
		r.mu.Lock()
		if ctx.Err() != nil {
			if !first {
				r.mu.Unlock()
				m.liveMu.Unlock()
				return m.commitCancelledObservation(r)
			}
			r.cancelFirstLocked()
		}
		if s.version != r.version || first && ctx.Err() != nil && !r.published {
			r.mu.Unlock()
			m.liveMu.Unlock()
			continue
		}
		if s.hard != nil {
			r.hardDelivered = true
			r.hard = nil
		}
		transferred := first && note == "running"
		if transferred {
			e = r.execution
			r.transferred = true
			m.emit(CallEvent{ExecID: r.id, Generation: r.generation, State: CallBackgroundStarted, Duration: m.runtime.Clock.Now().Sub(r.started)})
		}
		advanced := result != nil && !s.expired && !s.missing
		if advanced {
			r.cursor = to
		}
		delivered := s.pinned.payload != nil && s.hard == nil
		if delivered {
			r.delivered = true
		}
		removed := delivered && m.reclaimLocked(r)
		m.emitObservationLocked(r, note, first, s.env.ApprovalWait)
		r.mu.Unlock()
		m.liveMu.Unlock()
		if transferred {
			e.unregisterListener(e.stopCaller)
			m.reach("ownership_transferred", r.id)
		}
		if advanced {
			m.reach("stdout_cursor_advanced", r.id)
		}
		if removed {
			m.expiryChanged()
			m.reach("record_released", r.id)
		}
		m.reach("observation_committed", r.id)
		return result, s.hard
	}
}

func (r *runRecord) cancelFirstLocked() {
	if e := r.execution; e != nil && !r.transferred &&
		e.registerCauseLocked(FailureCancelled, "parent context cancelled") {
		e.stopLocked()
	}
}

func (m *CodeMode) emitObservationLocked(r *runRecord, note string, first bool, approvalWaitMS int64) {
	if note != "" {
		m.emit(CallEvent{ExecID: r.id, Generation: r.generation, State: CallObservationReturned, Note: note})
	}
	if first {
		m.emit(CallEvent{ExecID: r.id, Generation: r.generation, State: CallResponseReturned,
			Note: approvalWaitNote(time.Duration(approvalWaitMS) * time.Millisecond)})
	}
}

func (m *CodeMode) commitCancelledObservation(r *runRecord) (*tool.ToolResult, error) {
	result := cancelledObservation(r.id)
	m.emit(CallEvent{ExecID: r.id, Generation: r.generation, State: CallObservationReturned, Note: "failed"})
	m.reach("observation_committed", r.id)
	return result, nil
}

func (m *CodeMode) snapshotObservationLocked(r *runRecord, now time.Time, pinned pinnedResult) observationSnapshot {
	elapsed := now.Sub(r.started)
	wait := r.approvalWait
	remaining := max(0, m.cfg.wallClock-(elapsed-wait))
	if !r.published {
		wait = r.execution.approvalWaitLocked(now)
		remaining = r.execution.wallRemainingLocked(now)
	}
	s := observationSnapshot{
		env: observationEnvelope{
			Status: "running", RunID: r.id, Generation: r.generation,
			Elapsed:      elapsed.Milliseconds(),
			ApprovalWait: wait.Milliseconds(),
			Remaining:    remaining.Milliseconds(),
			From:         r.cursor, To: r.cursor, Next: m.bg.wait.name,
		},
		version: r.version, pinned: pinned,
	}
	if !r.published {
		e := r.execution
		s.env.Stopping = e.stopReq
		s.env.Finishing = !e.stopReq && e.settled
		if e.stopReq {
			cleanup := r.cleanupLocked()
			s.env.Cleanup, s.env.Error = &cleanup, e.failureLocked()
		}
		s.stdout, s.env.Truncated = e.stdoutView()
		return s
	}
	cleanup := r.cleanupLocked()
	s.env.Cleanup, s.env.Error = &cleanup, r.cause
	if s.pinned.payload == nil {
		if r.terminal == nil || !now.Before(r.expires) {
			s.expired, s.missing = !r.realExit, r.realExit
			return s
		}
		s.pinned = pinnedResult{r.terminal, r.hard}
	}
	s.env.Next, s.env.Status = "", "completed"
	expires := max(0, r.expires.Sub(now).Milliseconds())
	s.env.ExpiresIn = &expires
	if r.cause != nil {
		s.env.Status = "failed"
	}
	if r.cause != nil && r.cause.Kind == string(FailureInternal) {
		if !r.hardDelivered {
			s.hard = s.pinned.hard
		} else {
			s.env.HardFault, s.env.HardErrorDelivered = true, true
		}
	}
	return s
}

func (m *CodeMode) encodeObservation(s observationSnapshot) (result *tool.ToolResult, to int, note string) {
	env := s.env
	if s.expired || s.missing {
		return unavailable(env.RunID, s.expired, env.Error, *env.Cleanup), env.From, "failed"
	}
	if s.hard != nil {
		return nil, env.From, "hard_error"
	}
	note = env.Status
	budget := m.cfg.outputBytes - backgroundMetadataReserve
	var images []tool.Image
	if p := s.pinned.payload; p != nil {
		env.Result, env.ResultOmitted, env.ImagesOmitted = p.value, p.resultOmitted, p.imagesOmitted
		env.Stdout = p.stdout[env.From-p.stdoutBase:]
		env.Truncated = p.stdoutTruncated
		images = copyImages(p.images)
	} else {
		chunk := string(s.stdout[env.From:])
		n := jsonStringPrefix(chunk, min(budget, runningStdoutLimit-2))
		env.Stdout, env.More = chunk[:n], n < len(chunk)
		if env.Stopping {
			note = "stopping"
		}
	}
	env.To = env.From + len(env.Stdout)
	return jsonReply(env, images, env.Status == "failed"), env.To, note
}

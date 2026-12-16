//go:build linux && amd64

package fileversion

// This file holds the trace loop of the syscall-result observer: the
// part that walks the trace events of a run and judges them.
//
// The observer is a tracer, not a supervisor. It owns the wait, so the
// run's own wait never competes with it, and every thread the run
// creates is followed from the first exec stop. A ptrace stop is
// never read as the end of the run: only a terminal wait status is.

import (
	"fmt"
	"runtime"
	"syscall"
)

// Wait pumps the trace until the run is over and reports what the
// observer saw.
//
// The loop never ends on a stop: only a terminal wait status ends a
// tracee, and the loop keeps draining the other tracees of the run
// until none is left.
func (o *stageObserver) Wait() (stageObservation, error) {
	defer runtime.UnlockOSThread()
	for {
		var status syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &status, syscall.WALL, nil)
		if err != nil {
			if err == syscall.EINTR {
				continue
			}
			if err == syscall.ECHILD {
				break
			}
			return o.verdict(), fmt.Errorf("wait for the traced run: %w", err)
		}
		switch {
		case status.Exited() || status.Signaled():
			o.onDeath(pid, status)
		case status.Stopped():
			o.onStop(pid, status)
		}
		if o.mainGone && len(o.live) == 0 {
			break
		}
	}
	return o.verdict(), nil
}

// verdict assembles what the observer saw.
func (o *stageObserver) verdict() stageObservation {
	return stageObservation{
		Clean:           !o.invalid && !o.limit && !o.lost && o.mainGone,
		Invalidated:     o.invalid,
		LimitTouched:    o.limit,
		ObservationLost: o.lost,
		MainGone:        o.mainGone,
		LogicalBytes:    o.total,
		Syscalls:        o.calls,
		ExitCode:        o.exitCode,
		Detail:          o.detail,
	}
}

// The mask of the good bit the kernel sets on a system call stop. The
// bit belongs to the signal field of the wait status, so it sits at
// bit fifteen of the raw status.
const stageSyscallStopBit = 0x8000

// onStop handles one stop of a tracee.
//
// The raw status is decoded here and not through the syscall package:
// with the syscall-good option a system call stop carries the
// trace-breakpoint trap with the good bit set, which the package's
// helpers do not tell apart from an ordinary trap.
func (o *stageObserver) onStop(pid int, status syscall.WaitStatus) {
	raw := uint32(status)
	if event := int((raw >> 16) & 0xffff); event != 0 {
		o.onEvent(pid, event)
		return
	}
	if !o.configured[pid] {
		// The first stop of this tracee: the exec stop of the command
		// or the stop of a thread it created.
		if err := stageSetTraceOptions(pid); err != nil {
			o.lose(fmt.Sprintf("the trace options of %d cannot be set: %v", pid, err))
			return
		}
		o.configured[pid] = true
		o.resume(pid)
		return
	}
	if raw&stageSyscallStopBit != 0 {
		o.onSyscall(pid)
		return
	}
	// A signal-delivery stop. The signal is passed on, so the run
	// behaves as if nothing watched it, except for the trap and the
	// stop signals: those are suppressed, because they belong to the
	// trace and not to the run.
	signal := (raw >> 8) & 0x7f
	switch syscall.Signal(signal) {
	case 0, syscall.SIGTRAP, syscall.SIGSTOP, syscall.SIGTSTP, syscall.SIGTTIN, syscall.SIGTTOU:
		o.resume(pid)
	default:
		o.resumeWithSignal(pid, syscall.Signal(signal))
	}
}

// onEvent handles one ptrace event.
func (o *stageObserver) onEvent(pid int, cause int) {
	switch cause {
	case ptraceEventFork, ptraceEventVFork, ptraceEventClone:
		child, err := stageEventMessage(pid)
		if err != nil {
			o.lose(fmt.Sprintf("the trace lost a child of %d: %v", pid, err))
			return
		}
		o.live[child] = true
	case ptraceEventExec, ptraceEventStop:
	}
	o.resume(pid)
}

// onSyscall pairs one system call stop with its result.
func (o *stageObserver) onSyscall(pid int) {
	info, ok := stageSyscallInfoOf(pid)
	if !ok || info.op() == ptraceSyscallInfoNone {
		o.resume(pid)
		return
	}
	switch info.op() {
	case ptraceSyscallInfoEntry:
		number, arguments := info.entry()
		o.pending[pid] = stagePendingCall{number: number, arguments: arguments}
	case ptraceSyscallInfoExit:
		result, failed := info.exit()
		call, ok := o.pending[pid]
		if !ok {
			o.lose(fmt.Sprintf("a system call of %d ended without its beginning", pid))
			o.resume(pid)
			return
		}
		delete(o.pending, pid)
		o.calls++
		o.onResult(pid, call, result, failed)
	}
	o.resume(pid)
}

// onResult judges one finished system call.
func (o *stageObserver) onResult(pid int, call stagePendingCall, result int64, failed bool) {
	switch call.number {
	case uint64(syscall.SYS_OPEN), uint64(syscall.SYS_OPENAT):
		if !failed {
			o.account(pid, int(call.arguments[0]))
		}
	case uint64(syscall.SYS_WRITE), uint64(syscall.SYS_PWRITE64):
		count := int64(call.arguments[2])
		if failed {
			o.onStorageFault(int(-result))
			return
		}
		if count > 0 && result < count {
			o.invalidate(fmt.Sprintf("the run wrote %d of %d bytes", result, count))
			return
		}
		if count > 0 {
			o.account(pid, int(call.arguments[0]))
		}
	case uint64(syscall.SYS_FTRUNCATE):
		if failed {
			o.onStorageFault(int(-result))
			return
		}
		o.account(pid, int(call.arguments[0]))
	}
}

// onStorageFault invalidates the run when the storage refused a write.
func (o *stageObserver) onStorageFault(errno int) {
	if !stageStorageErrno(errno) {
		return
	}
	o.invalidate(fmt.Sprintf("the run hit a storage error: %s", syscall.Errno(errno).Error()))
}

// onDeath handles the end of a tracee.
func (o *stageObserver) onDeath(pid int, status syscall.WaitStatus) {
	delete(o.live, pid)
	if call, pending := o.pending[pid]; pending {
		delete(o.pending, pid)
		// A process that ends does not report the result of the call
		// it was in, so a pending call at the end is normal. Only a
		// data write leaves the byte count uncertain, and only when
		// the observer did not stop the run itself.
		if !o.terminated {
			switch call.number {
			case uint64(syscall.SYS_WRITE), uint64(syscall.SYS_PWRITE64), uint64(syscall.SYS_FTRUNCATE):
				o.lose(fmt.Sprintf("a data write of %d ended without its result", pid))
			}
		}
	}
	if pid != o.pid {
		return
	}
	o.mainGone = true
	if status.Exited() {
		o.exitCode = status.ExitStatus()
		return
	}
	o.exitCode = -1
	o.invalidate(fmt.Sprintf("the run was killed by the signal %s", status.Signal().String()))
}

// resume lets a tracee run on to its next stop. A tracee that is gone
// is not an error: it died between the event and the resume.
func (o *stageObserver) resume(pid int) {
	if err := stageResume(pid); err != nil && err != syscall.ESRCH {
		o.lose(fmt.Sprintf("the trace of %d cannot continue: %v", pid, err))
	}
}

// resumeWithSignal lets a tracee run on and delivers the signal that
// stopped it.
func (o *stageObserver) resumeWithSignal(pid int, signal syscall.Signal) {
	if err := stageResumeWithSignal(pid, signal); err != nil && err != syscall.ESRCH {
		o.lose(fmt.Sprintf("the trace of %d cannot continue: %v", pid, err))
	}
}

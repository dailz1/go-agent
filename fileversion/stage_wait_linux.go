//go:build linux && amd64

package fileversion

// This file holds the two pieces of a run that may only exist once: the
// gate that releases the command and the waiter that owns the wait.
//
// The gate opens once and only for the launch nonce. A receipt that is
// lost on the way cannot open it again, so a command is never started
// twice.
//
// The waiter owns the wait. There is exactly one of them, so the run's
// own wait never competes with it: in a traced run the observer follows
// every thread and ends on the terminal status of the init's thread
// group, and in an untraced run the command's own wait ends on the
// terminal process state. A ptrace stop is never read as the end of a
// run.

import (
	"fmt"
	"os/exec"
	"sync"
	"syscall"
)

// stageGoGate releases the command once. Only the trusted launcher
// holds the nonce, and the gate is spent by the first release.
type stageGoGate struct {
	mutex    sync.Mutex
	released bool
	nonce    string
}

// newGoGate returns a gate that only the given nonce opens.
func newGoGate(nonce string) *stageGoGate { return &stageGoGate{nonce: nonce} }

// release opens the gate and reports whether this call opened it.
func (g *stageGoGate) release(nonce string) (bool, error) {
	g.mutex.Lock()
	defer g.mutex.Unlock()
	if nonce != g.nonce {
		return false, fmt.Errorf("%w: the launch nonce does not open the gate", ErrInvalid)
	}
	if g.released {
		return false, nil
	}
	g.released = true
	return true, nil
}

// stageExit is the terminal result of a run.
type stageExit struct {
	// Terminal says the init's thread group reached a terminal state.
	Terminal bool

	// Code is the exit code, -1 when the run was killed.
	Code int

	// Signal is the signal that killed the run.
	Signal syscall.Signal

	// Result is the producer's result: clean, limit or observation
	// lost.
	Result string
}

// stageWaiter owns the wait for a run. Exactly one waiter exists, so
// the run's own wait never competes with it.
type stageWaiter interface {
	// await blocks until the run's thread group is terminal.
	await() (stageExit, error)
}

// commandWaiter waits for a run that is not traced.
//
// One wait, and the terminal process state is the proof. A nonzero exit
// is a result and not a failure: the run stopped and its exit code is
// what it is.
type commandWaiter struct {
	command *exec.Cmd
	done    chan struct{}
	exit    stageExit
	failure error
}

// newCommandWaiter takes the wait of an untraced run.
func newCommandWaiter(command *exec.Cmd) *commandWaiter {
	waiter := &commandWaiter{command: command, done: make(chan struct{})}
	go func() {
		defer close(waiter.done)
		err := command.Wait()
		state := command.ProcessState
		if state == nil {
			waiter.failure = fmt.Errorf("the run ended without a terminal state: %v", err)
			return
		}
		exit := stageExit{Terminal: true, Code: state.ExitCode(), Result: ProducerResultClean}
		status, isWait := state.Sys().(syscall.WaitStatus)
		switch {
		case isWait && status.Signaled():
			// A run that was killed did not end on its own, so what
			// can be said about it is that its observation was lost.
			exit.Signal = status.Signal()
			exit.Code = -1
			exit.Result = ProducerResultObservationLost
		case state.Exited():
		default:
			waiter.failure = fmt.Errorf("the run ended without a terminal state: %v", err)
			return
		}
		waiter.exit = exit
	}()
	return waiter
}

// await blocks until the run is over. The result is kept, so the wait
// may be asked for more than once without a second wait.
func (w *commandWaiter) await() (stageExit, error) {
	<-w.done
	return w.exit, w.failure
}

// observerWaiter waits for a traced run.
//
// The observer owns the wait and follows every thread of the run, so
// the terminal status of the init's thread group is what ends it. A
// ptrace stop is never read as the end of the run.
type observerWaiter struct {
	observer *stageObserver
}

// await blocks until the traced run is over.
func (w *observerWaiter) await() (stageExit, error) {
	observation, err := w.observer.Wait()
	if err != nil {
		return stageExit{}, err
	}
	exit := stageExit{Terminal: observation.MainGone, Code: observation.ExitCode}
	switch {
	case observation.LimitTouched:
		exit.Result = ProducerResultLimit
	case observation.ObservationLost:
		exit.Result = ProducerResultObservationLost
	case observation.Invalidated:
		exit.Result = ProducerResultLimit
	default:
		exit.Result = ProducerResultClean
	}
	return exit, nil
}

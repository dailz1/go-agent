//go:build linux && amd64

package fileversion

// This file holds the stop proof of a confined run: the binding that is
// made before the command may start, the identity of the namespace's
// init process, the one waiter that owns the wait, and the rules that
// turn a finished run into a proof.
//
// Three facts carry the proof.
//
// The first is the terminal reap of the exact init process of the
// command's PID namespace. The kernel kills every process of a PID
// namespace when its init is reaped, so a reaped init leaves no writer
// inside the namespace. A process cannot climb out of its namespace, and
// neither a setsid nor a double fork nor a reparenting escapes it.
//
// The second is that a signal is not a reap. The kernel accepts a
// signal, the process dies later, and the parent learns about it later.
// The proof is the wait and never the send, so the wait has exactly one
// owner: the observer in a traced run, the command's own wait in an
// untraced one.
//
// The third is that a timeout is not a proof either. When the proof does
// not arrive within the independent deadline, the proof is pending, the
// waiter keeps running and the logical seat is retained: nothing may be
// extracted, cleaned up or started again.
//
// The population of an exclusive cgroup is an addition to the proof and
// never a replacement for it. The reap of the init stays the necessary
// condition, and an empty cgroup.procs, a frozen cgroup, a missing
// directory or a failed read prove nothing at all.

import (
	"context"
	"fmt"
	"sync"
	"syscall"
	"time"
)

// stopProofDeadline is the independent deadline of one stop proof. It
// does not depend on the caller's own deadline: a caller that runs out
// of time does not turn into a proof.
//
// It is a variable and not a constant so that the tests may shorten it;
// the tests check the value itself before they do.
var stopProofDeadline = 10 * time.Second

// StageRun is one running confined operation. It holds the binding that
// was made before the command may start, the identity of the init, the
// process pidfd of that init, the gate that releases the command once
// and the one waiter that owns the wait.
type StageRun struct {
	scope   StageScope
	binding StopBinding
	init    InitIdentity
	pidfd   int
	gate    *stageGoGate
	waiter  stageWaiter

	mutex    sync.Mutex
	admitted bool
	proven   bool
	seal     ProducerSeal
	lastExit stageExit
}

// NewStageRun binds a running operation to its scope.
//
// The pidfd of the init is taken here: it is the handle the kill path
// uses, and it names the process and not one of its threads.
func NewStageRun(scope StageScope, launchID, nonce string, init InitIdentity, cgroup CgroupIdentity, waiter stageWaiter) (*StageRun, error) {
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	if launchID == "" {
		return nil, fmt.Errorf("%w: the run names no launch", ErrInvalid)
	}
	if nonce == "" {
		return nil, fmt.Errorf("%w: the run names no launch nonce", ErrInvalid)
	}
	if err := init.Validate(); err != nil {
		return nil, err
	}
	if waiter == nil {
		return nil, fmt.Errorf("%w: the run has no waiter", ErrInvalid)
	}
	method := stopMethodInitReap
	if cgroup.Valid() {
		// A leaf that was never enrolled carries no evidence: its
		// population was zero before the run existed.
		if !cgroup.Enrolled {
			return nil, fmt.Errorf("%w: the cgroup %s was never enrolled", ErrInvalid, cgroup.Path)
		}
		method = stopMethodInitReapGroup
	}
	binding := StopBinding{
		Method:     method,
		Operation:  scope.Operation,
		Root:       scope.Root,
		Generation: scope.Copy.Generation,
		LaunchID:   launchID,
		Init:       init,
		Cgroup:     cgroup,
	}
	pidfd, err := openProcessPidfd(init.PID)
	if err != nil {
		return nil, err
	}
	return &StageRun{
		scope:    scope,
		binding:  binding,
		init:     init,
		pidfd:    pidfd,
		gate:     newGoGate(nonce),
		waiter:   waiter,
		admitted: true,
	}, nil
}

// Binding returns the binding the proof is made against.
func (r *StageRun) Binding() StopBinding { return r.binding }

// Exit returns the terminal state of the run. It is empty while the
// run is still there.
func (r *StageRun) Exit() stageExit {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return r.lastExit
}

// ReleaseGO lets the command start. Only the trusted launcher holds the
// launch's nonce, and the gate is spent by the first release: a lost
// receipt can never start a second command.
func (r *StageRun) ReleaseGO(nonce string) error {
	opened, err := r.gate.release(nonce)
	if err != nil {
		return err
	}
	if !opened {
		return fmt.Errorf("%w: the gate was already released", ErrInvalid)
	}
	return nil
}

// GateReleased reports whether the command was released.
func (r *StageRun) GateReleased() bool { return r.gate.released }

// CloseAdmission closes the run against further launches. It is called
// before the proof is asked for and whenever the run is killed.
func (r *StageRun) CloseAdmission() {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.admitted = false
}

// Admitted reports whether the run may still start a command.
func (r *StageRun) Admitted() bool {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return r.admitted
}

// ProveStopped makes the stop proof of the run.
//
// The proof is the terminal reap of the exact init. A cancelled, failed
// or expired run is killed through the recorded pidfd first and then
// waited for under the same deadline. When the deadline expires the
// proof is pending: the waiter keeps running and the seat is retained.
func (r *StageRun) ProveStopped(ctx context.Context) (ProducerSeal, error) {
	r.CloseAdmission()
	r.mutex.Lock()
	if r.proven {
		seal := r.seal
		r.mutex.Unlock()
		return seal, nil
	}
	r.mutex.Unlock()

	if err := r.verifyIdentity(); err != nil {
		return ProducerSeal{}, err
	}
	deadline := time.Now().Add(stopProofDeadline)
	exit, err := r.awaitExit(ctx, deadline)
	if err != nil {
		return ProducerSeal{}, err
	}
	if !exit.Terminal {
		return ProducerSeal{}, fmt.Errorf("%w: the init did not reach a terminal state", ErrConfinementUnavailable)
	}
	confirmed, err := r.confirmCgroup(deadline)
	if err != nil {
		return ProducerSeal{}, err
	}
	result := exit.Result
	if result == "" {
		result = ProducerResultClean
	}
	if !confirmed && r.binding.Cgroup.Valid() {
		// The population of the cgroup is an addition to the proof.
		// The reap of the init is the necessary condition, and it
		// holds, so the seal is made and the missing addition is
		// reported.
		result = ProducerResultObservationLost
	}
	seal, err := NewProducerSeal(r.scope, result, r.binding.SealID())
	if err != nil {
		return ProducerSeal{}, err
	}
	r.mutex.Lock()
	r.proven = true
	r.seal = seal
	r.mutex.Unlock()
	return seal, nil
}

// remember keeps the terminal state of the run.
func (r *StageRun) remember(exit stageExit) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.lastExit = exit
}

// verifyIdentity checks that the process that is still there is the
// init that was armed. A process that is gone cannot be checked, and
// the wait is then the only evidence.
func (r *StageRun) verifyIdentity() error {
	present, err := stageInitPresent(r.init)
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	if err := verifyInitOutside(r.init); err != nil {
		// The init may have ended between the two readings. A process
		// that is gone is not a mismatch: the wait is the evidence.
		present, checkErr := stageInitPresent(r.init)
		if checkErr == nil && !present {
			return nil
		}
		return err
	}
	return nil
}

// awaitExit waits for the terminal state of the init under the
// independent deadline. A cancelled caller kills the run first and the
// same wait continues afterwards.
func (r *StageRun) awaitExit(ctx context.Context, deadline time.Time) (stageExit, error) {
	result := make(chan stageExit, 1)
	failure := make(chan error, 1)
	go func() {
		exit, err := r.waiter.await()
		if err != nil {
			failure <- err
			return
		}
		result <- exit
	}()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case exit := <-result:
		r.remember(exit)
		return exit, nil
	case err := <-failure:
		return stageExit{}, err
	case <-timer.C:
		return stageExit{}, fmt.Errorf("%w: the stop proof did not arrive within %s", ErrStopPending, stopProofDeadline)
	case <-ctx.Done():
		// The caller is gone. The run is killed through the recorded
		// pidfd and the wait continues under the same deadline.
		r.Kill("the operation was cancelled")
	}
	select {
	case exit := <-result:
		r.remember(exit)
		return exit, nil
	case err := <-failure:
		return stageExit{}, err
	case <-timer.C:
		return stageExit{}, fmt.Errorf("%w: the stop proof did not arrive within %s", ErrStopPending, stopProofDeadline)
	}
}

// Kill stops the run.
//
// The signal goes through the recorded pidfd of the init, from the
// ancestor namespace, and a verified exclusive cgroup is killed as
// well. A successful signal is not a proof: the wait continues.
func (r *StageRun) Kill(reason string) {
	r.CloseAdmission()
	if r.pidfd >= 0 {
		_ = sysPidfdSendSignal(r.pidfd, syscall.SIGKILL, 0)
	}
	if r.binding.Cgroup.Valid() {
		_ = cgroupKill(r.binding.Cgroup.Path)
	}
}

// confirmCgroup rereads the events of the bound cgroup until the
// population is zero. An absent cgroup confirms nothing.
func (r *StageRun) confirmCgroup(deadline time.Time) (bool, error) {
	if !r.binding.Cgroup.Valid() {
		return false, nil
	}
	return waitCgroupEmpty(r.binding.Cgroup.Path, deadline)
}

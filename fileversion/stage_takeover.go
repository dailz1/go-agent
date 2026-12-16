package fileversion

// This file holds the rules a successor applies when the supervisor
// that made the durable records of a confined operation is gone.
//
// A successor may only act on facts it established itself. An invisible
// process entry, a missing cgroup and a changed directory name are no
// facts at all, and a different boot proves that the old local tasks
// cannot still run without proving that the command succeeded or that a
// remote side stopped.
//
// The three evidences stay apart. The arming says the command may have
// started. The producer seal says the tool and its writers stopped. The
// importable seal may only be written once the slot's content and its
// directory chain are synced; before that the ledger holds nothing but
// the observation that the run stopped, and a takeover under that
// observation may salvage the candidate but never import it.
//
// An automatic import needs all three facts: the stop is proven, the
// operation-bound clean result is durably recorded and the importable
// seal is recorded. A missing fact keeps the candidate for an explicit
// decision.

import (
	"fmt"
	"sync"
	"time"
)

// TakeoverFacts are the facts a successor may establish about an
// operation whose supervisor died.
type TakeoverFacts struct {
	// BootID is the identifier of the running boot.
	BootID string

	// LauncherAlive says the trusted launcher still answers on its
	// control endpoint.
	LauncherAlive bool

	// CgroupEmpty says the exclusive leaf the run was enrolled in is
	// empty. It is only read when the leaf was enrolled.
	CgroupEmpty bool

	// ReceiptSynced says a wait receipt was synced before the crash.
	ReceiptSynced bool

	// PidfdTerminal says a retained pidfd of the original process shows
	// a terminal state.
	PidfdTerminal bool
}

// TakeoverState is what a successor learns about an operation.
type TakeoverState struct {
	// State names the durable boundary the operation reached.
	State string

	// SalvageOnly says the candidate may be salvaged but never imported
	// automatically.
	SalvageOnly bool

	// AutoImport says the three conditions of an automatic import hold.
	AutoImport bool

	// Reason explains the verdict in one sentence.
	Reason string
}

// Takeover applies the takeover rules to an operation whose supervisor
// died.
//
// A successor may only act on facts it established itself. An invisible
// process entry, a missing cgroup and a changed directory name are no
// facts at all, and a different boot proves that the old local tasks
// cannot still run without proving that the command succeeded or that a
// remote side stopped.
func (l *StageLedger) Takeover(launchID string, facts TakeoverFacts) (TakeoverState, error) {
	arm, found, err := l.ReadArm(launchID)
	if err != nil {
		return TakeoverState{}, err
	}
	if !found {
		if facts.LauncherAlive {
			return TakeoverState{
				State:  StateArmed,
				Reason: "the launcher still holds a run that was never armed; it is fenced and asked to stop",
			}, nil
		}
		return TakeoverState{
			State:  StateNotStarted,
			Reason: "the operation never armed a command",
		}, nil
	}
	if facts.ReceiptSynced {
		receipt, present, err := l.ReadReceipt(launchID)
		if err != nil {
			return TakeoverState{}, err
		}
		if present {
			return TakeoverState{
				State:  StateProducerSealed,
				Reason: "the launcher synced the wait receipt of " + receipt.LaunchID,
			}, nil
		}
	}
	if facts.LauncherAlive {
		return TakeoverState{
			State:  StateArmed,
			Reason: "the launcher still owns the wait; it is asked to signal through its original pidfd",
		}, nil
	}
	stopped := ""
	switch {
	case arm.CgroupPath != "" && facts.CgroupEmpty:
		// The leaf is read again here: a missing leaf and a failed
		// read prove nothing, and the fact of the successor is not
		// taken for it.
		empty, err := stageCgroupEmpty(arm.CgroupPath)
		if err != nil {
			stopped = ""
		} else if empty {
			stopped = "the exclusive leaf of the launch is empty"
		}
	case facts.PidfdTerminal:
		// A process number that was reused is not the process that
		// was armed, so the pidfd of the original process proves
		// nothing about it.
		if _, err := armedInitMatches(arm); err == nil {
			stopped = "the retained pidfd of the original process is terminal"
		}
	case facts.BootID != "" && arm.BootID != "" && facts.BootID != arm.BootID:
		stopped = "the launch belongs to another boot, so its local tasks cannot still run"
	}
	if stopped == "" {
		return TakeoverState{
			State:  StateArmed,
			Reason: "the operation may still be running and nothing proves that it stopped",
		}, nil
	}
	return TakeoverState{
		State:       StateStopObserved,
		SalvageOnly: true,
		Reason:      stopped + ", but the result of the run was lost, so the candidate may be salvaged and never imported",
	}, nil
}

// armedInitMatches reports whether the process an arming names is
// still the one that was armed. A process number that was reused is
// not it, and an error says so.
func armedInitMatches(arm ArmRecord) (bool, error) {
	init := InitIdentity{
		PID:         arm.InitPID,
		StartTicks:  arm.LaunchTick,
		BootID:      arm.BootID,
		NamespaceID: arm.NamespaceID,
	}
	present, err := stageInitPresent(init)
	if err != nil || !present {
		return false, err
	}
	if err := verifyInitOutside(init); err != nil {
		// The process may have ended between the two readings. A
		// process that is gone is not a reused process number.
		present, checkErr := stageInitPresent(init)
		if checkErr == nil && !present {
			return false, nil
		}
		return true, err
	}
	return true, nil
}

// Evidence is the set of durable facts an automatic import needs.
type Evidence struct {
	// StopProven says the writers are gone.
	StopProven bool

	// CleanResult says the operation-bound result was recorded as
	// clean.
	CleanResult bool

	// ImportableSeal says the slot is synced and sealed for an import.
	ImportableSeal bool
}

// AutoImportAllowed reports whether an automatic import may happen.
//
// All three facts are needed: the stop is proven, the operation-bound
// clean result is durably recorded and the importable seal is
// recorded. A missing fact keeps the candidate for an explicit
// decision, and a synced partial file is never imported as a success.
func AutoImportAllowed(evidence Evidence) (bool, string) {
	switch {
	case !evidence.StopProven:
		return false, "the stop of the operation is not proven"
	case !evidence.CleanResult:
		return false, "the clean result of the operation is not recorded"
	case !evidence.ImportableSeal:
		return false, "the importable seal of the slot is not recorded"
	}
	return true, "the stop is proven, the clean result is recorded and the seal is synced"
}

// LauncherWaitGuard refuses a wait for the launcher while the project
// lock is held. The launcher needs that lock to sync its receipt, so
// waiting for it under the lock waits for itself.
type LauncherWaitGuard struct {
	mutex sync.Mutex
	held  bool
}

// Hold marks the project lock as held.
func (g *LauncherWaitGuard) Hold() {
	g.mutex.Lock()
	defer g.mutex.Unlock()
	g.held = true
}

// Release marks the project lock as released.
func (g *LauncherWaitGuard) Release() {
	g.mutex.Lock()
	defer g.mutex.Unlock()
	g.held = false
}

// WaitFor runs the wait only while the project lock is not held.
func (g *LauncherWaitGuard) WaitFor(wait func() error) error {
	g.mutex.Lock()
	defer g.mutex.Unlock()
	if g.held {
		return fmt.Errorf("%w: the launcher cannot be waited for while the project lock is held", ErrLockOrder)
	}
	return wait()
}

// stageNow is the clock of the durable records. The tests replace it.
var stageNow = time.Now

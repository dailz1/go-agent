//go:build linux && amd64

package fileversion

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// stageWaitForWriter waits for the writer to announce itself.
func stageWaitForWriter(announce string) (int, error) {
	deadline := time.Now().Add(30 * time.Second)
	for {
		data, err := os.ReadFile(announce)
		if err == nil {
			inner, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				return 0, fmt.Errorf("the announcement of the writer is malformed: %w", err)
			}
			return inner, nil
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("the writer did not announce itself")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// stagePidfdTerminal reports whether the process behind a pidfd reached
// a terminal state.
//
// The wait leaves the state of the process alone, so the process is not
// reaped by the check.
func stagePidfdTerminal(pidfd int) bool {
	return stagePidfdExited(pidfd)
}

// stageWaitPidfdTerminal waits for the process behind a pidfd to reach
// a terminal state. The kernel kills the processes of a namespace when
// its init is reaped, and that kill reaches them one after the other.
func stageWaitPidfdTerminal(pidfd int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if stagePidfdTerminal(pidfd) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestStopTimeoutKeepsSeat checks that a timeout is never a proof.
//
// The proof is withheld and the run is asked for its proof three ways:
// after an error, after a panic and after a cancellation. In every case
// the proof stays pending, the seat is retained and nothing may be
// extracted, cleaned up or started again.
func TestStopTimeoutKeepsSeat(t *testing.T) {
	if stopProofDeadline != 10*time.Second {
		t.Fatalf("the proof deadline is %s, want 10s", stopProofDeadline)
	}
	previous := stopProofDeadline
	stopProofDeadline = 300 * time.Millisecond
	defer func() { stopProofDeadline = previous }()

	for _, mode := range []string{"error", "panic", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			scope := stageStopScope(t)
			launch := "launch-timeout"
			run, _, init := stageRunOverChild(t, scope, launch, newStageBarrierWaiter(), CgroupIdentity{})
			ledger, err := NewStageLedger(filepath.Join(t.TempDir(), "ledger"), scope)
			if err != nil {
				t.Fatalf("the ledger cannot be created: %v", err)
			}
			if err := ledger.WriteArm(stageArmRecord(t, scope, launch, init)); err != nil {
				t.Fatalf("the arming cannot be written: %v", err)
			}
			ctx := context.Background()
			cancel := func() {}
			switch mode {
			case "error":
				ctx, cancel = context.WithCancel(context.Background())
			case "panic":
				ctx, cancel = context.WithCancel(context.Background())
			case "cancel":
				ctx, cancel = context.WithCancel(context.Background())
			}
			defer cancel()
			cancel()
			seal, err := run.ProveStopped(ctx)
			if !errors.Is(err, ErrStopPending) {
				t.Fatalf("the proof returned %v, want ErrStopPending", err)
			}
			if seal.SealID() != "" {
				t.Fatalf("the proof carries the seal %q, want none", seal.SealID())
			}
			if run.Admitted() {
				t.Fatal("the run still admits a command after the proof was asked for")
			}
			if _, found, err := ledger.ReadSeal(launch); err != nil {
				t.Fatalf("the seal cannot be read: %v", err)
			} else if found {
				t.Fatal("the ledger holds a seal for a run that was not proven stopped")
			}
			state, err := ledger.Takeover(launch, TakeoverFacts{BootID: stageTestBootID(t)})
			if err != nil {
				t.Fatalf("the takeover failed: %v", err)
			}
			if state.State != StateArmed {
				t.Fatalf("the takeover reports the state %q, want %q", state.State, StateArmed)
			}
			if state.AutoImport {
				t.Fatal("the takeover allows an automatic import of an unproven run")
			}
		})
	}
}

// stageTestBootID returns the identifier of the running boot.
func stageTestBootID(t *testing.T) string {
	t.Helper()
	boot, err := stageBootID()
	if err != nil {
		t.Fatalf("the boot id cannot be read: %v", err)
	}
	return boot
}

// TestStopEvidencesWithheldSeparately checks that the two evidences of
// a stop are held apart.
//
// The reap of the init is the necessary condition and the population of
// the cgroup is the addition. Withholding the addition still leaves a
// proof, and withholding the necessary condition leaves none.
func TestStopEvidencesWithheldSeparately(t *testing.T) {
	scope := stageStopScope(t)
	ledger, err := NewStageLedger(filepath.Join(t.TempDir(), "ledger"), scope)
	if err != nil {
		t.Fatalf("the ledger cannot be created: %v", err)
	}
	launch := "launch-evidence"

	t.Run("the cgroup evidence is withheld", func(t *testing.T) {
		child := exec.Command("/bin/true")
		if err := child.Start(); err != nil {
			t.Fatalf("the child cannot be started: %v", err)
		}
		init, err := readInitIdentity(child.Process.Pid)
		if err != nil {
			t.Fatalf("the identity of the child cannot be read: %v", err)
		}
		run, err := NewStageRun(scope, launch, "nonce-"+launch, init, CgroupIdentity{}, newCommandWaiter(child))
		if err != nil {
			t.Fatalf("the run cannot be bound: %v", err)
		}
		seal, err := run.ProveStopped(context.Background())
		if err != nil {
			t.Fatalf("the proof failed without the cgroup evidence: %v", err)
		}
		if seal.Result() != ProducerResultClean {
			t.Fatalf("the seal carries the result %q, want %q", seal.Result(), ProducerResultClean)
		}
	})

	t.Run("the reap of the init is withheld", func(t *testing.T) {
		previous := stopProofDeadline
		stopProofDeadline = 300 * time.Millisecond
		defer func() { stopProofDeadline = previous }()
		run, _, _ := stageRunOverChild(t, scope, launch, newStageBarrierWaiter(), CgroupIdentity{})
		if _, err := run.ProveStopped(context.Background()); !errors.Is(err, ErrStopPending) {
			t.Fatalf("the proof returned %v, want ErrStopPending", err)
		}
		if _, found, err := ledger.ReadSeal(launch); err != nil {
			t.Fatalf("the seal cannot be read: %v", err)
		} else if found {
			t.Fatal("the ledger holds a seal for a run whose init was not reaped")
		}
	})
}

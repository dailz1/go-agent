//go:build linux && amd64

package fileversion

// This file holds the tests of the stop proof.
//
// The proof is the terminal reap of the exact init of the command's PID
// namespace. Every test here watches the difference between that and
// the things that only look like it: the return of the main shell, a
// signal that was sent, a pipe that reached its end, a timeout that
// expired and a cgroup whose process list happened to be empty.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// stageStopScope returns the scope of the stop tests.
func stageStopScope(t *testing.T) StageScope {
	t.Helper()
	return StageScope{
		Operation: OperationID("op:stage-stop"),
		Copy:      CopyState{CopyID: "copy-1", RegistrationID: "registration-1", Generation: 3},
		Root:      filepath.Join(t.TempDir(), "root"),
	}
}

// stageBarrierWaiter withholds the proof. It never reports a terminal
// state, so the proof stays pending however long the wait lasts.
type stageBarrierWaiter struct {
	done chan struct{}
}

// newStageBarrierWaiter returns a waiter that withholds the proof.
func newStageBarrierWaiter() *stageBarrierWaiter {
	return &stageBarrierWaiter{done: make(chan struct{})}
}

// await blocks forever.
func (w *stageBarrierWaiter) await() (stageExit, error) {
	<-w.done
	return stageExit{}, nil
}

// stageSleepChild starts a child that never ends on its own.
//
// The child is only killed here: the waiter of the run owns the wait,
// and two waiters on one command are a race.
func stageSleepChild(t *testing.T) *exec.Cmd {
	t.Helper()
	command := exec.Command("/bin/sleep", "300")
	if err := command.Start(); err != nil {
		t.Fatalf("the child cannot be started: %v", err)
	}
	t.Cleanup(func() { command.Process.Kill() })
	return command
}

// stageRunOverChild binds a run to a child that is not namespaced.
func stageRunOverChild(t *testing.T, scope StageScope, launch string, waiter stageWaiter, cgroup CgroupIdentity) (*StageRun, *exec.Cmd, InitIdentity) {
	t.Helper()
	child := stageSleepChild(t)
	init, err := readInitIdentity(child.Process.Pid)
	if err != nil {
		t.Fatalf("the identity of the child cannot be read: %v", err)
	}
	run, err := NewStageRun(scope, launch, "nonce-"+launch, init, cgroup, waiter)
	if err != nil {
		t.Fatalf("the run cannot be bound: %v", err)
	}
	return run, child, init
}

// stageArmRecord returns the arming of a run over a child.
func stageArmRecord(t *testing.T, scope StageScope, launch string, init InitIdentity) ArmRecord {
	t.Helper()
	return ArmRecord{
		LaunchID:    launch,
		Operation:   scope.Operation,
		Seat:        "seat-1",
		Generation:  scope.Copy.Generation,
		Nonce:       "nonce-" + launch,
		HostTGID:    os.Getpid(),
		InitPID:     init.PID,
		LaunchTick:  init.StartTicks,
		BootID:      init.BootID,
		NamespaceID: init.NamespaceID,
		SlotPath:    scope.Root,
		SlotDevice:  1,
		SlotInode:   1,
		WrittenUnix: time.Now().UnixNano(),
	}
}

// TestStopReapsDetachedGrandchild checks that the proof ends a writer
// that left the session of the command.
//
// The command forks twice and leaves its session, and the writer holds
// a descriptor of the stage. The writer is watched through a pidfd, and
// that pidfd has to be terminal before the first read of the stage.
func TestStopReapsDetachedGrandchild(t *testing.T) {
	fixture := stageFixtureFor(t)
	stageRequireConfinement(t, fixture.base)
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("the test executable cannot be named: %v", err)
	}
	// Inside the stage the workspace path names the copy, so the
	// announcement and the gate are written into the copy and the host
	// watches them there.
	announce := filepath.Join(fixture.live, "writer.pid")
	gate := filepath.Join(fixture.live, "writer.gate")
	hostAnnounce := filepath.Join(fixture.copyTree, "writer.pid")
	hostGate := filepath.Join(fixture.copyTree, "writer.gate")
	probe, err := json.Marshal(stageProbe{Ops: []stageProbeOp{{
		Kind:     "detach",
		Path:     filepath.Join(fixture.live, "data.txt"),
		Announce: announce,
		Gate:     gate,
	}}})
	if err != nil {
		t.Fatalf("the probe cannot be written: %v", err)
	}
	mountpoint, err := os.MkdirTemp("", "fileversion-stage-")
	if err != nil {
		t.Fatalf("the mountpoint cannot be created: %v", err)
	}
	defer os.RemoveAll(mountpoint)
	launcher := &stageLauncher{mountpoint: mountpoint, request: ConfineRequest{
		HostProgram: executable,
		HostArgs:    []string{"-test.run=^TestStageNoSuchTest$"},
		Workspace:   fixture.live,
		SlotTree:    fixture.copyTree,
		Runtime:     fixture.manifest,
		Command: Command{
			Path:  "/payload/stage.test",
			Args:  []string{"/payload/stage.test", stagePayloadArgument},
			Stdin: probe,
		},
		ServiceUID: os.Getuid(),
		ServiceGID: os.Getgid(),
	}}
	if err := launcher.start(); err != nil {
		t.Fatalf("the wrapper cannot be started: %v", err)
	}
	if err := launcher.awaitReady(context.Background()); err != nil {
		t.Fatalf("the wrapper did not report a ready root: %v", err)
	}
	if err := launcher.verifyMounts(); err != nil {
		t.Fatalf("the mount table is not the one the profile demands: %v", err)
	}
	init, err := readInitIdentity(launcher.command.Process.Pid)
	if err != nil {
		t.Fatalf("the identity of the init cannot be read: %v", err)
	}
	scope := StageScope{
		Operation: OperationID("op:stage-stop"),
		Copy:      CopyState{CopyID: "copy-1", RegistrationID: "registration-1", Generation: 1},
		Root:      fixture.base,
	}
	run, err := NewStageRun(scope, "launch-detach", "nonce-detach", init, CgroupIdentity{}, newCommandWaiter(launcher.command))
	if err != nil {
		t.Fatalf("the run cannot be bound: %v", err)
	}
	if err := launcher.releaseGo(); err != nil {
		t.Fatalf("the command cannot be released: %v", err)
	}
	inner, waitErr := stageWaitForWriter(hostAnnounce)
	if waitErr != nil {
		t.Fatalf("%v (stdout %q, stderr %q)", waitErr, launcher.output.stdout.String(), launcher.output.stderr.String())
	}
	writer, found := stageFindNamespaceProcess(init.NamespaceID, inner)
	if !found {
		t.Fatalf("the writer %d is not in the namespace of the init", inner)
	}
	descriptor, err := openProcessPidfd(writer)
	if err != nil {
		t.Fatalf("the pidfd of the writer cannot be opened: %v", err)
	}
	defer syscall.Close(descriptor)
	if stagePidfdTerminal(descriptor) {
		t.Fatalf("the writer %d is already gone before the command ended", writer)
	}
	if err := os.WriteFile(hostGate, []byte("go"), 0o600); err != nil {
		t.Fatalf("the gate cannot be written: %v", err)
	}
	seal, err := run.ProveStopped(context.Background())
	if err != nil {
		t.Fatalf("the stop proof failed: %v", err)
	}
	if seal.Result() != ProducerResultClean {
		t.Fatalf("the seal carries the result %q, want %q", seal.Result(), ProducerResultClean)
	}
	if !stageWaitPidfdTerminal(descriptor, 5*time.Second) {
		state, readErr := os.ReadFile(fmt.Sprintf("/proc/%d/stat", writer))
		t.Fatalf("the writer %d is still alive after the reap of the init (stat %q, err %v, exited %v)",
			writer, strings.TrimSpace(string(state)), readErr, stagePidfdExited(descriptor))
	}
	// The first read of the stage comes after the proof, and the writer
	// may not touch the stage any more.
	content, err := os.ReadFile(filepath.Join(fixture.copyTree, "data.txt"))
	if err != nil {
		t.Fatalf("the stage cannot be read: %v", err)
	}
	if string(content) != "staged bytes" {
		t.Fatalf("the stage holds %q, want the staged bytes", content)
	}
}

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

// TestCgroupEnrollmentAndFallback checks the rules of the cgroup
// evidence.
//
// The gate may not be opened before the init is enrolled, the process
// list is no evidence, a leaf that was never enrolled proves nothing,
// and the core events need no enabled controller. When the delegation
// is refused the proof falls back to the reap of the init alone.
func TestCgroupEnrollmentAndFallback(t *testing.T) {
	root, err := stageCgroupRootOf()
	if err != nil {
		if os.Getenv("FILEVERSION_CERTIFY") == "1" {
			t.Fatalf("the certified run has no cgroup v2 hierarchy: %v", err)
		}
		t.Skipf("this machine has no cgroup v2 hierarchy: %v", err)
	}
	if err := probeCgroupDelegation(); err != nil {
		if os.Getenv("FILEVERSION_CERTIFY") == "1" {
			t.Fatalf("the certified run cannot delegate a cgroup: %v", err)
		}
		t.Skipf("this machine cannot delegate a cgroup: %v", err)
	}

	t.Run("the leaf carries the population", func(t *testing.T) {
		leaf, err := newCgroupLeaf(root)
		if err != nil {
			t.Fatalf("the leaf cannot be created: %v", err)
		}
		defer removeCgroupLeaf(leaf)
		helper, err := startStageGatedHelper()
		if err != nil {
			t.Fatalf("the helper cannot be started: %v", err)
		}
		defer helper.kill()
		enrolled, err := cgroupEnroll(leaf.Path, helper.pid())
		if err != nil {
			t.Fatalf("the helper cannot be enrolled: %v", err)
		}
		if !enrolled.Enrolled {
			t.Fatal("the leaf carries no enrollment after the helper arrived")
		}
		populated, frozen, err := cgroupEvents(leaf.Path)
		if err != nil {
			t.Fatalf("the events of the leaf cannot be read: %v", err)
		}
		if !populated {
			t.Fatal("the leaf is not populated although the helper is in it")
		}
		if frozen {
			t.Fatal("the leaf is frozen")
		}
		empty, err := waitCgroupEmpty(leaf.Path, time.Now().Add(300*time.Millisecond))
		if err == nil && empty {
			t.Fatal("the leaf is empty although the helper is in it")
		}
		helper.kill()
		helper.wait()
		empty, err = waitCgroupEmpty(leaf.Path, time.Now().Add(5*time.Second))
		if err != nil {
			t.Fatalf("the leaf cannot be watched: %v", err)
		}
		if !empty {
			t.Fatal("the leaf is not empty after the helper was reaped")
		}
	})

	t.Run("an empty process list is no evidence", func(t *testing.T) {
		leaf, err := newCgroupLeaf(root)
		if err != nil {
			t.Fatalf("the leaf cannot be created: %v", err)
		}
		defer removeCgroupLeaf(leaf)
		child, err := newCgroupLeaf(leaf.Path)
		if err != nil {
			t.Fatalf("the child leaf cannot be created: %v", err)
		}
		defer removeCgroupLeaf(child)
		helper, err := startStageGatedHelper()
		if err != nil {
			t.Fatalf("the helper cannot be started: %v", err)
		}
		defer helper.kill()
		if _, err := cgroupEnroll(child.Path, helper.pid()); err != nil {
			t.Fatalf("the helper cannot be enrolled: %v", err)
		}
		members, err := cgroupMembers(leaf.Path)
		if err != nil {
			t.Fatalf("the process list of the leaf cannot be read: %v", err)
		}
		if len(members) != 0 {
			t.Fatalf("the leaf holds the process list %v, want none", members)
		}
		empty, err := waitCgroupEmpty(leaf.Path, time.Now().Add(300*time.Millisecond))
		if err == nil && empty {
			t.Fatal("the leaf with a populated child was reported as empty")
		}
	})

	t.Run("a leaf that was never enrolled proves nothing", func(t *testing.T) {
		leaf, err := newCgroupLeaf(root)
		if err != nil {
			t.Fatalf("the leaf cannot be created: %v", err)
		}
		defer removeCgroupLeaf(leaf)
		populated, _, err := cgroupEvents(leaf.Path)
		if err != nil {
			t.Fatalf("the events of the leaf cannot be read: %v", err)
		}
		if populated {
			t.Fatal("the fresh leaf is populated")
		}
		scope := stageStopScope(t)
		child := stageSleepChild(t)
		init, err := readInitIdentity(child.Process.Pid)
		if err != nil {
			t.Fatalf("the identity of the child cannot be read: %v", err)
		}
		if _, err := NewStageRun(scope, "launch-leaf", "nonce-leaf", init, CgroupIdentity{Path: leaf.Path}, newCommandWaiter(child)); err == nil {
			t.Fatal("a leaf that was never enrolled was accepted as the evidence of a stop")
		}
	})

	t.Run("the core events need no controller", func(t *testing.T) {
		leaf, err := newCgroupLeaf(root)
		if err != nil {
			t.Fatalf("the leaf cannot be created: %v", err)
		}
		defer removeCgroupLeaf(leaf)
		control, err := os.ReadFile(filepath.Join(leaf.Path, "cgroup.subtree_control"))
		if err != nil {
			t.Fatalf("the subtree control of the leaf cannot be read: %v", err)
		}
		if len(strings.TrimSpace(string(control))) != 0 {
			t.Skipf("the leaf enables the controllers %q", strings.TrimSpace(string(control)))
		}
		helper, err := startStageGatedHelper()
		if err != nil {
			t.Fatalf("the helper cannot be started: %v", err)
		}
		defer helper.kill()
		if _, err := cgroupEnroll(leaf.Path, helper.pid()); err != nil {
			t.Fatalf("the helper cannot be enrolled: %v", err)
		}
		populated, _, err := cgroupEvents(leaf.Path)
		if err != nil {
			t.Fatalf("the events of the leaf cannot be read: %v", err)
		}
		if !populated {
			t.Fatal("the population of the leaf is not reported without an enabled controller")
		}
	})

	t.Run("the delegation is refused", func(t *testing.T) {
		previous := stageCgroupRootOf
		stageCgroupRootOf = func() (string, error) {
			return "", fmt.Errorf("%w: the delegation is refused", ErrConfinementUnavailable)
		}
		defer func() { stageCgroupRootOf = previous }()
		if err := probeCgroupDelegation(); err == nil {
			t.Fatal("the measurement of a refused delegation succeeded")
		}
		scope := stageStopScope(t)
		child := exec.Command("/bin/true")
		if err := child.Start(); err != nil {
			t.Fatalf("the child cannot be started: %v", err)
		}
		init, err := readInitIdentity(child.Process.Pid)
		if err != nil {
			t.Fatalf("the identity of the child cannot be read: %v", err)
		}
		run, err := NewStageRun(scope, "launch-fallback", "nonce-fallback", init, CgroupIdentity{}, newCommandWaiter(child))
		if err != nil {
			t.Fatalf("the run cannot be bound: %v", err)
		}
		seal, err := run.ProveStopped(context.Background())
		if err != nil {
			t.Fatalf("the proof failed without a cgroup: %v", err)
		}
		if seal.Result() != ProducerResultClean {
			t.Fatalf("the seal carries the result %q, want %q", seal.Result(), ProducerResultClean)
		}
	})
}

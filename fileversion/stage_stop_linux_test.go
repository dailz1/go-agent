//go:build linux && amd64

package fileversion

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// This file holds the tests of the stop proof.
//
// The proof is the terminal reap of the exact init of the command's PID
// namespace. Every test here watches the difference between that and
// the things that only look like it: the return of the main shell, a
// signal that was sent, a pipe that reached its end, a timeout that
// expired and a cgroup whose process list happened to be empty.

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

// stageGatedWaiter ends a gated helper when the proof asks for its exit.
//
// The proof is the reap of the init, so the child ends while the proof
// waits: the first ask opens the gate, the read of the shell returns and
// the reap that follows is what the proof sees. The gate is opened once,
// and a later ask is answered by the kept result of the command's wait.
type stageGatedWaiter struct {
	gate    *os.File
	opened  sync.Once
	failure error
	waiter  *commandWaiter
}

// newStageGatedWaiter takes the wait of a run over a gated helper.
func newStageGatedWaiter(helper *stageGatedHelper) *stageGatedWaiter {
	return &stageGatedWaiter{gate: helper.gate, waiter: newCommandWaiter(helper.command)}
}

// await opens the gate and waits for the command.
func (w *stageGatedWaiter) await() (stageExit, error) {
	w.opened.Do(func() {
		_, writeErr := w.gate.Write([]byte("\n"))
		closeErr := w.gate.Close()
		if writeErr != nil {
			w.failure = writeErr
			return
		}
		w.failure = closeErr
	})
	if w.failure != nil {
		return stageExit{}, fmt.Errorf("the gate of the child cannot be opened: %w", w.failure)
	}
	return w.waiter.await()
}

// stageRunOverGatedChild binds a run to a child that is alive at the
// bind and ends only when the proof waits for it.
//
// The child is a gated helper, a shell that reads one line from a pipe
// whose write end is held here. It cannot end before the bind and
// nothing reaps it early, so the bind never races its exit. The waiter
// of the run owns the wait, so the child is only killed here, and its
// gate is closed through the same guard as the waiter so the cleanup
// never races it.
func stageRunOverGatedChild(t *testing.T, scope StageScope, launch string, cgroup CgroupIdentity) (*StageRun, InitIdentity) {
	t.Helper()
	child, err := startStageGatedHelper()
	if err != nil {
		t.Fatalf("the child cannot be started: %v", err)
	}
	waiter := newStageGatedWaiter(child)
	t.Cleanup(func() {
		child.kill()
		waiter.opened.Do(func() { _ = waiter.gate.Close() })
		_, _ = waiter.waiter.await()
	})
	init, err := readInitIdentity(child.pid())
	if err != nil {
		t.Fatalf("the identity of the child cannot be read: %v", err)
	}
	run, err := NewStageRun(scope, launch, "nonce-"+launch, init, cgroup, waiter)
	if err != nil {
		t.Fatalf("the run cannot be bound: %v", err)
	}
	return run, init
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

// stageProofGrace is the time a proof gets to arrive on its own. A
// proof that arrives inside it was granted while the init of the
// namespace was still alive, and the writers inside it were still
// there.
const stageProofGrace = 150 * time.Millisecond

// stageProofOutcome is what the proof reported.
type stageProofOutcome struct {
	seal ProducerSeal
	err  error
}

// stageWaitWriterAct waits until the writer has written into the stage
// or is gone. It reports whether the writer wrote.
func stageWaitWriterAct(sentinel string, pidfd int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(sentinel); err == nil {
			return true
		}
		if stagePidfdTerminal(pidfd) {
			return false
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestStopReapsDetachedGrandchild checks that the proof ends a writer
// that left the session of the command.
//
// The init holds the command and a writer that forked twice and left
// the session. The writer holds a descriptor of the stage and does
// nothing until the test says the proof is granted; if it is still
// alive then, it writes into the stage and the test sees it.
//
// The proof is the reap of the init, so the writer is gone before the
// first read of the stage.
func TestStopReapsDetachedGrandchild(t *testing.T) {
	fixture := stageFixtureFor(t)
	stageRequireConfinement(t, fixture.base)
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("the test executable cannot be named: %v", err)
	}
	// Inside the stage the workspace path names the copy, so the
	// announcement and the gates are written into the copy and the host
	// watches them there.
	announce := filepath.Join(fixture.live, "writer.pid")
	commandGate := filepath.Join(fixture.live, "command.gate")
	actGate := filepath.Join(fixture.live, "act.gate")
	initGate := filepath.Join(fixture.live, "init.gate")
	hostAnnounce := filepath.Join(fixture.copyTree, "writer.pid")
	hostCommandGate := filepath.Join(fixture.copyTree, "command.gate")
	hostActGate := filepath.Join(fixture.copyTree, "act.gate")
	hostInitGate := filepath.Join(fixture.copyTree, "init.gate")
	sentinel := filepath.Join(fixture.copyTree, "data.txt.writer")
	probe, err := json.Marshal(stageProbe{Ops: []stageProbeOp{{
		Kind:     "detach",
		Path:     filepath.Join(fixture.live, "data.txt"),
		Announce: announce,
		Gate:     commandGate,
		ActGate:  actGate,
		InitGate: initGate,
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
	t.Cleanup(func() { launcher.command.Process.Kill() })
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
	t.Cleanup(func() { syscall.Kill(writer, syscall.SIGKILL) })
	if stagePidfdTerminal(descriptor) {
		t.Fatalf("the writer %d is already gone before the command ended", writer)
	}
	// The command returns. The init of the namespace stays alive, so a
	// writer inside it is still there.
	if err := os.WriteFile(hostCommandGate, []byte("go"), 0o600); err != nil {
		t.Fatalf("the gate of the command cannot be written: %v", err)
	}
	// The proof is asked for. It may only be granted once the init is
	// reaped.
	proof := make(chan stageProofOutcome, 1)
	go func() {
		seal, err := run.ProveStopped(context.Background())
		proof <- stageProofOutcome{seal: seal, err: err}
	}()
	granted := false
	var outcome stageProofOutcome
	select {
	case outcome = <-proof:
		granted = true
	case <-time.After(stageProofGrace):
	}
	if !granted {
		// The proof waits for the reap of the init, so the init is let
		// to exit.
		if err := os.WriteFile(hostInitGate, []byte("go"), 0o600); err != nil {
			t.Fatalf("the gate of the init cannot be written: %v", err)
		}
		outcome = <-proof
	}
	if outcome.err != nil {
		t.Fatalf("the stop proof failed: %v", outcome.err)
	}
	if outcome.seal.Result() != ProducerResultClean {
		t.Fatalf("the seal carries the result %q, want %q", outcome.seal.Result(), ProducerResultClean)
	}
	// The proof is the reap of the init, so the process of the init is
	// gone when the proof arrives. A signal that was sent is not a
	// reap, and the check comes before anything else, because a reap
	// that follows the proof a moment later is already too late.
	var problems []string
	if _, err := os.Stat(fmt.Sprintf("/proc/%d", init.PID)); err == nil {
		problems = append(problems, fmt.Sprintf("the init %d was not reaped when the proof was granted", init.PID))
	}
	// The proof is granted. A writer that is still alive may now write
	// into the stage.
	if err := os.WriteFile(hostActGate, []byte("act"), 0o600); err != nil {
		t.Fatalf("the gate of the writer cannot be written: %v", err)
	}
	acted := stageWaitWriterAct(sentinel, descriptor, 500*time.Millisecond)
	// The pidfd of the writer has to be terminal before the first read
	// of the stage, so the writer may not touch the stage any more.
	if !stageWaitPidfdTerminal(descriptor, 5*time.Second) {
		problems = append(problems, fmt.Sprintf("the writer %d is still alive after the proof", writer))
	}
	if acted {
		problems = append(problems, "the writer wrote into the stage after the proof")
	}
	content, err := os.ReadFile(filepath.Join(fixture.copyTree, "data.txt"))
	if err != nil {
		t.Fatalf("the stage cannot be read: %v", err)
	}
	if string(content) != "staged bytes" {
		problems = append(problems, fmt.Sprintf("the stage holds %q, want the staged bytes", content))
	}
	if len(problems) > 0 {
		t.Fatalf("the stop proof did not hold: %s", strings.Join(problems, "; "))
	}
}

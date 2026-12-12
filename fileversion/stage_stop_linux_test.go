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

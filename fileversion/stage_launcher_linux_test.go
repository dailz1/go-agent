//go:build linux && amd64

package fileversion

// This file holds the tests of the one-operation trusted launcher.
//
// The launcher is a process of its own. It owns the wait and the pidfd
// of the run, it holds nothing but the control endpoint and the wait
// receipt, and it outlives the supervisor that made it.

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stageLauncherFixture prepares a launcher of one operation. The
// command waits for a gate, so the run is still there when the test
// wants it to be.
func stageLauncherFixture(t *testing.T) (LauncherSpec, *stageFixture) {
	t.Helper()
	fixture := stageFixtureFor(t)
	stageRequireConfinement(t, fixture.base)
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("the test executable cannot be named: %v", err)
	}
	probe, err := json.Marshal(stageProbe{Ops: []stageProbeOp{{
		Kind: "wait",
		Gate: filepath.Join(fixture.live, "launcher.gate"),
	}}})
	if err != nil {
		t.Fatalf("the probe cannot be written: %v", err)
	}
	scope := StageScope{
		Operation: OperationID("op:stage-launcher"),
		Copy:      CopyState{CopyID: "copy-1", RegistrationID: "registration-1", Generation: 1},
		Root:      fixture.base,
	}
	spec := LauncherSpec{
		HostProgram: executable,
		HostArgs:    []string{"-test.run=^TestStageNoSuchTest$"},
		Scope:       scope,
		Confine: ConfineRequest{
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
		},
		ControlDir: filepath.Join(fixture.base, "control"),
		LaunchID:   "launch-launcher",
		Seat:       "seat-1",
		Nonce:      "nonce-launcher",
		ServiceUID: os.Getuid(),
		SlotPath:   fixture.copyTree,
		SlotDevice: 1,
		SlotInode:  1,
	}
	return spec, fixture
}

// TestLauncherSurvivesSupervisorLoss checks that the launcher outlives
// the supervisor that made it.
//
// The supervisor loses the control endpoint, and the launcher closes the
// admission, stops the run, reaps it and syncs a bound receipt.
func TestLauncherSurvivesSupervisorLoss(t *testing.T) {
	spec, _ := stageLauncherFixture(t)
	launcher, err := StartLauncher(spec)
	if err != nil {
		t.Fatalf("the launcher cannot be started: %v", err)
	}
	defer launcher.Close()
	ctx := context.Background()
	if err := launcher.AwaitReady(ctx); err != nil {
		t.Fatalf("the launcher did not report a ready root: %v", err)
	}
	if err := launcher.Release(ctx); err != nil {
		t.Fatalf("the command cannot be released: %v", err)
	}
	ledger, err := NewStageLedger(spec.ControlDir, spec.Scope)
	if err != nil {
		t.Fatalf("the ledger cannot be created: %v", err)
	}
	arm, found, err := ledger.ReadArm(spec.LaunchID)
	if err != nil {
		t.Fatalf("the arming cannot be read: %v", err)
	}
	if !found {
		t.Fatal("the launcher armed nothing")
	}
	if arm.Nonce != spec.Nonce {
		t.Fatalf("the arming carries the nonce %q, want %q", arm.Nonce, spec.Nonce)
	}
	if arm.InitPID <= 0 || arm.LaunchTick == 0 || arm.BootID == "" || arm.NamespaceID == 0 {
		t.Fatalf("the arming carries no identity of the init: %+v", arm)
	}
	if err := launcher.Disconnect(); err != nil {
		t.Fatalf("the control endpoint cannot be closed: %v", err)
	}
	receipt := stageWaitForReceipt(t, ledger, spec.LaunchID)
	if receipt.LaunchID != spec.LaunchID || receipt.Nonce != spec.Nonce {
		t.Fatalf("the receipt is not bound to the launch: %+v", receipt)
	}
	if receipt.InitPID != arm.InitPID || receipt.LaunchTick != arm.LaunchTick {
		t.Fatalf("the receipt does not name the init that was armed: %+v", receipt)
	}
	if receipt.Result == ProducerResultClean {
		t.Fatalf("the receipt of a killed run carries the result %q", receipt.Result)
	}
	if _, found, err := ledger.ReadReceipt(spec.LaunchID); err != nil || !found {
		t.Fatalf("the receipt was not synced: %v", err)
	}
}

// stageWaitForReceipt waits for the receipt of a launch to be synced.
func stageWaitForReceipt(t *testing.T, ledger *StageLedger, launchID string) WaitReceipt {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		receipt, found, err := ledger.ReadReceipt(launchID)
		if err != nil {
			t.Fatalf("the receipt cannot be read: %v", err)
		}
		if found {
			return receipt
		}
		if time.Now().After(deadline) {
			t.Fatal("the launcher synced no receipt")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestLauncherRefusesForeignNonceAndSecondPayload checks that the
// control endpoint of the launcher admits only its own supervisor.
//
// A command with another nonce is refused, and the gate opens once: a
// second release does not start a second payload.
func TestLauncherRefusesForeignNonceAndSecondPayload(t *testing.T) {
	spec, _ := stageLauncherFixture(t)
	launcher, err := StartLauncher(spec)
	if err != nil {
		t.Fatalf("the launcher cannot be started: %v", err)
	}
	defer launcher.Close()
	// The supervisor goes away before the launcher is closed, so the
	// launcher stops the run instead of waiting for it.
	defer launcher.Disconnect()
	ctx := context.Background()
	if err := launcher.AwaitReady(ctx); err != nil {
		t.Fatalf("the launcher did not report a ready root: %v", err)
	}
	connection, err := net.Dial("unix", launcher.ControlPath())
	if err != nil {
		t.Fatalf("the control endpoint cannot be reached: %v", err)
	}
	defer connection.Close()
	if _, err := connection.Write([]byte("RELEASE another-nonce\n")); err != nil {
		t.Fatalf("the command cannot be sent: %v", err)
	}
	buffer := make([]byte, 256)
	count, err := connection.Read(buffer)
	if err != nil {
		t.Fatalf("the launcher did not answer: %v", err)
	}
	answer := strings.TrimSpace(string(buffer[:count]))
	if !strings.HasPrefix(answer, launcherReportFailed) {
		t.Fatalf("the launcher answered %q to a command with a foreign nonce", answer)
	}
	if err := launcher.Release(ctx); err != nil {
		t.Fatalf("the command cannot be released: %v", err)
	}
	if err := launcher.Release(ctx); err == nil {
		t.Fatal("the launcher released the command twice")
	}
}

// TestLauncherEnrollsBeforeTheGate checks that the init is enrolled in
// the leaf before the command may start.
//
// A command that starts outside the leaf would leave a writer the leaf
// does not cover.
func TestLauncherEnrollsBeforeTheGate(t *testing.T) {
	root, err := stageCgroupRootOf()
	if err != nil {
		if os.Getenv("FILEVERSION_CERTIFY") == "1" {
			t.Fatalf("the certified run has no cgroup v2 hierarchy: %v", err)
		}
		t.Skipf("this machine has no cgroup v2 hierarchy: %v", err)
	}
	spec, _ := stageLauncherFixture(t)
	leaf, err := newCgroupLeaf(root)
	if err != nil {
		if os.Getenv("FILEVERSION_CERTIFY") == "1" {
			t.Fatalf("the certified run cannot delegate a cgroup: %v", err)
		}
		t.Skipf("this machine cannot delegate a cgroup: %v", err)
	}
	defer removeCgroupLeaf(leaf)
	spec.Cgroup = leaf.Path
	launcher, err := StartLauncher(spec)
	if err != nil {
		t.Fatalf("the launcher cannot be started: %v", err)
	}
	defer launcher.Close()
	ctx := context.Background()
	if err := launcher.AwaitReady(ctx); err != nil {
		t.Fatalf("the launcher did not report a ready root: %v", err)
	}
	ledger, err := NewStageLedger(spec.ControlDir, spec.Scope)
	if err != nil {
		t.Fatalf("the ledger cannot be created: %v", err)
	}
	arm, found, err := ledger.ReadArm(spec.LaunchID)
	if err != nil || !found {
		t.Fatalf("the arming cannot be read: %v", err)
	}
	members, err := cgroupMembers(leaf.Path)
	if err != nil {
		t.Fatalf("the process list of the leaf cannot be read: %v", err)
	}
	found2 := false
	for _, member := range members {
		if member == arm.InitPID {
			found2 = true
		}
	}
	if !found2 {
		t.Fatalf("the init %d is not in the leaf before the command starts: %v", arm.InitPID, members)
	}
	if err := launcher.Release(ctx); err != nil {
		t.Fatalf("the command cannot be released: %v", err)
	}
	launcher.Disconnect()
}

// TestTakeoverStates checks the rules a successor applies to an
// operation whose supervisor died.
func TestTakeoverStates(t *testing.T) {
	scope := StageScope{
		Operation: OperationID("op:stage-takeover"),
		Copy:      CopyState{CopyID: "copy-1", RegistrationID: "registration-1", Generation: 1},
		Root:      "/tmp/takeover",
	}
	directory := t.TempDir()
	ledger, err := NewStageLedger(filepath.Join(directory, "ledger"), scope)
	if err != nil {
		t.Fatalf("the ledger cannot be created: %v", err)
	}
	launch := "launch-takeover"
	arm := ArmRecord{
		LaunchID:    launch,
		Operation:   scope.Operation,
		Seat:        "seat-1",
		Generation:  scope.Copy.Generation,
		Nonce:       "nonce-takeover",
		HostTGID:    os.Getpid(),
		InitPID:     os.Getpid(),
		LaunchTick:  42,
		BootID:      "boot-1",
		NamespaceID: 7,
		SlotPath:    scope.Root,
		SlotDevice:  1,
		SlotInode:   1,
		WrittenUnix: time.Now().UnixNano(),
	}
	state, err := ledger.Takeover(launch, TakeoverFacts{BootID: "boot-1"})
	if err != nil {
		t.Fatalf("the takeover failed: %v", err)
	}
	if state.State != StateNotStarted {
		t.Fatalf("the takeover of an operation that armed nothing reports %q", state.State)
	}
	if err := ledger.WriteArm(arm); err != nil {
		t.Fatalf("the arming cannot be written: %v", err)
	}
	state, err = ledger.Takeover(launch, TakeoverFacts{BootID: "boot-1"})
	if err != nil {
		t.Fatalf("the takeover failed: %v", err)
	}
	if state.State != StateArmed || state.AutoImport {
		t.Fatalf("the takeover of an armed operation reports %+v", state)
	}
	state, err = ledger.Takeover(launch, TakeoverFacts{BootID: "boot-1", LauncherAlive: true})
	if err != nil {
		t.Fatalf("the takeover failed: %v", err)
	}
	if state.State != StateArmed {
		t.Fatalf("the takeover with a living launcher reports %+v", state)
	}
	state, err = ledger.Takeover(launch, TakeoverFacts{BootID: "boot-2"})
	if err != nil {
		t.Fatalf("the takeover failed: %v", err)
	}
	if state.State != StateStopObserved || !state.SalvageOnly || state.AutoImport {
		t.Fatalf("the takeover after another boot reports %+v", state)
	}
	if err := ledger.WriteReceipt(WaitReceipt{
		LaunchID:    launch,
		Operation:   scope.Operation,
		Nonce:       arm.Nonce,
		InitPID:     arm.InitPID,
		LaunchTick:  arm.LaunchTick,
		ExitCode:    0,
		Result:      ProducerResultClean,
		WrittenUnix: time.Now().UnixNano(),
	}); err != nil {
		t.Fatalf("the receipt cannot be written: %v", err)
	}
	state, err = ledger.Takeover(launch, TakeoverFacts{BootID: "boot-1", ReceiptSynced: true})
	if err != nil {
		t.Fatalf("the takeover failed: %v", err)
	}
	if state.State != StateProducerSealed {
		t.Fatalf("the takeover with a synced receipt reports %+v", state)
	}
}

// TestLauncherWaitGuardRefusesTheProjectLock checks that a launcher is
// never waited for while the project lock is held.
func TestLauncherWaitGuardRefusesTheProjectLock(t *testing.T) {
	guard := &LauncherWaitGuard{}
	guard.Hold()
	if err := guard.WaitFor(func() error { return nil }); !errors.Is(err, ErrLockOrder) {
		t.Fatalf("the wait under the project lock returned %v, want ErrLockOrder", err)
	}
	guard.Release()
	if err := guard.WaitFor(func() error { return nil }); err != nil {
		t.Fatalf("the wait outside the project lock returned %v", err)
	}
}

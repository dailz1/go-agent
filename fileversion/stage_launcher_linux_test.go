//go:build linux && amd64

package fileversion

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// This file holds the tests of the one-operation trusted launcher.
//
// The launcher is a process of its own. It owns the wait and the pidfd
// of the run, it holds nothing but the control endpoint and the wait
// receipt, and it outlives the supervisor that made it.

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

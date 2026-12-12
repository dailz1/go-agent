//go:build linux && amd64

package fileversion

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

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

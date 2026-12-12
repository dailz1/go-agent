//go:build linux && amd64

package fileversion

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// This file holds the tests of the durable boundaries of a confined
// operation and of the rules a successor applies when the supervisor
// that made them is gone.
//
// The boundaries are: the intent, the allocation of the slot, the clone
// of the command, the arming, the release of the command, the write
// itself, the reap of the init, the receipt of the wait and the
// cleanup. A crash at each of them leaves the operation in a state the
// successor knows how to read.

// stageTakeoverScope returns the scope of the takeover tests.
func stageTakeoverScope(t *testing.T) StageScope {
	t.Helper()
	return StageScope{
		Operation: OperationID("op:stage-crash"),
		Copy:      CopyState{CopyID: "copy-1", RegistrationID: "registration-1", Generation: 2},
		Root:      filepath.Join(t.TempDir(), "root"),
	}
}

// stageTakeoverArm returns the arming of a launch.
func stageTakeoverArm(scope StageScope, launch string) ArmRecord {
	return ArmRecord{
		LaunchID:    launch,
		Operation:   scope.Operation,
		Seat:        "seat-1",
		Generation:  scope.Copy.Generation,
		Nonce:       "nonce-" + launch,
		HostTGID:    os.Getpid(),
		InitPID:     os.Getpid(),
		LaunchTick:  4242,
		BootID:      "boot-1",
		NamespaceID: 99,
		SlotPath:    scope.Root,
		SlotDevice:  1,
		SlotInode:   1,
		WrittenUnix: time.Now().UnixNano(),
	}
}

// stageArmingCount counts the armings the ledger holds.
func stageArmingCount(t *testing.T, ledger *StageLedger) int {
	t.Helper()
	entries, err := os.ReadDir(ledger.Dir)
	if err != nil {
		t.Fatalf("the ledger cannot be read: %v", err)
	}
	count := 0
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".armed.json") {
			count++
		}
	}
	return count
}

// TestCrashCutsAndPIDReuse checks the state of an operation after a
// crash at each of its durable boundaries.
//
// A successor may only act on what it established itself, so a crash
// never leaves an operation in a state that permits a second payload or
// an automatic import.
func TestCrashCutsAndPIDReuse(t *testing.T) {
	scope := stageTakeoverScope(t)
	launch := "launch-crash"

	cases := []struct {
		name    string
		prepare func(t *testing.T, ledger *StageLedger, arm ArmRecord)
		facts   TakeoverFacts
		want    string
	}{
		{
			name:    "the intent",
			prepare: func(t *testing.T, ledger *StageLedger, arm ArmRecord) {},
			facts:   TakeoverFacts{BootID: "boot-1"},
			want:    StateNotStarted,
		},
		{
			name: "the allocation of the slot",
			prepare: func(t *testing.T, ledger *StageLedger, arm ArmRecord) {
				marker := filepath.Join(ledger.Dir, launch+".slot")
				if err := os.WriteFile(marker, []byte("allocated"), 0o600); err != nil {
					t.Fatalf("the allocation cannot be written: %v", err)
				}
			},
			facts: TakeoverFacts{BootID: "boot-1"},
			want:  StateNotStarted,
		},
		{
			name: "after the clone before the process number was recorded",
			prepare: func(t *testing.T, ledger *StageLedger, arm ArmRecord) {
			},
			facts: TakeoverFacts{BootID: "boot-1", LauncherAlive: true},
			want:  StateArmed,
		},
		{
			name: "after the arming before the command started",
			prepare: func(t *testing.T, ledger *StageLedger, arm ArmRecord) {
				if err := ledger.WriteArm(arm); err != nil {
					t.Fatalf("the arming cannot be written: %v", err)
				}
			},
			facts: TakeoverFacts{BootID: "boot-1", LauncherAlive: true},
			want:  StateArmed,
		},
		{
			name: "after the arming and after the command started",
			prepare: func(t *testing.T, ledger *StageLedger, arm ArmRecord) {
				if err := ledger.WriteArm(arm); err != nil {
					t.Fatalf("the arming cannot be written: %v", err)
				}
			},
			facts: TakeoverFacts{BootID: "boot-1", LauncherAlive: true},
			want:  StateArmed,
		},
		{
			name: "during an active write",
			prepare: func(t *testing.T, ledger *StageLedger, arm ArmRecord) {
				if err := ledger.WriteArm(arm); err != nil {
					t.Fatalf("the arming cannot be written: %v", err)
				}
			},
			facts: TakeoverFacts{BootID: "boot-1"},
			want:  StateArmed,
		},
		{
			name: "after the reap before the receipt",
			prepare: func(t *testing.T, ledger *StageLedger, arm ArmRecord) {
				if err := ledger.WriteArm(arm); err != nil {
					t.Fatalf("the arming cannot be written: %v", err)
				}
			},
			facts: TakeoverFacts{BootID: "boot-1"},
			want:  StateArmed,
		},
		{
			name: "after the receipt",
			prepare: func(t *testing.T, ledger *StageLedger, arm ArmRecord) {
				if err := ledger.WriteArm(arm); err != nil {
					t.Fatalf("the arming cannot be written: %v", err)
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
			},
			facts: TakeoverFacts{BootID: "boot-1", ReceiptSynced: true},
			want:  StateProducerSealed,
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			ledger, err := NewStageLedger(filepath.Join(t.TempDir(), "ledger"), scope)
			if err != nil {
				t.Fatalf("the ledger cannot be created: %v", err)
			}
			arm := stageTakeoverArm(scope, launch)
			test.prepare(t, ledger, arm)
			before := stageArmingCount(t, ledger)
			state, err := ledger.Takeover(launch, test.facts)
			if err != nil {
				t.Fatalf("the takeover failed: %v", err)
			}
			if state.State != test.want {
				t.Fatalf("the takeover reports the state %q, want %q (%s)", state.State, test.want, state.Reason)
			}
			if state.AutoImport {
				t.Fatal("the takeover allows an automatic import of an operation that was not settled")
			}
			if after := stageArmingCount(t, ledger); after != before {
				t.Fatalf("the takeover armed %d more launches", after-before)
			}
		})
	}

	t.Run("a reused process number proves nothing", func(t *testing.T) {
		ledger, err := NewStageLedger(filepath.Join(t.TempDir(), "ledger"), scope)
		if err != nil {
			t.Fatalf("the ledger cannot be created: %v", err)
		}
		arm := stageTakeoverArm(scope, launch)
		arm.InitPID = os.Getpid()
		arm.LaunchTick = 1
		arm.BootID = "boot-1"
		if err := ledger.WriteArm(arm); err != nil {
			t.Fatalf("the arming cannot be written: %v", err)
		}
		state, err := ledger.Takeover(launch, TakeoverFacts{BootID: "boot-1", PidfdTerminal: true})
		if err != nil {
			t.Fatalf("the takeover failed: %v", err)
		}
		if state.State != StateArmed {
			t.Fatalf("the takeover of a reused process number reports %+v", state)
		}
	})

	t.Run("a missing leaf proves nothing", func(t *testing.T) {
		ledger, err := NewStageLedger(filepath.Join(t.TempDir(), "ledger"), scope)
		if err != nil {
			t.Fatalf("the ledger cannot be created: %v", err)
		}
		arm := stageTakeoverArm(scope, launch)
		arm.CgroupPath = filepath.Join(t.TempDir(), "leaf-that-is-not-there")
		if err := ledger.WriteArm(arm); err != nil {
			t.Fatalf("the arming cannot be written: %v", err)
		}
		state, err := ledger.Takeover(launch, TakeoverFacts{BootID: "boot-1", CgroupEmpty: true})
		if err != nil {
			t.Fatalf("the takeover failed: %v", err)
		}
		if state.State != StateArmed {
			t.Fatalf("the takeover of a missing leaf reports %+v", state)
		}
	})

	t.Run("the cleanup before the terminal disposition is refused", func(t *testing.T) {
		slot := t.TempDir()
		identity, err := observeStageSlot(slot)
		if err != nil {
			t.Fatalf("the slot cannot be examined: %v", err)
		}
		err = CleanupSlot(CleanupRequest{
			Scope:  scope,
			Slot:   identity,
			Cgroup: CgroupIdentity{},
		})
		if err == nil {
			t.Fatal("the cleanup of a slot without a stop proof was accepted")
		}
	})
}

//go:build linux && amd64

package fileversion

// This file holds the tests of the durable boundaries of a confined
// operation and of the rules a successor applies when the supervisor
// that made them is gone.
//
// The boundaries are: the intent, the allocation of the slot, the clone
// of the command, the arming, the release of the command, the write
// itself, the reap of the init, the receipt of the wait and the
// cleanup. A crash at each of them leaves the operation in a state the
// successor knows how to read.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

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

// TestImportableSealOnlyAfterSlotSync checks that the seal of an
// importable slot may only be written after the slot was synced.
func TestImportableSealOnlyAfterSlotSync(t *testing.T) {
	scope := stageTakeoverScope(t)
	ledger, err := NewStageLedger(filepath.Join(t.TempDir(), "ledger"), scope)
	if err != nil {
		t.Fatalf("the ledger cannot be created: %v", err)
	}
	slot := t.TempDir()
	if err := os.WriteFile(filepath.Join(slot, "candidate.txt"), []byte("the candidate"), 0o600); err != nil {
		t.Fatalf("the candidate cannot be written: %v", err)
	}
	device, inode, err := stageSlotIdentityOf(slot)
	if err != nil {
		t.Fatalf("the identity of the slot cannot be read: %v", err)
	}
	digest, entries, err := stageSlotDigest(slot)
	if err != nil {
		t.Fatalf("the digest of the slot cannot be computed: %v", err)
	}
	if entries != 1 {
		t.Fatalf("the slot holds %d entries, want 1", entries)
	}
	seal := ImportableSeal{
		Operation:  scope.Operation,
		SealID:     "seal-importable",
		SlotPath:   slot,
		SlotDevice: device,
		SlotInode:  inode,
	}
	if err := ledger.WriteImportableSeal(seal); err == nil {
		t.Fatal("the seal of an unsynced slot was accepted")
	}
	if err := ledger.SealImportable(seal, slot, digest); err != nil {
		t.Fatalf("the seal of a synced slot was refused: %v", err)
	}
	stored, found, err := ledger.ReadImportableSeal(seal.SealID)
	if err != nil || !found {
		t.Fatalf("the seal cannot be read: %v", err)
	}
	if !stored.Synced || stored.Digest != digest || stored.Entries != entries {
		t.Fatalf("the seal carries %+v, want the synced digest %q", stored, digest)
	}
	// A slot that lost its content is not the sealed slot.
	if err := os.Remove(filepath.Join(slot, "candidate.txt")); err != nil {
		t.Fatalf("the candidate cannot be removed: %v", err)
	}
	if err := ledger.SealImportable(seal, slot, digest); err == nil {
		t.Fatal("a slot that lost its content was sealed again")
	}
}

// TestAutoImportNeedsStopCleanResultAndSeal checks that an automatic
// import needs all three facts.
//
// A run that stopped but whose result was lost keeps its candidate for
// an explicit decision.
func TestAutoImportNeedsStopCleanResultAndSeal(t *testing.T) {
	scope := stageTakeoverScope(t)
	ledger, err := NewStageLedger(filepath.Join(t.TempDir(), "ledger"), scope)
	if err != nil {
		t.Fatalf("the ledger cannot be created: %v", err)
	}
	launch := "launch-import"
	arm := stageTakeoverArm(scope, launch)
	if err := ledger.WriteArm(arm); err != nil {
		t.Fatalf("the arming cannot be written: %v", err)
	}
	if err := ledger.WriteReceipt(WaitReceipt{
		LaunchID:    launch,
		Operation:   scope.Operation,
		Nonce:       arm.Nonce,
		InitPID:     arm.InitPID,
		LaunchTick:  arm.LaunchTick,
		ExitCode:    -1,
		Signaled:    true,
		Result:      ProducerResultObservationLost,
		WrittenUnix: time.Now().UnixNano(),
	}); err != nil {
		t.Fatalf("the receipt cannot be written: %v", err)
	}
	state, err := ledger.Takeover(launch, TakeoverFacts{BootID: "boot-1", ReceiptSynced: true})
	if err != nil {
		t.Fatalf("the takeover failed: %v", err)
	}
	if state.AutoImport {
		t.Fatalf("the takeover allows an automatic import of a run whose result was lost: %+v", state)
	}
	allowed, reason := AutoImportAllowed(Evidence{StopProven: true, CleanResult: false, ImportableSeal: true})
	if allowed {
		t.Fatal("the gate allows an automatic import without the clean result")
	}
	if reason == "" {
		t.Fatal("the gate explains nothing")
	}
	allowed, _ = AutoImportAllowed(Evidence{StopProven: true, CleanResult: true, ImportableSeal: false})
	if allowed {
		t.Fatal("the gate allows an automatic import without the importable seal")
	}
	allowed, _ = AutoImportAllowed(Evidence{StopProven: false, CleanResult: true, ImportableSeal: true})
	if allowed {
		t.Fatal("the gate allows an automatic import without the stop proof")
	}
	allowed, _ = AutoImportAllowed(Evidence{StopProven: true, CleanResult: true, ImportableSeal: true})
	if !allowed {
		t.Fatal("the gate refuses an import that has all three facts")
	}
}

// TestPowerCutAndRecoveryReserve checks that the bytes of a slot are
// only evidence once they are synced.
//
// The model of task 14 is used: a file whose bytes were written and
// synced, but whose name was never synced in its parent directory, is
// gone after the cut. The recovery reservation is only released with
// the terminal disposition.
func TestPowerCutAndRecoveryReserve(t *testing.T) {
	universe := t.TempDir()
	model := newModelFS(t, universe)
	slot := filepath.Join(universe, "slot")
	if err := model.Mkdir(slot, 0o700); err != nil {
		t.Fatalf("the slot cannot be created: %v", err)
	}
	syncModelDir(t, model, slot)
	// The name of the slot is synced, so the slot itself survives the
	// cut. The name of the candidate inside it is not.
	syncModelDir(t, model, universe)
	candidate := filepath.Join(slot, "candidate.txt")
	file, err := model.OpenFile(candidate, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("the candidate cannot be created: %v", err)
	}
	if _, err := file.WriteAt([]byte("the candidate"), 0); err != nil {
		t.Fatalf("the candidate cannot be written: %v", err)
	}
	if err := file.Sync(); err != nil {
		t.Fatalf("the candidate cannot be synced: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("the candidate cannot be closed: %v", err)
	}
	// The bytes of the candidate are synced, but the name of the
	// candidate was never synced in the directory that holds it.
	digest, entries, err := stageSlotDigest(slot)
	if err != nil {
		t.Fatalf("the digest of the slot cannot be computed: %v", err)
	}
	if entries != 1 {
		t.Fatalf("the slot holds %d entries, want 1", entries)
	}
	model.crash()
	if _, err := os.Stat(candidate); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the candidate survived the cut: %v", err)
	}
	scope := stageTakeoverScope(t)
	ledger, err := NewStageLedger(filepath.Join(universe, "ledger"), scope)
	if err != nil {
		t.Fatalf("the ledger cannot be created: %v", err)
	}
	device, inode, err := stageSlotIdentityOf(slot)
	if err != nil {
		t.Fatalf("the identity of the slot cannot be read: %v", err)
	}
	seal := ImportableSeal{
		Operation:  scope.Operation,
		SealID:     "seal-power",
		SlotPath:   slot,
		SlotDevice: device,
		SlotInode:  inode,
	}
	if err := ledger.SealImportable(seal, slot, digest); err == nil {
		t.Fatal("a slot that lost its content was sealed")
	}
	if _, found, err := ledger.ReadImportableSeal(seal.SealID); err != nil {
		t.Fatalf("the seal cannot be read: %v", err)
	} else if found {
		t.Fatal("the ledger holds the seal of a slot that lost its content")
	}

	// The recovery reservation belongs to the operation until the
	// terminal disposition is synced, and a pending operation keeps it.
	released := 0
	identity, err := observeStageSlot(slot)
	if err != nil {
		t.Fatalf("the slot cannot be examined: %v", err)
	}
	err = CleanupSlot(CleanupRequest{
		Scope:  scope,
		Slot:   identity,
		Cgroup: CgroupIdentity{},
		ReleaseReservation: func() error {
			released++
			return nil
		},
	})
	if err == nil {
		t.Fatal("the cleanup of a slot without a stop proof was accepted")
	}
	if released != 0 {
		t.Fatalf("the recovery reservation was released %d times before the terminal disposition", released)
	}
	stop, err := NewOperationStop(scope, StopProof{
		Stop: StopEvidence{
			Method:          stopMethodInitReap,
			OperationID:     scope.Operation,
			Copy:            scope.Copy,
			ExecutionDomain: "domain-1",
			ArmID:           "arm-1",
		},
		Disposition:      DispositionNeverStarted,
		SealID:           "seal-power",
		LastWriteOrdinal: 0,
	})
	if err != nil {
		t.Fatalf("the stop proof cannot be built: %v", err)
	}
	disposition, err := NewDisposition(scope, DispositionNeverStarted, "seal-power", 0)
	if err != nil {
		t.Fatalf("the disposition cannot be built: %v", err)
	}
	if err := CleanupSlot(CleanupRequest{
		Scope:       scope,
		Slot:        identity,
		Stop:        stop,
		Cgroup:      CgroupIdentity{},
		Disposition: disposition,
		ReleaseReservation: func() error {
			released++
			return nil
		},
	}); err != nil {
		t.Fatalf("the cleanup of a settled slot failed: %v", err)
	}
	if released != 1 {
		t.Fatalf("the recovery reservation was released %d times, want 1", released)
	}
	_ = context.Background()
}

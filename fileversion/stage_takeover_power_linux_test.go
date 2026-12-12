//go:build linux && amd64

package fileversion

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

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

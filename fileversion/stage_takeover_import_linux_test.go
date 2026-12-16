//go:build linux && amd64

package fileversion

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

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

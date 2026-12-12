//go:build linux && amd64

package fileversion

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The seal of the stage.
//
// The copy may only be read when the operation sealed it importable: the
// seal is written after the content of the copy and its directory chain
// are synced, and it names the identity of the copy and the digest of
// its content. A writer that touched the copy after the seal is visible.

// TestExtractionNeedsTheImportableSeal covers the seal the extraction
// asks for.
//
// Without the seal there is nothing to read, and a copy that changed
// after the seal no longer holds the content the seal names.
func TestExtractionNeedsTheImportableSeal(t *testing.T) {
	f := newCaptureFixture(t)
	tree := filepath.Join(t.TempDir(), "tree")
	made := newStageMaterialized(t, f, tree)
	seal, err := NewProducerSeal(made.scope, ProducerResultClean, "seal-1")
	requireOK(t, err)
	control := t.TempDir()
	stage := &Stage{
		scope: made.scope, mode: ModeReadOnly, tree: tree, control: control,
		repo: f.workspace, preimage: made.preimage,
	}
	if _, err := stage.ExtractPlan(t.Context(), seal); !errors.Is(err, ErrStopPending) {
		t.Fatalf("the extraction ran without the importable seal: %v", err)
	}
	ledger, err := NewStageLedger(control, made.scope)
	requireOK(t, err)
	digest, _, err := stageSlotDigest(tree)
	requireOK(t, err)
	device, inode, err := stageSlotIdentityOf(tree)
	requireOK(t, err)
	requireOK(t, ledger.SealImportable(ImportableSeal{
		Operation: made.scope.Operation, SealID: seal.SealID(),
		SlotPath: tree, SlotDevice: device, SlotInode: inode,
	}, tree, digest))
	if _, err := stage.ExtractPlan(t.Context(), seal); !errors.Is(err, ErrNoNetChange) {
		t.Fatalf("the extraction of an unchanged copy answered %v, want no net change", err)
	}
	requireOK(t, os.WriteFile(filepath.Join(tree, "a.txt"), []byte("three"), 0o644))
	_, err = stage.ExtractPlan(t.Context(), seal)
	if err == nil {
		t.Fatal("the extraction read a copy that changed after the seal")
	}
	if !strings.Contains(err.Error(), "no longer holds the sealed content") {
		t.Fatalf("the extraction refused the changed copy for the wrong reason: %v", err)
	}
}

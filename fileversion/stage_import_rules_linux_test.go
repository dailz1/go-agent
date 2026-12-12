//go:build linux && amd64

package fileversion

import (
	"os"
	"path/filepath"
	"testing"
)

// The rules of the write-back.
//
// A change of the permission bits alone is a row of the plan, and the
// plan is pinned with its record before the first live write.

// TestPermissionOnlyChangeIsImportedOrRefused covers a change of the
// permission bits alone.
//
// The comparison is over the whole entry, so a change of the mode alone
// is a row of the plan and it goes through the write service (R11).
func TestPermissionOnlyChangeIsImportedOrRefused(t *testing.T) {
	fixture := newStageImportFixture(t)
	f := fixture.f
	made, tree := fixture.stage(t)
	requireOK(t, os.Chmod(filepath.Join(tree, "a.txt"), 0o600))
	plan, rows := fixture.plan(t, made, tree)
	if len(rows) != 1 {
		t.Fatalf("the plan holds %d rows, want the permission change", len(rows))
	}
	if rows[0].DesiredF == nil || rows[0].DesiredF.Mode != 0o600 {
		t.Fatalf("the row wants %+v, want the new mode", rows[0].DesiredF)
	}
	result, err := fixture.importPlan(t, plan, rows)
	requireOK(t, err)
	if len(result.Receipts) != 1 || !result.Receipts[0].Verified() {
		t.Fatalf("the import wrote %d rows, want one verified write", len(result.Receipts))
	}
	info, err := os.Stat(filepath.Join(f.root, "a.txt"))
	requireOK(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("the live file holds the mode %o, want 0600", info.Mode().Perm())
	}
}

// TestSealedPlanPinnedBeforeFirstLiveWrite covers the pinning of the
// plan.
//
// The record that opens the write service to the rows of the plan comes
// before the first write of the operation, and the candidate objects of
// the plan are rooted by it (R7).
func TestSealedPlanPinnedBeforeFirstLiveWrite(t *testing.T) {
	fixture := newStageImportFixture(t)
	f := fixture.f
	made, tree := fixture.stage(t)
	requireOK(t, os.WriteFile(filepath.Join(tree, "a.txt"), []byte("three"), 0o644))
	plan, rows := fixture.plan(t, made, tree)
	result, err := fixture.importPlan(t, plan, rows)
	requireOK(t, err)
	if len(result.Receipts) != 1 {
		t.Fatalf("the import wrote %d rows, want one", len(result.Receipts))
	}
	var planSeq, intentSeq uint64
	operation := captureNodeOp(fixture.scope.Operation, "writeplan")
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		if record, ok := idx.ext.records[recordKey(string(operation), "write_plan")]; ok {
			planSeq = record.Seq
		}
		if stored, ok := idx.receipts[receiptKey{
			writeOpID(operation, writePurposeIntent, 1), writePurposeIntent,
		}]; ok {
			intentSeq = stored.seq
		}
		return nil
	}))
	if planSeq == 0 || intentSeq == 0 {
		t.Fatalf("the plan record is %d and the intent is %d, want both", planSeq, intentSeq)
	}
	if planSeq >= intentSeq {
		t.Fatalf("the plan was pinned at %d and the write at %d, want the plan first", planSeq, intentSeq)
	}
	// The candidate object of the plan is in the store and is reachable
	// from the record that pins it.
	candidate := rows[0].DesiredF.Blob
	if candidate == nil {
		t.Fatal("the row names no candidate object")
	}
	hash, err := parseHash(*candidate)
	requireOK(t, err)
	if _, err := os.Stat(f.store.objectPath(hash)); err != nil {
		t.Fatalf("the candidate object is not in the store: %v", err)
	}
}

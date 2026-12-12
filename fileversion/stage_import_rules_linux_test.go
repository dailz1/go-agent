//go:build linux && amd64

package fileversion

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The rules of the write-back.
//
// A change of the permission bits alone is a row of the plan, and the
// plan is pinned with its record before the first live write.

// TestPermissionOnlyChangeIsImportedOrRefused covers a change of the
// permission bits alone.
//
// The comparison is over the whole entry, so a change of the mode of an
// ordinary file is a row of the plan and it goes through the write
// service (R11). A directory is compared as well: the pre-image records
// no mode of a directory, so a directory of the copy that carries
// another mode was changed by the tool, and the plan is refused
// explicitly instead of dropping the change. A directory only the copy
// holds is a creation.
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

// TestDirectoryChangesAreNotDropped covers the directories of the copy.
//
// A directory only the copy holds is a creation, and the import creates
// it as a control step of its own. A directory whose permission bits
// changed is refused explicitly, because the pre-image records no mode
// of a directory and the write service changes no directory's mode.
func TestDirectoryChangesAreNotDropped(t *testing.T) {
	f := newCaptureFixture(t)
	node := commitNode(t, f.store, "op:node-dir", NodeRequest{
		Line: f.line, Parent: f.node,
		Changes: []Change{blobChange("sub/b.txt", "inner", 0o644)},
	})
	scope := f.scopeOf()
	preimage, err := NewPreimage(scope, node.ID, nodeTreeHash(t, f.store, node.ID))
	requireOK(t, err)
	tree := filepath.Join(t.TempDir(), "tree")
	_, err = materializePreimage(t.Context(), materializeRequest{
		scope: scope, preimage: preimage, tree: tree, repo: f.workspace,
	})
	requireOK(t, err)

	// A directory only the copy holds is a creation.
	requireOK(t, os.Mkdir(filepath.Join(tree, "fresh"), 0o755))
	plan, err := extractStagePlan(t.Context(), extractRequest{
		scope: scope, preimage: preimage, tree: tree, repo: f.workspace,
	})
	requireOK(t, err)
	rows := plan.Rows()
	if len(rows) != 1 || rows[0].Path != "fresh" {
		t.Fatalf("the plan holds %+v, want the creation of the new directory", rows)
	}
	if len(rows[0].AllowedActions) != 1 || rows[0].AllowedActions[0] != "ensureParent" {
		t.Fatalf("the row allows %v, want the control step of the directory", rows[0].AllowedActions)
	}

	// A directory whose permission bits changed is refused explicitly.
	requireOK(t, os.Chmod(filepath.Join(tree, "sub"), 0o700))
	_, err = extractStagePlan(t.Context(), extractRequest{
		scope: scope, preimage: preimage, tree: tree, repo: f.workspace,
	})
	if err == nil {
		t.Fatal("the extraction dropped the change of the permission bits of a directory")
	}
	if isNoNetChange(err) {
		t.Fatalf("the extraction answered %v, want the refusal of the change", err)
	}
	if !strings.Contains(err.Error(), "sub") {
		t.Fatalf("the refusal does not name the directory: %v", err)
	}
}

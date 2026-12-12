//go:build linux && amd64

package fileversion

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The cuts of the import.
//
// A cut before the plan is pinned writes nothing, a cut after the intent
// is durable leaves the import pending, and a repeated import writes
// once.

// TestCrashCutsDuringImport covers the cuts of the import.
//
// A cut before the plan is pinned writes nothing, and a cut after the
// intent is durable leaves the import pending: the write is not applied
// twice and the operation does not claim a success nobody proved.
func TestCrashCutsDuringImport(t *testing.T) {
	t.Run("before the plan is pinned nothing is written", func(t *testing.T) {
		fixture := newStageImportFixture(t)
		f := fixture.f
		made, tree := fixture.stage(t)
		requireOK(t, os.WriteFile(filepath.Join(tree, "a.txt"), []byte("three"), 0o644))
		plan, err := extractStagePlan(t.Context(), extractRequest{
			scope: made.scope, preimage: made.preimage, tree: tree, repo: f.workspace,
		})
		requireOK(t, err)
		seal, err := NewProducerSeal(made.scope, ProducerResultClean, "seal-1")
		requireOK(t, err)
		fixture.seal = seal
		fixture.grant = f.copyBackGrant(t, plan.Digest())
		rows, _, err := f.workspace.validateStagedPlan(fixture.handle, *plan, fixture.grant, fixture.limits)
		requireOK(t, err)
		// The record that pins the plan never arrives.
		if _, err := fixture.importPlan(t, plan, rows); err == nil {
			t.Fatal("the import wrote without a pinned plan")
		}
		if got := f.read(t, "a.txt"); got != "two" {
			t.Fatalf("the live file holds %q, want the bytes it had", got)
		}
	})

	t.Run("after the intent the import stays pending", func(t *testing.T) {
		fixture := newStageImportFixture(t)
		f := fixture.f
		made, tree := fixture.stage(t)
		requireOK(t, os.WriteFile(filepath.Join(tree, "a.txt"), []byte("three"), 0o644))
		plan, rows := fixture.plan(t, made, tree)
		previous := writeApply
		writeApply = func(apply func() error) error {
			return errors.New("the supervisor died")
		}
		t.Cleanup(func() { writeApply = previous })
		if _, err := fixture.importPlan(t, plan, rows); err == nil {
			t.Fatal("the import reported a success it did not have")
		}
		if got := f.read(t, "a.txt"); got != "two" {
			t.Fatalf("the live file holds %q, want the bytes it had", got)
		}
		stored, found, err := f.workspace.WriteReceiptAt(t.Context(),
			captureNodeOp(fixture.scope.Operation, "writeplan"), 1)
		requireOK(t, err)
		if found && stored.Verified() {
			t.Fatalf("the receipt of a write that was not installed claims success: %+v", stored)
		}
	})

	t.Run("a repeated import writes once", func(t *testing.T) {
		fixture := newStageImportFixture(t)
		f := fixture.f
		made, tree := fixture.stage(t)
		requireOK(t, os.WriteFile(filepath.Join(tree, "a.txt"), []byte("three"), 0o644))
		plan, rows := fixture.plan(t, made, tree)
		first, err := fixture.importPlan(t, plan, rows)
		requireOK(t, err)
		if len(first.Receipts) != 1 || !first.Receipts[0].Verified() {
			t.Fatalf("the import wrote %d rows, want one verified write", len(first.Receipts))
		}
		second, err := fixture.importPlan(t, plan, rows)
		requireOK(t, err)
		if len(second.Receipts) != 1 || !second.Receipts[0].Verified() {
			t.Fatalf("the repeated import wrote %d rows, want the receipt of the first", len(second.Receipts))
		}
		if got := f.read(t, "a.txt"); got != "three" {
			t.Fatalf("the live file holds %q, want the imported bytes", got)
		}
	})
}

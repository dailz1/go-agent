package fileversion

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The crash outcomes of the write lane and the directory control step.
//
// The five paragraphs of the capture contract say what a cut leaves behind.
// Each of them is one case here: what is recoverable, what proves nothing
// and what the service answers.

// TestWriteLocalCrashOutcomes holds the five crash outcomes of a write.
func TestWriteLocalCrashOutcomes(t *testing.T) {
	t.Run("before the intent sync no live mutation happened", func(t *testing.T) {
		f := newWriteFixture(t)
		f.put(t, "a.txt", "two", 0o644)
		read := f.readForUpdate(t, "a.txt")
		row := f.row("a.txt", []string{"replace"}, read.State, read.ReadID)
		f.events.armLogWrite()
		_, err := f.workspace.Replace(t.Context(), f.seat, f.request(1, row, read, "three", 0o644))
		if err == nil {
			t.Fatal("the write without an intent reported success")
		}
		if got := f.read(t, "a.txt"); got != "two" {
			t.Fatalf("the live file holds %q, want the bytes it had", got)
		}
		if _, found, err := f.workspace.WriteReceiptAt(t.Context(), f.operation, 1); err != nil || found {
			t.Fatalf("a receipt was found for a write that never started: %v", found)
		}
	})

	t.Run("after the intent sync both ends are recoverable", func(t *testing.T) {
		f := newWriteFixture(t)
		f.put(t, "a.txt", "two", 0o644)
		read := f.readForUpdate(t, "a.txt")
		row := f.row("a.txt", []string{"replace"}, read.State, read.ReadID)
		f.events.armInstall()
		_, err := f.workspace.Replace(t.Context(), f.seat, f.request(1, row, read, "three", 0o644))
		if err == nil {
			t.Fatal("the write without an installation reported success")
		}
		if got := f.read(t, "a.txt"); got != "two" {
			t.Fatalf("the live file holds %q, want the bytes it had", got)
		}
		// The intent is in the log and holds both ends of the write.
		var intent *intentState
		requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
			intent = idx.ext.intents[intentKey(string(f.operation), 1)]
			return nil
		}))
		if intent == nil {
			t.Fatal("the intent of the write is missing")
		}
		// The candidate bytes are recoverable, and they prove nothing.
		candidate := contentHash([]byte("three"))
		object, err := f.store.openObjectFile(candidate, blobKind)
		requireOK(t, err)
		requireOK(t, object.Close())
		stored, found, err := f.workspace.WriteReceiptAt(t.Context(), f.operation, 1)
		requireOK(t, err)
		if found && stored.Verified() {
			t.Fatalf("the receipt of a write that was not installed claims success: %+v", stored)
		}
	})

	t.Run("after the mutation the outcome is indeterminate", func(t *testing.T) {
		f := newWriteFixture(t)
		f.put(t, "a.txt", "two", 0o644)
		read := f.readForUpdate(t, "a.txt")
		row := f.row("a.txt", []string{"replace"}, read.State, read.ReadID)
		f.events.armDirSync()
		_, err := f.workspace.Replace(t.Context(), f.seat, f.request(1, row, read, "three", 0o644))
		if !errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("the write without a durable directory did not report an indeterminate outcome: %v", err)
		}
		if got := f.read(t, "a.txt"); got != "three" {
			t.Fatalf("the live file holds %q, want the installed bytes", got)
		}
		stored, found, err := f.workspace.WriteReceiptAt(t.Context(), f.operation, 1)
		requireOK(t, err)
		if !found {
			t.Fatal("the receipt of the write is missing")
		}
		if stored.Verified() {
			t.Fatalf("the receipt of an unsynced write claims success: %+v", stored)
		}
	})

	t.Run("after the directory sync the authorship is not established", func(t *testing.T) {
		f := newWriteFixture(t)
		f.put(t, "a.txt", "two", 0o644)
		read := f.readForUpdate(t, "a.txt")
		row := f.row("a.txt", []string{"replace"}, read.State, read.ReadID)
		previous := writeApply
		writeApply = func(apply func() error) error {
			f.events.armLogWrite()
			return previous(apply)
		}
		t.Cleanup(func() { writeApply = previous })
		_, err := f.workspace.Replace(t.Context(), f.seat, f.request(1, row, read, "three", 0o644))
		if !errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("the write without a receipt did not report an indeterminate outcome: %v", err)
		}
		if got := f.read(t, "a.txt"); got != "three" {
			t.Fatalf("the live file holds %q, want the installed bytes", got)
		}
		if _, found, err := f.workspace.WriteReceiptAt(t.Context(), f.operation, 1); err != nil || found {
			t.Fatalf("a receipt was found for a write without a receipt: %v", found)
		}
	})

	t.Run("after the receipt sync both states are recoverable", func(t *testing.T) {
		f := newWriteFixture(t)
		f.put(t, "a.txt", "two", 0o644)
		read := f.readForUpdate(t, "a.txt")
		row := f.row("a.txt", []string{"replace"}, read.State, read.ReadID)
		receipt, err := f.workspace.Replace(t.Context(), f.seat, f.request(1, row, read, "three", 0o644))
		requireOK(t, err)
		if !receipt.Verified() {
			t.Fatalf("the write was not verified: %+v", receipt)
		}
		// The old bytes and the new bytes are recoverable on their own.
		for _, content := range []string{"two", "three"} {
			object, err := f.store.openObjectFile(contentHash([]byte(content)), blobKind)
			requireOK(t, err)
			requireOK(t, object.Close())
		}
		stored, found, err := f.workspace.WriteReceiptAt(t.Context(), f.operation, 1)
		requireOK(t, err)
		if !found || !stored.Verified() {
			t.Fatalf("the receipt of the write is missing: %+v", stored)
		}
	})
}

// TestEnsureParentIsControlStepNotToolDiff holds the directory control
// step: it creates exactly the approved ancestor and it never belongs to
// the file difference of a tool.
func TestEnsureParentIsControlStepNotToolDiff(t *testing.T) {
	f := newWriteFixture(t)
	read := f.readForUpdate(t, "sub")
	row := f.row("sub", []string{"ensureParent"}, read.State, read.ReadID)
	row.AllowedNewParents = []string{"sub"}
	receipt, err := f.workspace.EnsureParent(t.Context(), f.seat, f.request(1, row, read, "", 0o755))
	requireOK(t, err)
	if !receipt.Verified() {
		t.Fatalf("the control step was not verified: %+v", receipt)
	}
	if !receipt.IsControlStep() {
		t.Fatalf("the receipt of the directory is not a control step: %+v", receipt)
	}
	if receipt.Action != writeActionEnsureParent {
		t.Fatalf("the receipt names the action %q", receipt.Action)
	}
	info, err := os.Stat(filepath.Join(f.root, "sub"))
	requireOK(t, err)
	if !info.IsDir() {
		t.Fatal("the approved ancestor was not created")
	}
	// A parent the approval does not name is refused.
	other := f.readForUpdate(t, "other")
	otherRow := f.row("other", []string{"ensureParent"}, other.State, other.ReadID)
	otherRow.AllowedNewParents = []string{"sub"}
	_, err = f.workspace.EnsureParent(t.Context(), f.seat, f.request(2, otherRow, other, "", 0o755))
	if !errors.Is(err, ErrApprovalStale) {
		t.Fatalf("the parent outside the approval was not refused: %v", err)
	}
	if f.exists(t, "other") {
		t.Fatal("the parent outside the approval was created")
	}
	// A file below the new directory is an ordinary file write.
	fileRead := f.readForUpdate(t, "sub/file.txt")
	fileRow := f.row("sub/file.txt", []string{"create"}, fileRead.State, fileRead.ReadID)
	fileReceipt, err := f.workspace.Create(t.Context(), f.seat, f.request(3, fileRow, fileRead, "new", 0o644))
	requireOK(t, err)
	if fileReceipt.IsControlStep() {
		t.Fatalf("the receipt of a file is a control step: %+v", fileReceipt)
	}
	if got := f.read(t, "sub/file.txt"); got != "new" {
		t.Fatalf("the live file holds %q, want the written bytes", got)
	}
}

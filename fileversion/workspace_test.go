package fileversion

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The workspace, the registry and the seat. The named tests below cover the
// physical identity of a root, the fixed lock order, the uniqueness of the
// control project, the identity of a lock file and the single writer of a
// physical copy.

// TestTwoRootsRegisterAndTakeASeat is the happy path: two roots that do
// not overlap are registered separately and each takes its own seat.
func TestTwoRootsRegisterAndTakeASeat(t *testing.T) {
	f := newWorkspaceFixture(t)
	secondRoot := filepath.Join(t.TempDir(), "other")
	if err := os.Mkdir(secondRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	registration, err := f.registry.RegisterRoot(t.Context(), secondRoot)
	requireOK(t, err)
	if registration.CanonicalPath != secondRoot {
		t.Fatalf("the registration names %q", registration.CanonicalPath)
	}
	if registration.MarkerID == f.workspace.Registration().MarkerID {
		t.Fatal("the two roots share one marker")
	}

	seat, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Mode: "write"})
	requireOK(t, err)
	if seat.CopyID() != "copy-1" {
		t.Fatalf("the seat holds the copy %q", seat.CopyID())
	}
	if seat.Identity() != f.workspace.rootID {
		t.Fatal("the seat is not bound to the physical root")
	}
	requireOK(t, seat.Release(t.Context()))
}

// TestOneWriterRunPerCopyAcrossHandles covers the single writer of a
// physical copy across two handles of the same repository: the second run
// is refused instead of waiting for the first one.
func TestOneWriterRunPerCopyAcrossHandles(t *testing.T) {
	f := newWorkspaceFixture(t)
	other := openSecondWorkspace(t, f)
	seat, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Mode: "write"})
	requireOK(t, err)
	defer func() { _ = seat.Release(t.Context()) }()
	second, err := other.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Mode: "write"})
	if err == nil {
		_ = second.Release(t.Context())
		t.Fatal("the second handle took the seat")
	}
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("the second handle failed with %v", err)
	}
}

// TestCopyLockOrderRefusesDescendingCopyIDs covers the order of the copy
// locks of one handle: a handle that holds a copy lock and asks for a lower
// one is refused, so two handles cannot wait for each other's copies.
func TestCopyLockOrderRefusesDescendingCopyIDs(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.registerCopy(t, "copy-2", 2)
	seat, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-2", Mode: "write"})
	requireOK(t, err)
	defer func() { _ = seat.Release(t.Context()) }()
	lower, err := f.workspace.acquireCopy(t.Context(), "copy-1")
	if err == nil {
		lower()
		t.Fatal("the handle took the copy lock of a lower copy ID")
	}
	if !errors.Is(err, ErrLockOrder) {
		t.Fatalf("the descending copy lock failed with %v", err)
	}
}

// TestLockFileIdentityRecheckedPerAcquire covers the identity of a lock
// file: after both handles are open, a replaced lock file must be refused
// at the next acquisition.
func TestLockFileIdentityRecheckedPerAcquire(t *testing.T) {
	f := newWorkspaceFixture(t)
	other := openSecondWorkspace(t, f)

	replaceFile(t, filepath.Join(f.repo, lockName))
	if _, err := other.store.lockExclusive(t.Context()); !errors.Is(err, ErrCorruptLog) {
		t.Fatalf("the replaced project lock was taken: %v", err)
	}
	replaceFile(t, filepath.Join(f.repo, copiesName, "copy-1.lock"))
	if _, err := f.workspace.acquireCopy(t.Context(), "copy-1"); !errors.Is(err, ErrCorruptLog) {
		t.Fatalf("the replaced copy lock was taken: %v", err)
	}
}

// TestOneWriterRunPerCopy covers the single writer of a physical copy: a
// second write run does not get the seat.
func TestOneWriterRunPerCopy(t *testing.T) {
	f := newWorkspaceFixture(t)
	seat, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Mode: "write"})
	requireOK(t, err)
	second, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Mode: "write"})
	if err == nil {
		_ = second.Release(t.Context())
		t.Fatal("the second write run took the seat")
	}
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("the second write run failed with %v", err)
	}
	requireOK(t, seat.Release(t.Context()))
	third, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Mode: "write"})
	requireOK(t, err)
	requireOK(t, third.Release(t.Context()))
}

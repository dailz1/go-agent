package fileversion

// The physical identity of a registered root and the uniqueness of its
// control project.

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestPhysicalSeatRejectsAliasCloneAndReplacement covers the four ways a
// seat must not be granted: on a copied tree, on a replaced root, on an
// overlapping path and on an alias of a registered root.
func TestPhysicalSeatRejectsAliasCloneAndReplacement(t *testing.T) {
	t.Run("clone", func(t *testing.T) {
		f := newWorkspaceFixture(t)
		clone := filepath.Join(t.TempDir(), "clone")
		copyTree(t, f.root, clone)
		// The copy carries the marker of the registered root, so it is
		// refused as a registration.
		if _, err := f.registry.RegisterRoot(t.Context(), clone); !errors.Is(err, ErrRootOverlap) {
			t.Fatalf("the copy of a registered root was registered: %v", err)
		}
		// The copy standing in the place of the root is another object.
		requireOK(t, os.RemoveAll(f.root))
		copyTree(t, clone, f.root)
		seat, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1"})
		if err == nil {
			_ = seat.Release(t.Context())
			t.Fatal("the seat was granted on a copied root")
		}
		if !errors.Is(err, ErrRootChanged) {
			t.Fatalf("the seat on a copied root failed with %v", err)
		}
	})

	t.Run("replaced", func(t *testing.T) {
		f := newWorkspaceFixture(t)
		requireOK(t, os.RemoveAll(f.root))
		if err := os.Mkdir(f.root, 0o755); err != nil {
			t.Fatal(err)
		}
		seat, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1"})
		if err == nil {
			_ = seat.Release(t.Context())
			t.Fatal("the seat was granted on a replaced root")
		}
		if !errors.Is(err, ErrRootChanged) {
			t.Fatalf("the seat on a replaced root failed with %v", err)
		}
	})

	t.Run("overlap", func(t *testing.T) {
		f := newWorkspaceFixture(t)
		inside := filepath.Join(f.root, "inner")
		if err := os.Mkdir(inside, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := f.registry.RegisterRoot(t.Context(), inside); !errors.Is(err, ErrRootOverlap) {
			t.Fatalf("a root inside a registered root was registered: %v", err)
		}
	})

	t.Run("alias", func(t *testing.T) {
		f := newWorkspaceFixture(t)
		other := filepath.Join(t.TempDir(), "alias")
		if err := os.Mkdir(other, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := f.registry.RegisterRoot(t.Context(), other); err != nil {
			t.Fatal(err)
		}
		// A bind mount gives the same object another name. The registry
		// is written with that state: the object of the other root is
		// claimed under a path that is not its own.
		file, err := f.registry.read()
		requireOK(t, err)
		for i := range file.Roots {
			if file.Roots[i].Registration.CanonicalPath == other {
				file.Roots[i].Registration.CanonicalPath = filepath.Join(t.TempDir(), "elsewhere")
			}
		}
		requireOK(t, f.registry.write(file))
		if _, err := f.registry.RegisterRoot(t.Context(), other); !errors.Is(err, ErrRootOverlap) {
			t.Fatalf("an alias of a registered root was registered: %v", err)
		}
	})
}

// TestPhysicalSeatRejectsCrossRootCopy covers a copy that is registered to
// another physical root: a handle that sits on a different root never gets
// the seat of that copy, and it never waits for it either.
func TestPhysicalSeatRejectsCrossRootCopy(t *testing.T) {
	f := newWorkspaceFixture(t)
	otherRoot := filepath.Join(t.TempDir(), "other")
	if err := os.Mkdir(otherRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	other := f.openWorkspaceOver(t, otherRoot)
	if other.Registration().RegistrationID == f.workspace.Registration().RegistrationID {
		t.Fatal("the two workspaces share one registration")
	}

	// The copy of the first root is not seated from the second root.
	seat, err := other.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Mode: "write"})
	if err == nil {
		_ = seat.Release(t.Context())
		t.Fatal("the seat of another root's copy was granted")
	}
	if !errors.Is(err, ErrRootChanged) {
		t.Fatalf("the seat on another root's copy failed with %v", err)
	}

	// While the first root holds the seat, the second root is refused
	// instead of waiting for the copy lock.
	held, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Mode: "write"})
	requireOK(t, err)
	defer func() { _ = held.Release(t.Context()) }()
	second, err := other.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Mode: "write"})
	if err == nil {
		_ = second.Release(t.Context())
		t.Fatal("the second root took the seat of the first root's copy")
	}
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("the second root failed with %v", err)
	}
}

// TestSeatRefusesCopyMissingFromTheIndex covers a copy that the ledger
// knows but the physical index of the root does not name: the seat is
// refused, because the copy was never registered for the root.
func TestSeatRefusesCopyMissingFromTheIndex(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.registerCopyInLedger(t, "copy-9", 2)
	seat, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-9", Mode: "write"})
	if err == nil {
		_ = seat.Release(t.Context())
		t.Fatal("the seat of a copy the index does not name was granted")
	}
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("the seat of an unlisted copy failed with %v", err)
	}
}

// TestLockOrderSourceIntentSameProcess covers the fixed lock order with two
// handles in one process: a handle that holds the seat must not wait for
// the registry lock, and a handle that holds the project lock must not wait
// for a copy lock.
func TestLockOrderSourceIntentSameProcess(t *testing.T) {
	t.Run("registry lock under a seat", func(t *testing.T) {
		f := newWorkspaceFixture(t)
		other := openSecondWorkspace(t, f)
		seat, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1"})
		requireOK(t, err)
		defer func() { _ = seat.Release(t.Context()) }()
		release, err := other.acquireRegistry(t.Context())
		requireOK(t, err)
		defer release()
		err = within(t, "the root registry lock", func() error {
			_, err := f.workspace.acquireRegistry(t.Context())
			return err
		})
		if !errors.Is(err, ErrLockOrder) {
			t.Fatalf("the seat holder waited for the registry lock: %v", err)
		}
	})

	t.Run("copy lock under the project lock", func(t *testing.T) {
		f := newWorkspaceFixture(t)
		other := openSecondWorkspace(t, f)
		seat, err := other.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1"})
		requireOK(t, err)
		defer func() { _ = seat.Release(t.Context()) }()
		release, err := f.workspace.acquireProject(t.Context())
		requireOK(t, err)
		defer release()
		err = within(t, "the copy lock", func() error {
			_, err := f.workspace.acquireCopy(t.Context(), "copy-1")
			return err
		})
		if !errors.Is(err, ErrLockOrder) {
			t.Fatalf("the project lock holder waited for the copy lock: %v", err)
		}
	})
}

// TestControllingProjectUniquePerStoreAndThread covers the uniqueness of
// the control project: one session store and thread have exactly one.
func TestControllingProjectUniquePerStoreAndThread(t *testing.T) {
	registry, err := OpenRootRegistry(filepath.Join(t.TempDir(), "roots.json"))
	requireOK(t, err)
	requireOK(t, registry.RegisterControlProject(t.Context(), "ns", "th-1", "proj-1"))
	if err := registry.RegisterControlProject(t.Context(), "ns", "th-1", "proj-2"); !errors.Is(err, ErrControlProjectConflict) {
		t.Fatalf("a second control project was registered: %v", err)
	}
	if err := registry.RegisterControlProject(t.Context(), "ns", "th-2", "proj-1"); !errors.Is(err, ErrControlProjectConflict) {
		t.Fatalf("the project controls a second thread: %v", err)
	}
	requireOK(t, registry.RegisterControlProject(t.Context(), "ns", "th-1", "proj-1"))
	project, ok := registry.CheckControlProject("ns", "th-1")
	if !ok || project != "proj-1" {
		t.Fatalf("the control project is %q", project)
	}
	if _, ok := registry.CheckControlProject("ns", "th-2"); ok {
		t.Fatal("the thread has a control project it never registered")
	}
}

package fileversion

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

// heldLocks records the locks this handle holds, so the order guard can
// refuse an acquisition that would wait for an outer lock.
type heldLocks struct {
	registry bool
	copies   map[string]bool
	project  bool
}

// startup takes the locks in the fixed order and verifies the registered
// root under them.
//
// The copy identifiers come from the registry's physical index: the ledger
// may only be read under the project lock, and the project lock is the last
// lock of the order.
func (w *Workspace) startup(ctx context.Context) error {
	releaseRegistry, err := w.acquireRegistry(ctx)
	if err != nil {
		return err
	}
	defer releaseRegistry()

	registration, err := w.registry.registerRoot(w.path)
	if err != nil {
		return err
	}
	copies, err := w.registry.copyIDs(registration.RegistrationID)
	if err != nil {
		return err
	}
	slices.Sort(copies)

	releases := make([]func(), 0, len(copies))
	defer func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}()
	for _, copyID := range copies {
		release, err := w.acquireCopy(ctx, copyID)
		if err != nil {
			return err
		}
		releases = append(releases, release)
	}

	releaseProject, err := w.acquireProject(ctx)
	if err != nil {
		return err
	}
	defer releaseProject()

	file, identity, err := openRootDirectory(registration.CanonicalPath)
	if err != nil {
		return err
	}
	w.root = file
	w.rootID = identity
	w.registration = registration
	w.copies = copies
	return nil
}

// acquireRegistry takes the root registry lock. The registry lock is the
// outermost one: a handle that already holds an inner lock must not wait
// for it.
func (w *Workspace) acquireRegistry(ctx context.Context) (func(), error) {
	w.mu.Lock()
	if w.held.registry || len(w.held.copies) > 0 || w.held.project {
		w.mu.Unlock()
		return nil, lockOrderError("the root registry lock")
	}
	w.held.registry = true
	w.mu.Unlock()

	release, err := w.registry.lock(ctx)
	if err != nil {
		w.mu.Lock()
		w.held.registry = false
		w.mu.Unlock()
		return nil, err
	}
	return func() {
		w.mu.Lock()
		w.held.registry = false
		w.mu.Unlock()
		release()
	}, nil
}

// acquireCopy takes the stable repository-side copy lock of a copy. The
// copy locks come after the registry lock and before the project lock, so a
// handle that holds the project lock must not wait for one.
//
// The copy locks of a handle come in ascending copy ID order. A handle that
// holds a copy lock and asks for a lower one would wait for a lock that
// another handle holds while it waits for this one's, so the order is
// refused instead of entered.
func (w *Workspace) acquireCopy(ctx context.Context, copyID string) (func(), error) {
	if !validCopyID(copyID) {
		return nil, fmt.Errorf("fileversion: the copy ID %q is not usable: %w", copyID, ErrInvalid)
	}
	w.mu.Lock()
	if w.held.project {
		w.mu.Unlock()
		return nil, lockOrderError("the copy lock " + copyID)
	}
	for held := range w.held.copies {
		if held > copyID {
			w.mu.Unlock()
			return nil, lockOrderError("the copy lock " + copyID)
		}
	}
	if w.held.copies[copyID] {
		w.mu.Unlock()
		return nil, fmt.Errorf("fileversion: the copy lock %q is already held: %w", copyID, ErrInvalid)
	}
	if w.held.copies == nil {
		w.held.copies = map[string]bool{}
	}
	w.held.copies[copyID] = true
	w.mu.Unlock()

	release, err := w.copyLock(ctx, copyID)
	if err != nil {
		w.mu.Lock()
		delete(w.held.copies, copyID)
		w.mu.Unlock()
		return nil, err
	}
	return func() {
		w.mu.Lock()
		delete(w.held.copies, copyID)
		w.mu.Unlock()
		release()
	}, nil
}

// acquireProject takes the project lock. It is the innermost lock: it may
// be taken under any other lock, and no other lock is ever waited for while
// it is held.
func (w *Workspace) acquireProject(ctx context.Context) (func(), error) {
	w.mu.Lock()
	if w.held.project {
		w.mu.Unlock()
		return nil, fmt.Errorf("fileversion: the project lock is already held: %w", ErrInvalid)
	}
	w.held.project = true
	w.mu.Unlock()

	release, err := w.store.lockExclusive(ctx)
	if err != nil {
		w.mu.Lock()
		w.held.project = false
		w.mu.Unlock()
		return nil, err
	}
	w.store.projectMu.Lock()
	return func() {
		w.store.projectMu.Unlock()
		w.mu.Lock()
		w.held.project = false
		w.mu.Unlock()
		release()
	}, nil
}

// withProject runs fn under the project lock with a refreshed projection.
// The store's own mutating calls take the project lock themselves, so they
// must not run while this handle holds it.
func (w *Workspace) withProject(ctx context.Context, fn func(idx *index) error) error {
	release, err := w.acquireProject(ctx)
	if err != nil {
		return err
	}
	defer release()
	if err := w.store.refresh(); err != nil {
		return err
	}
	return fn(w.store.idx)
}

// copyLock takes the stable copy lock of a copy. The lock file lives in the
// repository and its identity is pinned, so a replaced lock file is refused
// instead of locked.
func (w *Workspace) copyLock(ctx context.Context, copyID string) (func(), error) {
	dir := filepath.Join(w.store.root, copiesName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("fileversion: create %s: %w", dir, err)
	}
	lockPath := filepath.Join(dir, copyID+".lock")
	pinPath := lockPath + ".pin"
	if err := ensureLockFile(lockPath, pinPath); err != nil {
		return nil, err
	}
	return pinnedLock{path: lockPath, pinPath: pinPath}.acquire(ctx)
}

// lockOrderError reports an acquisition that would wait for an outer lock
// while an inner lock is held.
func lockOrderError(what string) error {
	return fmt.Errorf("fileversion: %s would wait for an outer lock: %w", what, ErrLockOrder)
}

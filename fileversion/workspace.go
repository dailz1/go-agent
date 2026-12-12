package fileversion

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

// A workspace is one physical session over a managed directory: the
// repository handle, the central root registry and the verified physical
// root of the workspace.
//
// The locks come in a fixed order: the root registry lock, then the copy
// locks in sorted copy order, then the project lock. The registry lock is
// the outermost one and the project lock the innermost, so a handle that
// holds an inner lock never waits for an outer one. The guard below turns
// that rule into a refusal instead of a wait.

const (
	// copiesName is the directory of the repository that holds the copy
	// locks. The locks live in the repository and never in the working
	// directory, so two hosts find the same lock by the copy alone.
	copiesName = "copies"
)

// WorkspaceConfig configures one physical workspace session.
type WorkspaceConfig struct {
	// RepositoryPath is the version repository's directory.
	RepositoryPath string

	// RootRegistryPath is the central file of the physical root
	// registrations.
	RootRegistryPath string

	// WorkspacePath is the managed physical directory.
	WorkspacePath string

	// Project is the project name of the workspace's ledger.
	Project string

	// StoreNamespace and ThreadID name the conversation the workspace
	// serves. They are the identity of the control project.
	StoreNamespace string
	ThreadID       string

	// Options customize the repository handle.
	Options []Option
}

// Workspace is one physical session over a managed directory.
type Workspace struct {
	store    *Store
	registry *RootRegistry
	project  string
	thread   ThreadRef
	path     string

	// mu guards the lock bookkeeping below.
	mu   sync.Mutex
	held heldLocks

	// root is the held descriptor of the physical root. It is the proof
	// that the path still names the same directory.
	root *os.File

	// rootID is the physical identity of the held descriptor.
	rootID RootIdentity

	// registration is the durable identity of the physical root.
	registration Registration

	// copies are the copies of the registered root, in sorted order.
	copies []string
}

// heldLocks records the locks this handle holds, so the order guard can
// refuse an acquisition that would wait for an outer lock.
type heldLocks struct {
	registry bool
	copies   map[string]bool
	project  bool
}

// OpenWorkspace opens one physical workspace session.
//
// The locks are taken in the fixed order — the root registry lock, the copy
// locks in sorted copy order and the project lock — and the registered root
// is verified under them. The root is registered on the way in, so the
// checks of the registration run under the registry lock.
func OpenWorkspace(ctx context.Context, cfg WorkspaceConfig) (*Workspace, error) {
	if cfg.RepositoryPath == "" || cfg.RootRegistryPath == "" || cfg.WorkspacePath == "" || cfg.Project == "" {
		return nil, fmt.Errorf("fileversion: open the workspace: %w", ErrInvalid)
	}
	store, err := Open(ctx, cfg.RepositoryPath, cfg.Options...)
	if err != nil {
		return nil, err
	}
	registry, err := OpenRootRegistry(cfg.RootRegistryPath)
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	w := &Workspace{
		store:    store,
		registry: registry,
		project:  cfg.Project,
		thread:   ThreadRef{StoreNamespace: cfg.StoreNamespace, ThreadID: cfg.ThreadID},
		path:     cfg.WorkspacePath,
	}
	if err := w.startup(ctx); err != nil {
		_ = store.Close()
		return nil, err
	}
	return w, nil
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

// RegisterRoot registers the physical root of the workspace.
//
// The registry lock is the outermost one, so a handle that holds a seat
// must not wait for it: the registration is refused instead.
func (w *Workspace) RegisterRoot(ctx context.Context) (Registration, error) {
	release, err := w.acquireRegistry(ctx)
	if err != nil {
		return Registration{}, err
	}
	defer release()
	return w.registry.registerRoot(w.path)
}

// LookupRoot returns the registration of a path. A lookup made before a
// seat is taken is only a hint: it authorizes nothing.
func (w *Workspace) LookupRoot(path string) (Registration, bool) {
	return w.registry.LookupRoot(path)
}

// Registration returns the registration of the workspace's physical root.
func (w *Workspace) Registration() Registration { return w.registration }

// Copies returns the copies of the registered root, in sorted order.
func (w *Workspace) Copies() []string { return slices.Clone(w.copies) }

// Close releases the held root descriptor and the repository handle.
func (w *Workspace) Close() error {
	if w.root != nil {
		_ = w.root.Close()
		w.root = nil
	}
	return w.store.Close()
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

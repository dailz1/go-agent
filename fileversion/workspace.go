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
	registry, err := OpenRootRegistry(cfg.RootRegistryPath)
	if err != nil {
		return nil, err
	}
	// The registered root is verified before the storage core takes over:
	// a takeover repairs the tail of the log, and a workspace whose root
	// is gone or replaced repairs nothing.
	if err := verifyRootBeforeTakeover(ctx, registry, cfg.WorkspacePath); err != nil {
		return nil, err
	}
	store, err := Open(ctx, cfg.RepositoryPath, cfg.Options...)
	if err != nil {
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

// verifyRootBeforeTakeover refuses a workspace path that is registered
// but missing: the root is verified before anything is repaired. A path
// with no registration is a first open and is registered by the startup.
func verifyRootBeforeTakeover(ctx context.Context, registry *RootRegistry, path string) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	canonical := filepath.Clean(path)
	file, err := registry.read()
	if err != nil {
		return nil
	}
	for _, root := range file.Roots {
		if root.Registration.CanonicalPath == canonical {
			return fmt.Errorf("fileversion: the registered root %q of %q is missing: %w",
				root.Registration.RegistrationID, path, ErrRootChanged)
		}
	}
	return nil
}

// LookupRoot returns the registration of a path. A lookup made before a
// seat is taken is only a hint: it authorizes nothing.
func (w *Workspace) LookupRoot(path string) (Registration, bool) {
	return w.registry.LookupRoot(path)
}

// Registration returns the registration of the workspace's physical root.
func (w *Workspace) Registration() Registration { return w.registration }

// FrozenScope returns the scope one operation freezes for a scan with
// these rules and these never paths.
//
// The scope of a scan is built from the paths of the workspace itself,
// so a caller that needs the scope before the scan runs asks for it here:
// the hash is the one the scan freezes, on both the path of a fresh
// opening and the path of a duty that continues one.
func (w *Workspace) FrozenScope(rules Scope, never []string) (ScanScope, error) {
	return NewScanScope(w.path, rules, w.neverPaths(never))
}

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

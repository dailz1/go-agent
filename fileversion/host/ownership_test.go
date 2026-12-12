package host

// The tests of the process ownership of a session store.
//
// The lease is taken on a real file and the opener of the store is a real
// one, so the tests observe the order of the two and the refusal of a
// second owner.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dailz1/go-agent/agenttest"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/store"
)

// sessionFixture is a repository, a managed directory, a central registry
// and a session store directory: the pieces one managed session needs.
type sessionFixture struct {
	root     string
	repo     string
	registry string
	work     string
	store    string
	storeTwo string
}

// newSessionFixture builds the fixture.
func newSessionFixture(t *testing.T) *sessionFixture {
	t.Helper()
	if !leaseSupported() {
		if os.Getenv("FILEVERSION_CERTIFY") == "1" {
			t.Fatal("the managed session needs the ownership lease of Linux")
		}
		t.Skip("the ownership lease is unavailable here")
	}
	root := t.TempDir()
	f := &sessionFixture{
		root:     root,
		repo:     filepath.Join(root, "repo"),
		registry: filepath.Join(root, "roots.json"),
		work:     filepath.Join(root, "work"),
		store:    filepath.Join(root, "store"),
		storeTwo: filepath.Join(root, "store-two"),
	}
	if err := os.MkdirAll(f.work, 0o700); err != nil {
		t.Fatalf("create the managed directory: %v", err)
	}
	repository, err := fileversion.Create(t.Context(), f.repo)
	if err != nil {
		t.Fatalf("fileversion.Create: %v", err)
	}
	if err := repository.Close(); err != nil {
		t.Fatalf("close the repository: %v", err)
	}
	return f
}

// ownStore takes the ownership of a session store.
func (f *sessionFixture) ownStore(t *testing.T, root string) *OwnedStore {
	t.Helper()
	owned, err := OwnStore(t.Context(), StoreConfig{
		Namespace:     "ns-1",
		OwnershipRoot: root,
		Open: func(ctx context.Context) (DurableStore, error) {
			return store.NewJSONL(filepath.Join(root, "threads"))
		},
	})
	if err != nil {
		t.Fatalf("OwnStore: %v", err)
	}
	t.Cleanup(func() { _ = owned.Release() })
	return owned
}

// config returns the configuration of a managed session over the fixture.
func (f *sessionFixture) config(owned *OwnedStore) Config {
	return Config{
		RepositoryPath:   f.repo,
		RootRegistryPath: f.registry,
		WorkspacePath:    f.work,
		Project:          "proj-1",
		CopyID:           "copy-1",
		ThreadID:         "th-1",
		Store:            owned,
		Provider:         agenttest.NewScriptedProvider(),
	}
}

// TestOpenerRunsAfterOwnershipLease checks that the opener of the session
// store runs only after the ownership lease is held.
func TestOpenerRunsAfterOwnershipLease(t *testing.T) {
	f := newSessionFixture(t)
	var opened bool
	owned, err := OwnStore(t.Context(), StoreConfig{
		Namespace:     "ns-1",
		OwnershipRoot: f.store,
		Open: func(ctx context.Context) (DurableStore, error) {
			opened = true
			// The lease is held while the opener runs: a second owner
			// is refused.
			_, err := OwnStore(ctx, StoreConfig{
				Namespace: "ns-2", OwnershipRoot: f.store,
				Open: func(context.Context) (DurableStore, error) {
					return store.NewJSONL(filepath.Join(f.store, "threads-two"))
				},
			})
			if !errors.Is(err, ErrStoreAlreadyOwned) {
				t.Errorf("a second owner during the opener returned %v, want ErrStoreAlreadyOwned", err)
			}
			return store.NewJSONL(filepath.Join(f.store, "threads"))
		},
	})
	if err != nil {
		t.Fatalf("OwnStore: %v", err)
	}
	t.Cleanup(func() { _ = owned.Release() })
	if !opened {
		t.Fatal("the opener of the session store never ran")
	}
	if owned.Store == nil {
		t.Fatal("the owned store carries no store")
	}
	if err := owned.Verify(); err != nil {
		t.Fatalf("the owner lost its lease: %v", err)
	}
}

// TestSecondOwnerRefused checks that a second owner of the same session
// store is refused and that its opener never runs.
func TestSecondOwnerRefused(t *testing.T) {
	f := newSessionFixture(t)
	owned := f.ownStore(t, f.store)
	var secondOpened bool
	_, err := OwnStore(t.Context(), StoreConfig{
		Namespace:     "ns-2",
		OwnershipRoot: f.store,
		Open: func(context.Context) (DurableStore, error) {
			secondOpened = true
			return store.NewJSONL(filepath.Join(f.store, "threads-two"))
		},
	})
	if !errors.Is(err, ErrStoreAlreadyOwned) {
		t.Fatalf("the second owner returned %v, want ErrStoreAlreadyOwned", err)
	}
	if secondOpened {
		t.Fatal("the opener of the second owner ran")
	}
	if err := owned.Verify(); err != nil {
		t.Fatalf("the first owner lost its lease: %v", err)
	}
}

// TestOwnershipLeaseIdentityIsChecked checks that a lease file which was
// replaced is not the lease of this store.
func TestOwnershipLeaseIdentityIsChecked(t *testing.T) {
	f := newSessionFixture(t)
	owned := f.ownStore(t, f.store)
	lease := filepath.Join(f.store, ownershipLeaseName)
	replacement := filepath.Join(f.store, "replacement")
	if err := os.WriteFile(replacement, nil, 0o600); err != nil {
		t.Fatalf("write the replacement lease: %v", err)
	}
	if err := os.Rename(replacement, lease); err != nil {
		t.Fatalf("replace the ownership lease: %v", err)
	}
	err := owned.Verify()
	if err == nil {
		t.Fatal("a replaced ownership lease was accepted")
	}
	if !errors.Is(err, ErrStoreNotOwned) {
		t.Fatalf("the replaced lease returned %v, want ErrStoreNotOwned", err)
	}
}

// TestOwnStoreRefusesAnIncompleteConfig checks that a configuration
// without a namespace, an ownership root or an opener is refused.
func TestOwnStoreRefusesAnIncompleteConfig(t *testing.T) {
	f := newSessionFixture(t)
	cases := []struct {
		name string
		cfg  StoreConfig
	}{
		{name: "no namespace", cfg: StoreConfig{OwnershipRoot: f.store, Open: func(context.Context) (DurableStore, error) {
			return nil, nil
		}}},
		{name: "no ownership root", cfg: StoreConfig{Namespace: "ns-1", Open: func(context.Context) (DurableStore, error) {
			return nil, nil
		}}},
		{name: "no opener", cfg: StoreConfig{Namespace: "ns-1", OwnershipRoot: f.store}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := OwnStore(t.Context(), tc.cfg); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("the incomplete configuration returned %v, want ErrInvalidConfig", err)
			}
		})
	}
}

// TestReleaseGivesTheLeaseBack checks that a released store can be owned
// again.
func TestReleaseGivesTheLeaseBack(t *testing.T) {
	f := newSessionFixture(t)
	owned, err := OwnStore(t.Context(), StoreConfig{
		Namespace:     "ns-1",
		OwnershipRoot: f.store,
		Open: func(context.Context) (DurableStore, error) {
			return store.NewJSONL(filepath.Join(f.store, "threads"))
		},
	})
	if err != nil {
		t.Fatalf("OwnStore: %v", err)
	}
	if err := owned.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := owned.Verify(); err == nil {
		t.Fatal("a released store still holds its lease")
	}
	again := f.ownStore(t, f.store)
	if err := again.Verify(); err != nil {
		t.Fatalf("the store was not owned again: %v", err)
	}
}

package host

// The process ownership of a session store.
//
// The ownership lease is taken before the session store is constructed or
// opened. The opener of the configuration runs only after the lease is
// held, so a second host never opens the store of a store this process
// owns, and a session never borrows a store whose ownership it does not
// hold.

import (
	"context"
	"fmt"
	"io"
)

// ownershipLeaseName is the name of the lease file inside the ownership
// root. The file is never replaced: its identity is the proof that the
// lease this process holds is still the lease of that store.
const ownershipLeaseName = "owner.lock"

// OwnStore takes the process ownership of a session store.
//
// The lease is taken before the store is constructed or opened: the opener
// of the configuration runs only after the lease is held. The returned
// store owns the lease and the underlying handle; a session borrows it.
func OwnStore(ctx context.Context, cfg StoreConfig) (*OwnedStore, error) {
	if cfg.Namespace == "" {
		return nil, fmt.Errorf("fileversion/host: the session store has no namespace: %w", ErrInvalidConfig)
	}
	if cfg.OwnershipRoot == "" {
		return nil, fmt.Errorf("fileversion/host: the session store has no ownership root: %w", ErrInvalidConfig)
	}
	if cfg.Open == nil {
		return nil, fmt.Errorf("fileversion/host: the session store has no opener: %w", ErrInvalidConfig)
	}
	lease, err := takeOwnershipLease(ctx, cfg.OwnershipRoot)
	if err != nil {
		return nil, err
	}
	store, err := cfg.Open(ctx)
	if err != nil {
		lease.release()
		return nil, err
	}
	if store == nil {
		lease.release()
		return nil, fmt.Errorf("fileversion/host: the opener of the session store %q returned no store: %w",
			cfg.Namespace, ErrInvalidConfig)
	}
	return &OwnedStore{
		Namespace:     cfg.Namespace,
		OwnershipRoot: cfg.OwnershipRoot,
		Store:         store,
		lease:         lease,
	}, nil
}

// Verify checks that this process still holds the ownership lease.
//
// The lease file is compared with the identity the lease was taken on: a
// lease file that was replaced is not the lease of this store.
func (o *OwnedStore) Verify() error {
	if o == nil || o.lease == nil {
		return fmt.Errorf("fileversion/host: the session store is not owned by this process: %w", ErrStoreNotOwned)
	}
	return o.lease.verify()
}

// Release gives the ownership lease back and closes the store handle.
//
// The lease is released even when the handle cannot be closed: a store
// that stays open holds no lease.
func (o *OwnedStore) Release() error {
	if o == nil {
		return nil
	}
	var err error
	if o.Store != nil {
		if closer, ok := o.Store.(io.Closer); ok {
			err = closer.Close()
		}
	}
	if o.lease != nil {
		o.lease.release()
		o.lease = nil
	}
	return err
}

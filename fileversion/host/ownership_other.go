//go:build !linux

package host

// The ownership lease needs an exclusive lock on a file, which this
// platform does not provide. A session store of this platform cannot be
// owned, so the host refuses to open one.

import (
	"context"
	"fmt"

	"github.com/dailz1/go-agent/fileversion"
)

// ownershipLease is the exclusive lease of one session store.
type ownershipLease struct {
	// path is the path of the lease file.
	path string

	// identity is the device and inode numbers of the lease file.
	identity fileversion.RootIdentity
}

// leaseSupported reports whether this platform can take the ownership
// lease.
func leaseSupported() bool { return false }

// takeOwnershipLease refuses: this platform has no exclusive file lock.
func takeOwnershipLease(context.Context, string) (*ownershipLease, error) {
	return nil, fmt.Errorf("fileversion/host: the ownership lease is not supported here: %w",
		fileversion.ErrUnsupported)
}

// verify refuses: there is no lease to verify.
func (l *ownershipLease) verify() error {
	return fmt.Errorf("fileversion/host: the ownership lease is not supported here: %w",
		fileversion.ErrUnsupported)
}

// release does nothing: there is no lease to release.
func (l *ownershipLease) release() {}

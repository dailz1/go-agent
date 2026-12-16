//go:build linux

package host

// The ownership lease of a session store.
//
// The lease is an exclusive lock on a file inside the ownership root. The
// file is created when it is missing and it is never replaced: the device
// and inode numbers of the file are the proof that the lease this process
// holds is still the lease of that store.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/dailz1/go-agent/fileversion"
)

// ownershipLease is the exclusive lease of one session store.
type ownershipLease struct {
	// path is the path of the lease file.
	path string

	// file is the open descriptor that holds the lease.
	file *os.File

	// identity is the device and inode numbers of the lease file.
	identity fileversion.RootIdentity
}

// leaseSupported reports whether this platform can take the ownership
// lease.
func leaseSupported() bool { return true }

// takeOwnershipLease takes the exclusive lease of the session store whose
// ownership root is the given directory.
//
// The lease is taken without blocking: a store another owner holds is
// refused instead of waited for.
func takeOwnershipLease(ctx context.Context, root string) (*ownershipLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("fileversion/host: create the ownership root %s: %w", root, err)
	}
	path := filepath.Join(root, ownershipLeaseName)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("fileversion/host: open the ownership lease %s: %w", path, err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("fileversion/host: the session store of %s is owned by another owner: %w",
				root, ErrStoreAlreadyOwned)
		}
		return nil, fmt.Errorf("fileversion/host: take the ownership lease %s: %w", path, err)
	}
	identity, err := leaseIdentity(file)
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return &ownershipLease{path: path, file: file, identity: identity}, nil
}

// verify checks that the lease file is still the file the lease was taken
// on.
//
// A lease file that was replaced is not the lease of this store: the
// process that holds the old file would share the ownership with the
// process that holds the new one.
func (l *ownershipLease) verify() error {
	info, err := os.Stat(l.path)
	if err != nil {
		return fmt.Errorf("fileversion/host: the ownership lease %s is gone: %w", l.path, ErrStoreNotOwned)
	}
	identity, ok := identityOf(info)
	if !ok || identity != l.identity {
		return fmt.Errorf("fileversion/host: the ownership lease %s was replaced: %w", l.path, ErrStoreNotOwned)
	}
	return nil
}

// release gives the lease back.
func (l *ownershipLease) release() {
	if l.file == nil {
		return
	}
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	_ = l.file.Close()
	l.file = nil
}

// leaseIdentity returns the device and inode numbers of the lease file.
func leaseIdentity(file *os.File) (fileversion.RootIdentity, error) {
	info, err := file.Stat()
	if err != nil {
		return fileversion.RootIdentity{}, fmt.Errorf("fileversion/host: stat the ownership lease: %w", err)
	}
	identity, ok := identityOf(info)
	if !ok {
		return fileversion.RootIdentity{}, fmt.Errorf("fileversion/host: the ownership lease has no usable identity")
	}
	return identity, nil
}

// identityOf reads the device and inode numbers of a file.
func identityOf(info os.FileInfo) (fileversion.RootIdentity, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileversion.RootIdentity{}, false
	}
	return fileversion.RootIdentity{Dev: uint64(stat.Dev), Ino: uint64(stat.Ino)}, true
}

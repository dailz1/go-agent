//go:build !linux

package fileversion

import (
	"context"
	"fmt"
	"os"
)

// This platform cannot name a directory by its device and inode numbers, so
// the physical identity of a root cannot be verified here. Every check
// refuses with ErrUnsupported instead of guessing: a root whose identity
// cannot be established must not be registered and must not take a seat.

func resolveRootPath(path string) (string, RootIdentity, string, error) {
	return "", RootIdentity{}, "", fmt.Errorf("fileversion: verify the root %s: %w", path, ErrUnsupported)
}

func openRootDirectory(path string) (*os.File, RootIdentity, error) {
	return nil, RootIdentity{}, fmt.Errorf("fileversion: open the root %s: %w", path, ErrUnsupported)
}

func filesystemID(identity RootIdentity) string { return "" }

func readRootMarker(canonical string) (string, error) {
	return "", fmt.Errorf("fileversion: read the marker of the root %s: %w", canonical, ErrUnsupported)
}

func ensureRootMarker(canonical string) (string, error) {
	return "", fmt.Errorf("fileversion: mark the root %s: %w", canonical, ErrUnsupported)
}

func syncDirectory(dir string) error {
	return fmt.Errorf("fileversion: sync the directory %s: %w", dir, ErrUnsupported)
}

// pinnedLock is a lock file whose identity is pinned in a sidecar file.
type pinnedLock struct {
	path    string
	pinPath string
}

func (pinnedLock) acquire(ctx context.Context) (func(), error) {
	return nil, fmt.Errorf("fileversion: lock %s: %w", pinnedLock{}.path, ErrUnsupported)
}

func ensureLockFile(lockPath, pinPath string) error {
	return fmt.Errorf("fileversion: create the lock %s: %w", lockPath, ErrUnsupported)
}

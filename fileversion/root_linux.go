//go:build linux

package fileversion

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// The physical layer of the registry: the identity of a directory, the
// marker file inside it, and the lock files whose identity is pinned.
//
// Everything here reads the filesystem directly. The storage core's
// filesystem seam covers the durable data of one repository — its objects,
// its log and its meta — and not the central registry, which belongs to no
// repository and is written by the host that owns the roots.

// resolveRootPath resolves a root path to its canonical form, its physical
// identity and the identity of the filesystem that holds it. The symlinks
// are resolved before anything is compared.
func resolveRootPath(path string) (string, RootIdentity, string, error) {
	if path == "" {
		return "", RootIdentity{}, "", fmt.Errorf("fileversion: the root has no path: %w", ErrInvalid)
	}
	canonical, err := filepath.EvalSymlinks(filepath.Clean(path))
	if err != nil {
		return "", RootIdentity{}, "", fmt.Errorf("fileversion: resolve the root %s: %w", path, err)
	}
	if !filepath.IsAbs(canonical) {
		return "", RootIdentity{}, "", fmt.Errorf("fileversion: the root %s is not absolute: %w", canonical, ErrInvalid)
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return "", RootIdentity{}, "", fmt.Errorf("fileversion: stat the root %s: %w", canonical, err)
	}
	if !info.IsDir() {
		return "", RootIdentity{}, "", fmt.Errorf("fileversion: the root %s is not a directory: %w", canonical, ErrInvalid)
	}
	identity, ok := devInoOf(info)
	if !ok {
		return "", RootIdentity{}, "", fmt.Errorf("fileversion: the root %s has no stat identity: %w", canonical, ErrUnsupported)
	}
	// The device number names the filesystem the root lives on, and the
	// inode number names the directory on it. The two together are the
	// physical identity of the root.
	found := RootIdentity{Dev: identity.Dev, Ino: identity.Ino}
	return canonical, found, filesystemID(found), nil
}

// openRootDirectory opens a root directory and returns the descriptor and
// the physical identity of the directory it names.
func openRootDirectory(path string) (*os.File, RootIdentity, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, RootIdentity{}, fmt.Errorf("fileversion: open the root %s: %w", path, err)
	}
	file := os.NewFile(uintptr(fd), path)
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, RootIdentity{}, fmt.Errorf("fileversion: stat the root %s: %w", path, err)
	}
	identity, ok := devInoOf(info)
	if !ok {
		file.Close()
		return nil, RootIdentity{}, fmt.Errorf("fileversion: the root %s has no stat identity: %w", path, ErrUnsupported)
	}
	return file, RootIdentity{Dev: identity.Dev, Ino: identity.Ino}, nil
}

// filesystemID returns the identifier of the filesystem that holds an
// identity. The device number names the filesystem; two directories of one
// filesystem share it, and a directory that moved to another filesystem
// does not.
func filesystemID(identity RootIdentity) string {
	return "dev:" + strconv.FormatUint(identity.Dev, 10)
}

// readRootMarker reads the marker identity of a root.
func readRootMarker(canonical string) (string, error) {
	path := filepath.Join(canonical, rootMarkerName)
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(data))
	if !isLowerHex(id, 32) {
		return "", fmt.Errorf("fileversion: the marker %s is not an identity: %w", path, ErrCorruptLog)
	}
	return id, nil
}

// ensureRootMarker returns the marker identity of a root and creates the
// marker file when the root has none. The marker is written once and never
// rewritten: a root that carries a foreign marker is refused by the
// registration, not adopted here.
func ensureRootMarker(canonical string) (string, error) {
	path := filepath.Join(canonical, rootMarkerName)
	id, err := readRootMarker(canonical)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("fileversion: read the marker %s: %w", path, err)
	}
	id, err = randHex(16)
	if err != nil {
		return "", err
	}
	fd, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return readRootMarker(canonical)
		}
		return "", fmt.Errorf("fileversion: create the marker %s: %w", path, err)
	}
	if _, err := fd.WriteString(id); err != nil {
		fd.Close()
		return "", fmt.Errorf("fileversion: write the marker %s: %w", path, err)
	}
	if err := fd.Sync(); err != nil {
		fd.Close()
		return "", fmt.Errorf("fileversion: sync the marker %s: %w", path, err)
	}
	if err := fd.Close(); err != nil {
		return "", fmt.Errorf("fileversion: close the marker %s: %w", path, err)
	}
	if err := syncDirectory(canonical); err != nil {
		return "", fmt.Errorf("fileversion: sync the directory of the marker %s: %w", path, err)
	}
	return id, nil
}

// syncDirectory syncs the entries of a directory so a rename or a creation
// inside it survives a crash.
func syncDirectory(dir string) error {
	file, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

// pinnedLock is a lock file whose identity is pinned in a sidecar file. The
// identity is checked right after the descriptor is opened, so a lock file
// that was replaced under a live handle is refused before it is locked.
type pinnedLock struct {
	// path is the lock file.
	path string

	// pinPath is the file that records the identity of the lock file.
	pinPath string
}

// acquire opens the lock file, verifies its identity against the pin and
// takes the lock exclusively.
func (l pinnedLock) acquire(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	want, err := readLockPin(l.pinPath)
	if err != nil {
		return nil, err
	}
	fd, err := syscall.Open(l.path, lockOpenFlags, 0)
	if err != nil {
		return nil, fmt.Errorf("fileversion: open the lock %s: %w", l.path, err)
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("fileversion: stat the lock %s: %w", l.path, err)
	}
	got := RootIdentity{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}
	if got != want || st.Mode&syscall.S_IFMT != syscall.S_IFREG {
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("fileversion: the lock %s was replaced: %w", l.path, ErrCorruptLog)
	}
	if err := flock(ctx, fd, syscall.LOCK_EX); err != nil {
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("fileversion: flock %s: %w", l.path, err)
	}
	return func() { unlock(fd) }, nil
}

// ensureLockFile creates the lock file and its pin when they are missing.
// The identity of a lock file is fixed once the file exists, so the pin may
// be written by whichever process arrives first.
func ensureLockFile(lockPath, pinPath string) error {
	fd, err := syscall.Open(lockPath, lockOpenFlags|syscall.O_CREAT|syscall.O_EXCL, 0o600)
	switch err {
	case nil:
		if err := syscall.Close(fd); err != nil {
			return fmt.Errorf("fileversion: close the lock %s: %w", lockPath, err)
		}
	case syscall.EEXIST:
	default:
		return fmt.Errorf("fileversion: create the lock %s: %w", lockPath, err)
	}
	var st syscall.Stat_t
	if err := syscall.Stat(lockPath, &st); err != nil {
		return fmt.Errorf("fileversion: stat the lock %s: %w", lockPath, err)
	}
	return writeLockPin(pinPath, RootIdentity{Dev: uint64(st.Dev), Ino: uint64(st.Ino)})
}

// writeLockPin records the identity of a lock file. An existing pin is
// never rewritten: a replaced lock file must be refused, not adopted.
func writeLockPin(path string, identity RootIdentity) error {
	fd, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil
		}
		return fmt.Errorf("fileversion: create the lock pin %s: %w", path, err)
	}
	if _, err := fd.WriteString(identity.handle()); err != nil {
		fd.Close()
		return fmt.Errorf("fileversion: write the lock pin %s: %w", path, err)
	}
	if err := fd.Sync(); err != nil {
		fd.Close()
		return fmt.Errorf("fileversion: sync the lock pin %s: %w", path, err)
	}
	if err := fd.Close(); err != nil {
		return fmt.Errorf("fileversion: close the lock pin %s: %w", path, err)
	}
	return nil
}

// readLockPin reads the pinned identity of a lock file.
func readLockPin(path string) (RootIdentity, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return RootIdentity{}, fmt.Errorf("fileversion: read the lock pin %s: %w", path, err)
	}
	identity, ok := parseIdentity(strings.TrimSpace(string(data)))
	if !ok {
		return RootIdentity{}, fmt.Errorf("fileversion: the lock pin %s is not an identity: %w", path, ErrCorruptLog)
	}
	return identity, nil
}

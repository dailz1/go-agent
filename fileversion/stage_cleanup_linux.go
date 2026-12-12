//go:build linux && amd64

package fileversion

// This file holds the cleanup of a stage slot.
//
// The cleanup runs after the terminal disposition is synced, with a stop
// proof and with no protected candidate or lease holding the slot. The
// slot is opened by a descriptor, its identity is checked against the
// record that was armed, and the removal is descriptor-relative. A path
// that was replaced under a recovered name is therefore never removed,
// and nothing outside the slot is touched.
//
// The empty cgroup is deleted with it, and the reservation of the slot
// is released by the caller, because the reservation belongs to the
// capacity manager.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// CleanupRequest is what the cleanup of a stage slot needs.
type CleanupRequest struct {
	// Scope is the scope the slot serves.
	Scope StageScope

	// Slot is the identity of the slot to clean.
	Slot stageSlotIdentity

	// Stop is the whole-operation stop proof.
	Stop OperationStop

	// Disposition is the synced final disposition of the operation.
	Disposition Disposition

	// Cgroup is the exclusive leaf to delete, when the run had one.
	Cgroup CgroupIdentity

	// Protected says a protected candidate or a lease still holds the
	// slot. A slot that is still held is not cleaned.
	Protected bool

	// ReleaseReservation releases the reservation of the slot. It runs
	// after the slot is empty.
	ReleaseReservation func() error
}

// CleanupSlot removes the contents of a stage slot.
//
// The slot is opened without following a link, its device and inode are
// compared with the ones that were armed, and everything under it is
// removed through that descriptor.
func CleanupSlot(request CleanupRequest) error {
	if err := request.Scope.Validate(); err != nil {
		return err
	}
	if err := request.Stop.Validate(request.Scope); err != nil {
		return err
	}
	if err := request.Disposition.Validate(request.Scope); err != nil {
		return err
	}
	if request.Protected {
		return fmt.Errorf("%w: the slot is still held by a candidate or a lease", ErrProtected)
	}
	if request.Slot.Path == "" {
		return fmt.Errorf("%w: the cleanup names no slot", ErrInvalid)
	}
	descriptor, err := syscall.Open(request.Slot.Path,
		syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("the slot %s cannot be opened: %w", request.Slot.Path, err)
	}
	defer syscall.Close(descriptor)
	var stat syscall.Stat_t
	if err := syscall.Fstat(descriptor, &stat); err != nil {
		return fmt.Errorf("the slot %s cannot be examined: %w", request.Slot.Path, err)
	}
	if uint64(stat.Dev) != request.Slot.DirectoryDevice || stat.Ino != request.Slot.DirectoryInode {
		return fmt.Errorf("%w: the slot %s is not the one that was armed", ErrRootChanged, request.Slot.Path)
	}
	if err := removeSlotEntries(descriptor); err != nil {
		return fmt.Errorf("the slot %s cannot be emptied: %w", request.Slot.Path, err)
	}
	if err := syncStageFile(request.Slot.Path); err != nil {
		return fmt.Errorf("the slot %s cannot be synced: %w", request.Slot.Path, err)
	}
	if request.Cgroup.Valid() {
		if err := removeCgroupLeaf(request.Cgroup); err != nil {
			return err
		}
	}
	if request.ReleaseReservation != nil {
		if err := request.ReleaseReservation(); err != nil {
			return err
		}
	}
	return nil
}

// removeSlotEntries removes everything under a directory descriptor.
//
// The names come from the descriptor and the removal goes through it as
// well, so a name that was replaced between the reading and the
// removal can only remove what the descriptor still names.
func removeSlotEntries(descriptor int) error {
	buffer := make([]byte, 8192)
	for {
		count, err := syscall.ReadDirent(descriptor, buffer)
		if err != nil {
			return err
		}
		if count <= 0 {
			return nil
		}
		_, _, names := syscall.ParseDirent(buffer[:count], -1, nil)
		for _, name := range names {
			if name == "." || name == ".." {
				continue
			}
			if err := removeSlotEntry(descriptor, name); err != nil {
				return err
			}
		}
	}
}

// removeSlotEntry removes one entry of a directory descriptor.
func removeSlotEntry(descriptor int, name string) error {
	child, err := syscall.Openat(descriptor, name,
		syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err == nil {
		inner := removeSlotEntries(child)
		syscall.Close(child)
		if inner != nil {
			return inner
		}
		if err := sysUnlinkat(descriptor, name, atRemoveDir); err != nil && err != syscall.ENOENT {
			return err
		}
		return nil
	}
	if err := sysUnlinkat(descriptor, name, 0); err != nil && err != syscall.ENOENT {
		return err
	}
	return nil
}

// stageSlotIdentityOf returns the device and the inode of a slot
// directory.
func stageSlotIdentityOf(path string) (uint64, uint64, error) {
	var stat syscall.Stat_t
	if err := syscall.Stat(path, &stat); err != nil {
		return 0, 0, fmt.Errorf("the slot %s cannot be examined: %w", path, err)
	}
	return uint64(stat.Dev), stat.Ino, nil
}

// stageSlotDigest computes a digest over the content of a slot.
//
// The digest covers the relative path and the bytes of every ordinary
// file, in path order, so a slot that lost or changed a file has
// another digest than the one that was sealed.
func stageSlotDigest(root string) (string, int, error) {
	digest := sha256.New()
	entries := 0
	base := filepath.Clean(root)
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		relative, err := filepath.Rel(base, path)
		if err != nil {
			return err
		}
		if len(relative) > stagePathCap {
			return fmt.Errorf("%w: a path in the slot is %d bytes, over the %d cap", ErrInvalid, len(relative), stagePathCap)
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		entries++
		fmt.Fprintf(digest, "%s\n", relative)
		if _, err := io.Copy(digest, file); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return "", 0, fmt.Errorf("the slot %s cannot be read: %w", root, err)
	}
	return hex.EncodeToString(digest.Sum(nil)), entries, nil
}

// slotIsEmpty reports whether the slot holds nothing.
func slotIsEmpty(path string) (bool, error) {
	descriptor, err := syscall.Open(path,
		syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return false, fmt.Errorf("the slot %s cannot be opened: %w", path, err)
	}
	defer syscall.Close(descriptor)
	buffer := make([]byte, 4096)
	count, err := syscall.ReadDirent(descriptor, buffer)
	if err != nil {
		return false, fmt.Errorf("the slot %s cannot be read: %w", path, err)
	}
	_, _, names := syscall.ParseDirent(buffer[:count], -1, nil)
	for _, name := range names {
		if name != "." && name != ".." {
			return false, nil
		}
	}
	return true, nil
}

// slotEntryNames lists the names the slot holds. It is used by the
// tests that watch a slot from the outside.
func slotEntryNames(path string) ([]string, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, fmt.Errorf("the slot %s cannot be read: %w", path, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names, nil
}

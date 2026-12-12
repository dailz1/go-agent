//go:build linux && amd64

package fileversion

// This file holds the bounded stage slot: the persistent filesystem the
// writable copy of the workspace lives on.
//
// A memory disk is not a slot. When the last reference to a tmpfs goes
// away the output goes with it, so a writable stage lives on persistent
// disk (R6). The host prepares the slot; this file verifies it, and it
// verifies it again before every use.
//
// What is verified is never the free space. A filesystem with room to
// spare can still be shared with other users, can still grow and can
// still be a different filesystem tomorrow. What is verified is:
//
//   - the slot is a filesystem of its own, or a dedicated directory on
//     a bounded filesystem that nobody else shares;
//   - the filesystem is persistent, not a memory disk;
//   - the filesystem is bounded: its total size and its total number of
//     inodes are inside the limits table;
//   - the identity of the filesystem: its device, its mount source, its
//     volume id, and the device and inode of the slot directory.
//
// The identity is read again at every use. A slot whose mount source
// was swapped between the admission and the run is not the slot that
// was admitted.

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// stageSlotIdentity is the verified identity of a bounded slot.
type stageSlotIdentity struct {
	// Path is the canonical path of the slot.
	Path string

	// Device is the device the slot's filesystem lives on.
	Device string

	// Source is the mount source the kernel reports for the slot's
	// filesystem.
	Source string

	// FSType is the type of the slot's filesystem.
	FSType string

	// MountPoint is the mount point of the slot's filesystem.
	MountPoint string

	// VolumeID is the filesystem's own id.
	VolumeID string

	// TotalBytes is the size of the whole filesystem.
	TotalBytes int64

	// TotalInodes is the number of inodes the whole filesystem has.
	TotalInodes int64

	// DirectoryDevice and DirectoryInode identify the slot directory
	// itself.
	DirectoryDevice uint64
	DirectoryInode  uint64

	// OwnerUID is the identity that owns the slot directory.
	OwnerUID uint32

	// Shared says the slot's filesystem is shared with other mounts.
	Shared bool

	// OwnMount says the slot is the mount point of its own filesystem
	// rather than a directory inside one.
	OwnMount bool
}

// stageSlotObserver reads the identity of a slot. The tests replace it
// to describe a machine whose slot cannot be prepared here.
var stageSlotObserver = observeStageSlot

// observeStageSlot reads the identity of the slot from the machine.
func observeStageSlot(path string) (stageSlotIdentity, error) {
	if path == "" {
		return stageSlotIdentity{}, fmt.Errorf("%w: the stage slot has no path", ErrInvalid)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return stageSlotIdentity{}, fmt.Errorf("the stage slot %s cannot be resolved: %w", path, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return stageSlotIdentity{}, fmt.Errorf("the stage slot %s cannot be examined: %w", resolved, err)
	}
	if !info.IsDir() {
		return stageSlotIdentity{}, fmt.Errorf("%w: the stage slot %s is not a directory", ErrInvalid, resolved)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return stageSlotIdentity{}, fmt.Errorf("%w: the stage slot %s has no stat", ErrInvalid, resolved)
	}
	filesystem, err := sysStatfs(resolved)
	if err != nil {
		return stageSlotIdentity{}, fmt.Errorf("the stage slot %s cannot be measured: %w", resolved, err)
	}
	mount, err := hostMountFor(resolved)
	if err != nil {
		return stageSlotIdentity{}, err
	}
	return stageSlotIdentity{
		Path:            resolved,
		Device:          mount.Device,
		Source:          mount.Source,
		FSType:          mount.FSType,
		MountPoint:      mount.Point,
		VolumeID:        stageVolumeID(filesystem.Fsid),
		TotalBytes:      int64(filesystem.Blocks) * filesystem.Bsize,
		TotalInodes:     int64(filesystem.Files),
		DirectoryDevice: uint64(stat.Dev),
		DirectoryInode:  stat.Ino,
		OwnerUID:        stat.Uid,
		Shared:          mount.Shared || mount.Master,
		OwnMount:        mount.Point == resolved,
	}, nil
}

// stageVolumeID names the filesystem's own id.
func stageVolumeID(fsid [2]int32) string {
	return fmt.Sprintf("%08x:%08x", uint32(fsid[0]), uint32(fsid[1]))
}

// verifyStageSlot checks that the identity describes a slot this build
// accepts.
//
// The service identity is the one the payload runs as, so the slot has
// to belong to it: a slot that other users may write into is not a
// slot, and a slot nobody but the service identity may write into is
// not usable either.
func verifyStageSlot(identity stageSlotIdentity, serviceUID int) error {
	if identity.Path == "" {
		return fmt.Errorf("%w: the stage slot has no path", ErrInvalid)
	}
	if identity.Shared {
		return fmt.Errorf("%w: the stage slot %s is on a shared filesystem", ErrConfinementUnavailable, identity.Path)
	}
	if !identity.OwnMount && identity.MountPoint == "" {
		return fmt.Errorf("%w: the stage slot %s is an ordinary directory on a shared filesystem", ErrConfinementUnavailable, identity.Path)
	}
	switch identity.FSType {
	case "tmpfs", "ramfs":
		return fmt.Errorf("%w: the stage slot %s is a %s and loses its content when the last reference goes away", ErrConfinementUnavailable, identity.Path, identity.FSType)
	case "overlay":
		return fmt.Errorf("%w: the stage slot %s is on an overlay filesystem, which is shared", ErrConfinementUnavailable, identity.Path)
	}
	if identity.TotalBytes > stageAllocatedCap {
		return fmt.Errorf("%w: the stage slot %s holds %d bytes, over the %d byte cap", ErrConfinementUnavailable, identity.Path, identity.TotalBytes, int64(stageAllocatedCap))
	}
	if identity.TotalInodes > stageEntriesCap {
		return fmt.Errorf("%w: the stage slot %s has %d inodes, over the %d cap", ErrConfinementUnavailable, identity.Path, identity.TotalInodes, int64(stageEntriesCap))
	}
	if serviceUID > 0 && identity.OwnerUID != uint32(serviceUID) {
		return fmt.Errorf("%w: the stage slot %s is owned by uid %d, not by the service identity %d", ErrConfinementUnavailable, identity.Path, identity.OwnerUID, serviceUID)
	}
	return nil
}

// admitStageSlot re-reads the identity of the slot and compares it with
// the one that was admitted. A slot whose mount source was swapped is
// not the slot that was admitted.
func admitStageSlot(admitted stageSlotIdentity, serviceUID int) error {
	current, err := stageSlotObserver(admitted.Path)
	if err != nil {
		return fmt.Errorf("%w: the stage slot %s cannot be read again: %v", ErrConfinementUnavailable, admitted.Path, err)
	}
	if err := verifyStageSlot(current, serviceUID); err != nil {
		return err
	}
	if current.Device != admitted.Device {
		return fmt.Errorf("%w: the stage slot %s now lives on %s, not on %s", ErrConfinementUnavailable, admitted.Path, current.Device, admitted.Device)
	}
	if current.Source != admitted.Source {
		return fmt.Errorf("%w: the stage slot %s is now mounted from %s, not from %s", ErrConfinementUnavailable, admitted.Path, current.Source, admitted.Source)
	}
	if current.VolumeID != admitted.VolumeID {
		return fmt.Errorf("%w: the stage slot %s now has the volume id %s, not %s", ErrConfinementUnavailable, admitted.Path, current.VolumeID, admitted.VolumeID)
	}
	if current.FSType != admitted.FSType {
		return fmt.Errorf("%w: the stage slot %s is now a %s, not a %s", ErrConfinementUnavailable, admitted.Path, current.FSType, admitted.FSType)
	}
	if current.TotalBytes != admitted.TotalBytes || current.TotalInodes != admitted.TotalInodes {
		return fmt.Errorf("%w: the stage slot %s is no longer the bounded filesystem that was admitted", ErrConfinementUnavailable, admitted.Path)
	}
	if current.DirectoryDevice != admitted.DirectoryDevice || current.DirectoryInode != admitted.DirectoryInode {
		return fmt.Errorf("%w: the stage slot %s is no longer the directory that was admitted", ErrConfinementUnavailable, admitted.Path)
	}
	return nil
}

// syncStageSlot syncs the contents of the slot and its directory
// chains, deepest directory first. A copy that was not synced is not
// evidence of anything, so this runs before the contents are read back.
func syncStageSlot(root string) error {
	var directories []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			directories = append(directories, path)
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		return syncStageFile(path)
	})
	if err != nil {
		return fmt.Errorf("sync the stage slot %s: %w", root, err)
	}
	for index := len(directories) - 1; index >= 0; index-- {
		if err := syncStageFile(directories[index]); err != nil {
			return fmt.Errorf("sync the stage slot %s: %w", root, err)
		}
	}
	return nil
}

// syncStageFile syncs one file or directory.
func syncStageFile(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	return file.Sync()
}

// probeStageSlot measures the bounded slot the host provides. The
// probe runs on every admission and keeps nothing.
func (s *Stager) probeStageSlot() []Reason {
	if s.cfg.StageSlot == "" {
		return []Reason{{
			Code:   ReasonNoBoundedSlot,
			Step:   ProbeStepWritable,
			Detail: "the host provides no bounded stage slot",
		}}
	}
	identity, err := stageSlotObserver(s.cfg.StageSlot)
	if err != nil {
		return []Reason{{
			Code:   ReasonNoBoundedSlot,
			Step:   ProbeStepWritable,
			Errno:  errnoOf(err),
			Detail: fmt.Sprintf("the stage slot %s cannot be read: %v", s.cfg.StageSlot, err),
		}}
	}
	if err := verifyStageSlot(identity, s.cfg.ServiceUID); err != nil {
		return []Reason{{
			Code:   ReasonNoBoundedSlot,
			Step:   ProbeStepWritable,
			Errno:  errnoOf(err),
			Detail: err.Error(),
		}}
	}
	return nil
}

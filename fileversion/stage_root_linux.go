//go:build linux && amd64

package fileversion

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

func buildStageRoot(req stageRequest) error {
	if err := verifyStageMountpoint(req.Mountpoint); err != nil {
		return err
	}
	if err := sysMount("", "/", "", mountRecursive|mountPrivate, ""); err != nil {
		return fmt.Errorf("private root: %w", err)
	}
	if err := sysMount("tmpfs", req.Mountpoint, "tmpfs", mountNoSUID|mountNoDEV, stageRootSize); err != nil {
		return fmt.Errorf("root filesystem: %w", err)
	}
	if err := stagePrepareDirectories(req); err != nil {
		return err
	}
	if err := req.Runtime.install(req.Mountpoint); err != nil {
		return err
	}
	if err := stageBindCopy(req); err != nil {
		return err
	}
	temporary := filepath.Join(req.Mountpoint, stageTempPoint)
	if err := sysMount("tmpfs", temporary, "tmpfs", mountNoSUID|mountNoDEV|mountNoExec, stageTempSize); err != nil {
		return fmt.Errorf("temp filesystem: %w", err)
	}
	return stagePivotRoot(req)
}
func verifyStageMountpoint(mountpoint string) error {
	if !filepath.IsAbs(mountpoint) {
		return fmt.Errorf("%w: the mountpoint is not an absolute path", ErrInvalid)
	}
	info, err := os.Stat(mountpoint)
	if err != nil {
		return fmt.Errorf("mountpoint %s: %w", mountpoint, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: the mountpoint %s is not a directory", ErrInvalid, mountpoint)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%w: the mountpoint %s is reachable by others", ErrInvalid, mountpoint)
	}
	entries, err := os.ReadDir(mountpoint)
	if err != nil {
		return fmt.Errorf("mountpoint %s: %w", mountpoint, err)
	}
	if len(entries) != 0 {
		return fmt.Errorf("%w: the mountpoint %s is not empty", ErrInvalid, mountpoint)
	}
	return nil
}
func stagePrepareDirectories(req stageRequest) error {
	directories := []string{
		filepath.Join(req.Mountpoint, stageTempPoint),
		filepath.Join(req.Mountpoint, stageOldRootPath),
		filepath.Join(req.Mountpoint, req.Workspace),
	}
	for _, directory := range directories {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			return fmt.Errorf("root directory %s: %w", directory, err)
		}
	}
	return nil
}
func stageBindCopy(req stageRequest) error {
	if err := stageRejectSubmounts(req.SlotTree); err != nil {
		return err
	}
	target := filepath.Join(req.Mountpoint, req.Workspace)
	if err := sysMount(req.SlotTree, target, "", mountBind, ""); err != nil {
		return fmt.Errorf("bind the copy: %w", err)
	}
	flags := uintptr(mountBind | mountRemount | mountNoSUID | mountNoDEV | mountNoExec)
	if req.ReadOnly {
		flags |= mountReadOnly
	}
	if err := sysMount("", target, "", flags, ""); err != nil {
		return fmt.Errorf("tighten the copy: %w", err)
	}
	return nil
}
func stageRejectSubmounts(slotTree string) error {
	mounts, err := hostMounts()
	if err != nil {
		return err
	}
	for _, mount := range mounts {
		if mount.Point == slotTree || strings.HasPrefix(mount.Point, slotTree+"/") {
			return fmt.Errorf("%w: the copy %s carries the mount %s", ErrInvalid, slotTree, mount.Point)
		}
	}
	return nil
}
func stagePivotRoot(req stageRequest) error {
	if err := syscall.Chdir(req.Mountpoint); err != nil {
		return fmt.Errorf("enter the root: %w", err)
	}
	if err := sysPivotRoot(req.Mountpoint, filepath.Join(req.Mountpoint, stageOldRootPath)); err != nil {
		return fmt.Errorf("pivot_root: %w", err)
	}
	if err := syscall.Chdir(stageRootPoint); err != nil {
		return fmt.Errorf("enter the new root: %w", err)
	}
	if err := sysUmount2(stageOldRootPath, mntDetach); err != nil {
		return fmt.Errorf("detach the old root: %w", err)
	}
	if err := os.Remove(stageOldRootPath); err != nil {
		return fmt.Errorf("remove the old root: %w", err)
	}
	flags := uintptr(mountBind | mountRemount | mountReadOnly | mountNoSUID | mountNoDEV)
	if err := sysMount("", stageRootPoint, "", flags, ""); err != nil {
		return fmt.Errorf("read-only root: %w", err)
	}
	if err := syscall.Chdir(req.Workspace); err != nil {
		return fmt.Errorf("enter the workspace: %w", err)
	}
	return nil
}

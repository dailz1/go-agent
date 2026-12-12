//go:build linux && amd64

package fileversion

import (
	"syscall"
	"unsafe"
)

// openHow is the kernel's struct open_how.
type openHow struct {
	Flags   uint64
	Mode    uint64
	Resolve uint64
}

// statfsResult is the kernel's struct statfs. The frozen syscall
// package hides the filesystem id behind an unexported field, so the
// kernel's own layout is declared here.
type statfsResult struct {
	Type    int64
	Bsize   int64
	Blocks  uint64
	Bfree   uint64
	Bavail  uint64
	Files   uint64
	Ffree   uint64
	Fsid    [2]int32
	Namelen int64
	Frsize  int64
	Flags   int64
	Spare   [4]int64
}

// The openat2 resolution flags of the host-side traversal.
const (
	resolveNoXDev       = 0x01
	resolveNoMagicLinks = 0x02
	resolveNoSymlinks   = 0x04
	resolveBeneath      = 0x08
	resolveInRoot       = 0x10
	resolveCached       = 0x20
)

// The open flags the staging area uses.
const (
	openDirectory = 0x10000
	openNoFollow  = 0x20000
	openCloexec   = 0x80000
	openPath      = 0x200000

	// atFDCWD addresses the directory the caller is in.
	atFDCWD = -100
)

// sysOpenat2 opens path relative to dirfd under the given resolution
// rules.
func sysOpenat2(dirfd int, path string, how *openHow) (int, error) {
	pathPtr, err := syscall.BytePtrFromString(path)
	if err != nil {
		return -1, err
	}
	fd, _, errno := syscall.Syscall(syscallOpenat2,
		uintptr(dirfd),
		uintptr(unsafe.Pointer(pathPtr)),
		uintptr(unsafe.Pointer(how)))
	if errno != 0 {
		return -1, errno
	}
	return int(fd), nil
}

// sysCloseRange closes the descriptors in [first, last].
func sysCloseRange(first, last uint, flags int) error {
	_, _, errno := syscall.Syscall(syscallCloseRange,
		uintptr(first),
		uintptr(last),
		uintptr(flags))
	if errno != 0 {
		return errno
	}
	return nil
}

// sysUnlinkat removes a name relative to a directory descriptor.
func sysUnlinkat(dirfd int, path string, flags int) error {
	pathPtr, err := syscall.BytePtrFromString(path)
	if err != nil {
		return err
	}
	_, _, errno := syscall.Syscall(syscallUnlinkat,
		uintptr(dirfd),
		uintptr(unsafe.Pointer(pathPtr)),
		uintptr(flags))
	if errno != 0 {
		return errno
	}
	return nil
}

// sysPidfdOpen opens a pidfd for a process.
func sysPidfdOpen(pid int, flags uint) (int, error) {
	fd, _, errno := syscall.Syscall(syscallPidfdOpen,
		uintptr(pid),
		uintptr(flags),
		0)
	if errno != 0 {
		return -1, errno
	}
	return int(fd), nil
}

// sysPidfdSendSignal sends a signal through a pidfd.
func sysPidfdSendSignal(pidfd int, signal syscall.Signal, flags uint) error {
	_, _, errno := syscall.Syscall6(syscallPidfdSendSignal,
		uintptr(pidfd),
		uintptr(signal),
		0,
		uintptr(flags),
		0,
		0)
	if errno != 0 {
		return errno
	}
	return nil
}

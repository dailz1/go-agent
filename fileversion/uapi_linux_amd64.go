//go:build linux && amd64

package fileversion

import (
	"syscall"
	"unsafe"
)

// This file freezes the small set of kernel interfaces the confined
// staging area needs and the frozen syscall package does not carry:
// the raw system call numbers, the struct layouts behind them and the
// flag constants.
//
// Only the standard library is used. There is no x/sys, no cgo and no
// kernel change. The numbers are checked against the kernel's own table
// (arch/x86/entry/syscalls/syscall_64.tbl) by
// TestUAPIConstantsMatchKernelTable, so changing one of them fails the
// build's tests.

// The raw system call numbers, as the kernel's table lists them. The
// five the frozen syscall package also carries are repeated here on
// purpose: one table can then be checked against the kernel's.
const (
	syscallClone           = 56
	syscallPtrace          = 101
	syscallStatfs          = 137
	syscallPivotRoot       = 155
	syscallPrctl           = 157
	syscallMount           = 165
	syscallUmount2         = 166
	syscallSeccomp         = 317
	syscallPidfdSendSignal = 424
	syscallIOUringSetup    = 425
	syscallCopyFileRange   = 326
	syscallPidfdOpen       = 434
	syscallCloseRange      = 436
	syscallOpenat2         = 437
	syscallUnlinkat        = 263
)

// The flags of the removal call that takes a directory apart.
const (
	// atRemoveDir removes an empty directory instead of a file.
	atRemoveDir = 0x200
)

// The kind of identifier the wait takes. The pidfd kind names the
// process behind a pidfd, which is how a wait finds out that a process
// is gone without reaping it.
const (
	// syscallPoll waits for a descriptor to become ready.
	syscallPoll = 7
)

// The events the poll waits for.
const (
	// stagePollIn asks whether a descriptor can be read.
	stagePollIn = 0x001
)

// stagePollFd is the kernel's struct pollfd.
type stagePollFd struct {
	Fd      int32
	Events  int16
	Revents int16
}

// stagePidfdExited reports whether the process behind a pidfd reached a
// terminal state.
//
// The descriptor of a process becomes readable when the process is
// gone, and it stays readable afterwards. The check waits for the
// descriptor and never reaps anything.
func stagePidfdExited(pidfd int) bool {
	descriptors := []stagePollFd{{Fd: int32(pidfd), Events: stagePollIn}}
	_, _, errno := syscall.Syscall(syscallPoll,
		uintptr(unsafe.Pointer(&descriptors[0])),
		uintptr(len(descriptors)),
		0)
	if errno != 0 {
		return false
	}
	return descriptors[0].Revents != 0
}

// sysStatfs reads the statistics of the filesystem a path lives on.
func sysStatfs(path string) (statfsResult, error) {
	pathPtr, err := syscall.BytePtrFromString(path)
	if err != nil {
		return statfsResult{}, err
	}
	var result statfsResult
	_, _, errno := syscall.Syscall(syscallStatfs,
		uintptr(unsafe.Pointer(pathPtr)),
		uintptr(unsafe.Pointer(&result)),
		0)
	if errno != 0 {
		return statfsResult{}, errno
	}
	return result, nil
}

// sysPivotRoot makes newRoot the root of the mount namespace and moves
// the old root to putOld.
func sysPivotRoot(newRoot, putOld string) error {
	newRootPtr, err := syscall.BytePtrFromString(newRoot)
	if err != nil {
		return err
	}
	putOldPtr, err := syscall.BytePtrFromString(putOld)
	if err != nil {
		return err
	}
	_, _, errno := syscall.Syscall(syscallPivotRoot,
		uintptr(unsafe.Pointer(newRootPtr)),
		uintptr(unsafe.Pointer(putOldPtr)),
		0)
	if errno != 0 {
		return errno
	}
	return nil
}

// sysMount mounts source on target.
func sysMount(source, target, filesystemType string, flags uintptr, data string) error {
	sourcePtr, err := syscall.BytePtrFromString(source)
	if err != nil {
		return err
	}
	targetPtr, err := syscall.BytePtrFromString(target)
	if err != nil {
		return err
	}
	typePtr, err := syscall.BytePtrFromString(filesystemType)
	if err != nil {
		return err
	}
	dataPtr, err := syscall.BytePtrFromString(data)
	if err != nil {
		return err
	}
	_, _, errno := syscall.Syscall6(syscallMount,
		uintptr(unsafe.Pointer(sourcePtr)),
		uintptr(unsafe.Pointer(targetPtr)),
		uintptr(unsafe.Pointer(typePtr)),
		flags,
		uintptr(unsafe.Pointer(dataPtr)),
		0)
	if errno != 0 {
		return errno
	}
	return nil
}

// sysUmount2 unmounts target.
func sysUmount2(target string, flags int) error {
	targetPtr, err := syscall.BytePtrFromString(target)
	if err != nil {
		return err
	}
	_, _, errno := syscall.Syscall(syscallUmount2,
		uintptr(unsafe.Pointer(targetPtr)),
		uintptr(flags),
		0)
	if errno != 0 {
		return errno
	}
	return nil
}

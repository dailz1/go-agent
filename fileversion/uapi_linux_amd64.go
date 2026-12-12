//go:build linux && amd64

package fileversion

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

import (
	"syscall"
	"unsafe"
)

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

// sockFilter is the kernel's struct sock_filter, one instruction of a
// seccomp filter program.
type sockFilter struct {
	Code uint16
	Jt   uint8
	Jf   uint8
	K    uint32
}

// sockFprog is the kernel's struct sock_fprog.
type sockFprog struct {
	Len    uint16
	Filter *sockFilter
}

// The namespace clone flags of the confined profile.
const (
	cloneNewNS      = 0x00020000
	cloneNewCgroup  = 0x02000000
	cloneNewUTS     = 0x04000000
	cloneNewIPC     = 0x08000000
	cloneNewUser    = 0x10000000
	cloneNewPID     = 0x20000000
	cloneNewNetwork = 0x40000000
)

// The mount flags of the confined profile.
const (
	mountReadOnly   = 1
	mountNoSUID     = 2
	mountNoDEV      = 4
	mountNoExec     = 8
	mountRemount    = 32
	mountBind       = 4096
	mountRecursive  = 16384
	mountUnbindable = 1 << 17
	mountPrivate    = 1 << 18
	mountSlave      = 1 << 19
	mountShared     = 1 << 20
)

// The umount2 flags.
const (
	mntForce  = 1
	mntDetach = 2
)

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

// The seccomp modes, filter flags and return actions.
const (
	seccompSetModeFilter   = 1
	seccompFilterFlagTSync = 1 << 0

	seccompRetKillProcess = 0x80000000
	seccompRetKillThread  = 0x00000000
	seccompRetTrap        = 0x00030000
	seccompRetErrno       = 0x00050000
	seccompRetUserNotif   = 0x7fc00000
	seccompRetTrace       = 0x7ff00000
	seccompRetLog         = 0x7ffc0000
	seccompRetAllow       = 0x7fff0000
)

// The prctl options the wrapper needs.
const (
	prctlSetDumpable   = 4
	prctlGetSeccomp    = 21
	prctlSetSeccomp    = 22
	prctlCapBsetRead   = 23
	prctlCapBsetDrop   = 24
	prctlSetNoNewPrivs = 38
)

// The close_range flags.
const (
	closeRangeUnshare = 1 << 1
	closeRangeCloexec = 1 << 2
)

// The pidfd_send_signal flags.
const (
	pidfdSignalThread       = 1 << 0
	pidfdSignalThreadGroup  = 1 << 1
	pidfdSignalProcessGroup = 1 << 2
)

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

// sysSeccompSetModeFilter installs a seccomp filter program.
func sysSeccompSetModeFilter(program *sockFprog) error {
	_, _, errno := syscall.Syscall(syscallSeccomp,
		uintptr(seccompSetModeFilter),
		0,
		uintptr(unsafe.Pointer(program)))
	if errno != 0 {
		return errno
	}
	return nil
}

// sysPrctl calls prctl with its five arguments.
func sysPrctl(option int, arg2, arg3, arg4, arg5 uintptr) error {
	_, _, errno := syscall.Syscall6(syscallPrctl,
		uintptr(option),
		arg2,
		arg3,
		arg4,
		arg5,
		0)
	if errno != 0 {
		return errno
	}
	return nil
}

//go:build linux && amd64

package fileversion

import (
	"syscall"
	"unsafe"
)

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

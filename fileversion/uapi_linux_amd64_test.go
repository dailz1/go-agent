//go:build linux && amd64

package fileversion

import (
	"testing"
	"unsafe"
)

// The kernel's own table of x86_64 system call numbers:
// arch/x86/entry/syscalls/syscall_64.tbl. The declarations are checked
// against it, so a number that drifts fails the test.
var kernelSyscallNumbers = map[string]uintptr{
	"clone":             56,
	"ptrace":            101,
	"statfs":            137,
	"pivot_root":        155,
	"prctl":             157,
	"mount":             165,
	"umount2":           166,
	"seccomp":           317,
	"pidfd_send_signal": 424,
	"io_uring_setup":    425,
	"copy_file_range":   326,
	"pidfd_open":        434,
	"close_range":       436,
	"openat2":           437,
}

func TestUAPIConstantsMatchKernelTable(t *testing.T) {
	declared := map[string]uintptr{
		"clone":             syscallClone,
		"ptrace":            syscallPtrace,
		"statfs":            syscallStatfs,
		"pivot_root":        syscallPivotRoot,
		"prctl":             syscallPrctl,
		"mount":             syscallMount,
		"umount2":           syscallUmount2,
		"seccomp":           syscallSeccomp,
		"pidfd_send_signal": syscallPidfdSendSignal,
		"io_uring_setup":    syscallIOUringSetup,
		"copy_file_range":   syscallCopyFileRange,
		"pidfd_open":        syscallPidfdOpen,
		"close_range":       syscallCloseRange,
		"openat2":           syscallOpenat2,
	}
	for name, want := range kernelSyscallNumbers {
		got, ok := declared[name]
		if !ok {
			t.Errorf("the system call %s is not declared", name)
			continue
		}
		if got != want {
			t.Errorf("the system call %s is declared as %d, the kernel table says %d", name, got, want)
		}
	}
}

func TestUAPIStructLayoutsMatchTheKernel(t *testing.T) {
	if got := unsafe.Sizeof(openHow{}); got != 24 {
		t.Errorf("struct open_how is %d bytes, the kernel's is 24", got)
	}
	if got := unsafe.Sizeof(sockFilter{}); got != 8 {
		t.Errorf("struct sock_filter is %d bytes, the kernel's is 8", got)
	}
	if got := unsafe.Sizeof(sockFprog{}); got != 16 {
		t.Errorf("struct sock_fprog is %d bytes, the kernel's is 16", got)
	}
}

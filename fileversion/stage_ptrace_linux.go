//go:build linux && amd64

package fileversion

// This file holds the kernel's tracing interface as the observer uses
// it: the ptrace requests and options, the layout of the system call
// information the kernel hands over, and the four calls the observer
// makes.
//
// The raw wait status is decoded by the caller and not by the syscall
// package: with the syscall-good option a system call stop carries the
// trace-breakpoint trap with the good bit set, and the package's
// helpers do not tell that apart from an ordinary trap.

import (
	"encoding/binary"
	"runtime"
	"syscall"
	"unsafe"
)

// The ptrace requests the observer uses.
const (
	ptraceContinue       = 7
	ptraceSyscall        = 24
	ptraceSetOptions     = 0x4200
	ptraceGetEventMsg    = 0x4201
	ptraceGetSyscallInfo = 0x420e
)

// The ptrace options the observer sets at the first exec stop.
const (
	ptraceOptionTraceFork    = 0x001
	ptraceOptionTraceVFork   = 0x002
	ptraceOptionTraceClone   = 0x004
	ptraceOptionTraceExec    = 0x008
	ptraceOptionTraceSysgood = 0x020
	ptraceOptionExitKill     = 0x040
)

// The ptrace events the observer follows.
const (
	ptraceEventFork  = 1
	ptraceEventVFork = 2
	ptraceEventClone = 3
	ptraceEventExec  = 4
	ptraceEventStop  = 128
)

// The kinds of stop GET_SYSCALL_INFO reports.
const (
	ptraceSyscallInfoNone  = 0
	ptraceSyscallInfoEntry = 1
	ptraceSyscallInfoExit  = 2
)

// The layout of the kernel's struct ptrace_syscall_info. The union at
// its end holds two members of different shapes, so its fields are
// read by offset.
const (
	stageSyscallInfoSize          = 88
	stageSyscallInfoOpOffset      = 0
	stageSyscallInfoEntryNrOffset = 24
	stageSyscallInfoEntryArgs     = 32
	stageSyscallInfoExitRval      = 24
	stageSyscallInfoExitFailed    = 32
)

// stageSyscallInfo is the kernel's struct ptrace_syscall_info.
type stageSyscallInfo struct {
	raw [stageSyscallInfoSize]byte
}

// op reports what kind of stop this is.
func (i *stageSyscallInfo) op() int {
	return int(i.raw[stageSyscallInfoOpOffset])
}

// entry reports the system call number and the arguments of the call
// that is entering the kernel.
func (i *stageSyscallInfo) entry() (uint64, [6]uint64) {
	var arguments [6]uint64
	number := binary.LittleEndian.Uint64(i.raw[stageSyscallInfoEntryNrOffset:])
	for index := range arguments {
		offset := stageSyscallInfoEntryArgs + index*8
		arguments[index] = binary.LittleEndian.Uint64(i.raw[offset:])
	}
	return number, arguments
}

// exit reports the result of the call that is leaving the kernel.
func (i *stageSyscallInfo) exit() (int64, bool) {
	result := int64(binary.LittleEndian.Uint64(i.raw[stageSyscallInfoExitRval:]))
	failed := i.raw[stageSyscallInfoExitFailed] != 0
	return result, failed
}

// stagePtrace makes one ptrace request.
func stagePtrace(request int, pid int, address uintptr, data uintptr) (uintptr, error) {
	result, _, errno := syscall.Syscall6(syscallPtrace,
		uintptr(request), uintptr(pid), address, data, 0, 0)
	if errno != 0 {
		return 0, errno
	}
	return result, nil
}

// stageSyscallInfoOf reads the system call information of a stopped
// tracee.
func stageSyscallInfoOf(pid int) (stageSyscallInfo, bool) {
	var info stageSyscallInfo
	size, err := stagePtrace(ptraceGetSyscallInfo, pid, unsafe.Sizeof(info), uintptr(unsafe.Pointer(&info)))
	runtime.KeepAlive(&info)
	if err != nil || size == 0 {
		return stageSyscallInfo{}, false
	}
	return info, true
}

// stageEventMessage reads the message of a ptrace event, which is the
// identifier of the new tracee for a fork.
func stageEventMessage(pid int) (int, error) {
	var message uint64
	if _, err := stagePtrace(ptraceGetEventMsg, pid, 0, uintptr(unsafe.Pointer(&message))); err != nil {
		return 0, err
	}
	runtime.KeepAlive(&message)
	return int(message), nil
}

// stageSetTraceOptions sets the tracing options of a tracee.
//
// The exit-kill option is what makes the run die with the observer, so
// a run never outlives the trace that watches it. A kernel that
// refuses the option still gets the rest.
func stageSetTraceOptions(pid int) error {
	options := uintptr(ptraceOptionTraceFork | ptraceOptionTraceVFork | ptraceOptionTraceClone |
		ptraceOptionTraceExec | ptraceOptionTraceSysgood | ptraceOptionExitKill)
	if _, err := stagePtrace(ptraceSetOptions, pid, 0, options); err != nil {
		if _, retry := stagePtrace(ptraceSetOptions, pid, 0, options&^uintptr(ptraceOptionExitKill)); retry != nil {
			return err
		}
	}
	return nil
}

// stageResume lets a tracee run on to its next stop.
func stageResume(pid int) error {
	_, err := stagePtrace(ptraceSyscall, pid, 0, 0)
	return err
}

// stageResumeWithSignal lets a tracee run on and delivers the signal
// that stopped it.
func stageResumeWithSignal(pid int, signal syscall.Signal) error {
	_, err := stagePtrace(ptraceSyscall, pid, 0, uintptr(signal))
	return err
}

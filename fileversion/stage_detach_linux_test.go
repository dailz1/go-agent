//go:build linux && amd64

package fileversion

// This file holds the detached writer of the stage tests.
//
// The writer is what a command leaves behind when it forks twice and
// leaves its session: a process that is still inside the namespace and
// still holds a descriptor of the stage. The stop proof has to end it,
// and the test watches it through a pidfd.

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// runStageHolder runs the detached writer. It opens the stage file
// without the close-on-exec flag, so the descriptor survives, it
// announces its own process number, and it never returns.
func runStageHolder(args []string) int {
	if len(args) < 2 {
		fmt.Fprintf(os.Stderr, "fileversion: the writer needs a path and an announcement\n")
		return 2
	}
	descriptor, err := syscall.Open(args[0], syscall.O_RDONLY, 0)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fileversion: the writer cannot open %s: %v\n", args[0], err)
		return 3
	}
	defer syscall.Close(descriptor)
	if err := os.WriteFile(args[1], []byte(strconv.Itoa(syscall.Getpid())), 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "fileversion: the writer cannot announce itself: %v\n", err)
		return 4
	}
	for {
		time.Sleep(time.Second)
	}
}

// stageRunDetach makes the detached writer and waits for the gate.
//
// The command forks twice: the first child leaves the session and the
// second child becomes the writer. The writer is announced by itself,
// because only it knows the process number it carries inside the
// namespace.
func stageRunDetach(op stageProbeOp) stageProbeOpResult {
	result := stageProbeOpResult{Kind: op.Kind, Path: op.Path}
	if err := stageForkWriter(op.Path, op.Announce); err != nil {
		result.Err = err.Error()
		return result
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(op.Gate); err == nil {
			result.OK = true
			return result
		}
		if time.Now().After(deadline) {
			result.Err = "the gate did not arrive"
			return result
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// stageRunWait waits for the gate of the stage to arrive. The command
// stays inside the stage while it waits, so the launcher owns a run
// that is still there.
func stageRunWait(op stageProbeOp) stageProbeOpResult {
	result := stageProbeOpResult{Kind: op.Kind, Path: op.Path}
	deadline := time.Now().Add(60 * time.Second)
	for {
		if _, err := os.Stat(op.Gate); err == nil {
			result.OK = true
			return result
		}
		if time.Now().After(deadline) {
			result.Err = "the gate did not arrive"
			return result
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// stageForkWriter forks the detached writer. It returns the process
// number of the first child, which is not the writer itself.
func stageForkWriter(path, announce string) error {
	pid, _, errno := syscall.RawSyscall(syscall.SYS_CLONE, uintptr(syscall.SIGCHLD), 0, 0)
	if errno != 0 {
		return errno
	}
	if pid == 0 {
		stageForkWriterChild(path, announce)
	}
	return nil
}

// stageForkWriterChild runs in the first child: it leaves the session,
// forks the writer and exits. Nothing here touches the runtime, because
// the child of a fork may only make system calls.
func stageForkWriterChild(path, announce string) {
	syscall.RawSyscall(syscall.SYS_SETSID, 0, 0, 0)
	writer, _, errno := syscall.RawSyscall(syscall.SYS_CLONE, uintptr(syscall.SIGCHLD), 0, 0)
	if errno != 0 {
		syscall.RawSyscall(syscall.SYS_EXIT, 1, 0, 0)
	}
	if writer == 0 {
		stageExecHolder(path, announce)
	}
	syscall.RawSyscall(syscall.SYS_EXIT, 0, 0, 0)
}

// stageExecHolder replaces the writer with the program that holds the
// descriptor of the stage.
func stageExecHolder(path, announce string) {
	program := stageHolderProgram
	arguments := []string{program, stageHolderArgument, path, announce}
	environment := []string{"PATH=/usr/bin:/bin"}
	programPointer, err := syscall.BytePtrFromString(program)
	if err != nil {
		syscall.RawSyscall(syscall.SYS_EXIT, 126, 0, 0)
	}
	argumentPointers := make([]uintptr, len(arguments)+1)
	for index, argument := range arguments {
		pointer, err := syscall.BytePtrFromString(argument)
		if err != nil {
			syscall.RawSyscall(syscall.SYS_EXIT, 126, 0, 0)
		}
		argumentPointers[index] = uintptr(unsafe.Pointer(pointer))
	}
	environmentPointers := make([]uintptr, len(environment)+1)
	for index, entry := range environment {
		pointer, err := syscall.BytePtrFromString(entry)
		if err != nil {
			syscall.RawSyscall(syscall.SYS_EXIT, 126, 0, 0)
		}
		environmentPointers[index] = uintptr(unsafe.Pointer(pointer))
	}
	syscall.RawSyscall(syscall.SYS_EXECVE,
		uintptr(unsafe.Pointer(programPointer)),
		uintptr(unsafe.Pointer(&argumentPointers[0])),
		uintptr(unsafe.Pointer(&environmentPointers[0])))
	syscall.RawSyscall(syscall.SYS_EXIT, 127, 0, 0)
}

// stageFindNamespaceProcess returns the host process number of the
// process that carries the given number inside the given namespace.
func stageFindNamespaceProcess(namespace uint64, inner int) (int, bool) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, false
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		link, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/pid", pid))
		if err != nil {
			continue
		}
		inode, err := stageNamespaceInode(link)
		if err != nil || inode != namespace {
			continue
		}
		fields, err := stageNamespaceIDsOf(pid)
		if err != nil {
			continue
		}
		if len(fields) == 0 {
			continue
		}
		number, err := strconv.Atoi(fields[len(fields)-1])
		if err != nil {
			continue
		}
		if number == inner {
			return pid, true
		}
	}
	return 0, false
}

// stageNamespaceIDsOf reads the process numbers of a process in every
// namespace it belongs to.
func stageNamespaceIDsOf(pid int) ([]string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "NSpid:") {
			return strings.Fields(strings.TrimPrefix(line, "NSpid:")), nil
		}
	}
	return nil, fmt.Errorf("the status of %d names no namespace", pid)
}

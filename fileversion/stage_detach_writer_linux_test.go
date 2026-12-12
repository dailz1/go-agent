//go:build linux && amd64

package fileversion

// This file holds the detached writer of the stage tests and the
// command the init holds.
//
// The init holds a command and a writer. The command returns when the
// test says so, and the writer is what a command leaves behind when it
// forks twice and leaves its session: a process that is still inside
// the namespace and still holds a descriptor of the stage.
//
// The writer does nothing until the test says the proof is granted. If
// it is still alive then, it writes into the stage, and the test sees
// it: a proof that was granted too early leaves a writer that may
// still change the stage.

import (
	"fmt"
	"os"
	"strconv"
	"syscall"
	"time"
	"unsafe"
)

// runStageWriter runs the detached writer.
//
// It opens the stage file for writing without the close-on-exec flag,
// so the descriptor of the stage survives, it announces its own
// process number, and it waits for the gate that says the proof is
// granted. It then writes into the stage: a sentinel names it, and the
// staged bytes are replaced.
func runStageWriter(args []string) int {
	if len(args) < 3 {
		fmt.Fprintf(os.Stderr, "fileversion: the writer needs a file, a gate and an announcement\n")
		return 2
	}
	descriptor, err := syscall.Open(args[0], syscall.O_RDWR, 0)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fileversion: the writer cannot open %s: %v\n", args[0], err)
		return 3
	}
	defer syscall.Close(descriptor)
	if err := os.WriteFile(args[2], []byte(strconv.Itoa(syscall.Getpid())), 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "fileversion: the writer cannot announce itself: %v\n", err)
		return 4
	}
	if !stageWaitForGate(args[1], 60*time.Second) {
		fmt.Fprintf(os.Stderr, "fileversion: the writer did not get the gate\n")
		return 5
	}
	if err := os.WriteFile(args[0]+".writer", []byte("written after the proof"), 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "fileversion: the writer cannot leave its sentinel: %v\n", err)
		return 6
	}
	if _, err := syscall.Write(int(descriptor), []byte("corrupted")); err != nil {
		fmt.Fprintf(os.Stderr, "fileversion: the writer cannot write into the stage: %v\n", err)
		return 7
	}
	_ = syscall.Fsync(int(descriptor))
	return 0
}

// runStageCommand runs the command the init holds.
//
// It returns when the gate says so. It is in a process group of its
// own, so a kill of that group does not reach the init of the
// namespace.
func runStageCommand(args []string) int {
	if len(args) < 1 {
		fmt.Fprintf(os.Stderr, "fileversion: the command needs a gate\n")
		return 2
	}
	if !stageWaitForGate(args[0], 60*time.Second) {
		fmt.Fprintf(os.Stderr, "fileversion: the command did not get the gate\n")
		return 5
	}
	return 0
}

// stageWaitForGate waits for a gate to appear. It reports whether the
// gate arrived before the deadline.
func stageWaitForGate(gate string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(gate); err == nil {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
}

// stageRunDetach makes the command and the detached writer of the
// stage.
//
// The init forks the command, which waits for its gate and then
// returns, and it forks the writer twice: the first child leaves the
// session and the second child becomes the writer. The init itself
// waits for its own gate, so the namespace stays alive as long as the
// proof has not been made.
func stageRunDetach(op stageProbeOp) stageProbeOpResult {
	result := stageProbeOpResult{Kind: op.Kind, Path: op.Path}
	if err := stageForkCommand(op.Gate); err != nil {
		result.Err = err.Error()
		return result
	}
	if err := stageForkWriter(op.Path, op.ActGate, op.Announce); err != nil {
		result.Err = err.Error()
		return result
	}
	if !stageWaitForGate(op.InitGate, 60*time.Second) {
		result.Err = "the init gate did not arrive"
		return result
	}
	result.OK = true
	return result
}

// stageForkCommand forks the command the init holds. The command is in
// a process group of its own.
func stageForkCommand(gate string) error {
	pid, _, errno := syscall.RawSyscall(syscall.SYS_CLONE, uintptr(syscall.SIGCHLD), 0, 0)
	if errno != 0 {
		return errno
	}
	if pid == 0 {
		syscall.RawSyscall(syscall.SYS_SETPGID, 0, 0, 0)
		stageExecRole(stageCommandArgument, gate)
	}
	return nil
}

// stageForkWriter forks the detached writer. It returns the process
// number of the first child, which is not the writer itself.
func stageForkWriter(path, gate, announce string) error {
	pid, _, errno := syscall.RawSyscall(syscall.SYS_CLONE, uintptr(syscall.SIGCHLD), 0, 0)
	if errno != 0 {
		return errno
	}
	if pid == 0 {
		stageForkWriterChild(path, gate, announce)
	}
	return nil
}

// stageForkWriterChild runs in the first child: it leaves the session,
// forks the writer and exits. Nothing here touches the runtime, because
// the child of a fork may only make system calls.
func stageForkWriterChild(path, gate, announce string) {
	syscall.RawSyscall(syscall.SYS_SETSID, 0, 0, 0)
	writer, _, errno := syscall.RawSyscall(syscall.SYS_CLONE, uintptr(syscall.SIGCHLD), 0, 0)
	if errno != 0 {
		syscall.RawSyscall(syscall.SYS_EXIT, 1, 0, 0)
	}
	if writer == 0 {
		stageExecRole(stageWriterArgument, path, gate, announce)
	}
	syscall.RawSyscall(syscall.SYS_EXIT, 0, 0, 0)
}

// stageExecRole replaces the process with the program of a role. The
// writer keeps its own output away from the stage, so the end of the
// stage's output pipe names the command and not the writer.
func stageExecRole(role string, arguments ...string) {
	program := stageHolderProgram
	argv := append([]string{program, role}, arguments...)
	environment := []string{"PATH=/usr/bin:/bin"}
	programPointer, err := syscall.BytePtrFromString(program)
	if err != nil {
		syscall.RawSyscall(syscall.SYS_EXIT, 126, 0, 0)
	}
	argumentPointers := make([]uintptr, len(argv)+1)
	for index, argument := range argv {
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
	if role == stageWriterArgument {
		null, err := syscall.Open("/dev/null", syscall.O_WRONLY, 0)
		if err == nil {
			syscall.RawSyscall(syscall.SYS_DUP2, uintptr(null), 1, 0)
			syscall.RawSyscall(syscall.SYS_DUP2, uintptr(null), 2, 0)
			syscall.RawSyscall(syscall.SYS_CLOSE, uintptr(null), 0, 0)
		}
	}
	syscall.RawSyscall(syscall.SYS_EXECVE,
		uintptr(unsafe.Pointer(programPointer)),
		uintptr(unsafe.Pointer(&argumentPointers[0])),
		uintptr(unsafe.Pointer(&environmentPointers[0])))
	syscall.RawSyscall(syscall.SYS_EXIT, 127, 0, 0)
}

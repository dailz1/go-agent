//go:build linux && amd64

package fileversion

// This file holds the readers of the machine's own facts about a
// process: its start time, the identifier of the boot it belongs to,
// the inode of its PID namespace and the process number of its thread
// group.
//
// A process number alone names nothing, because the kernel reuses the
// numbers. Everything here exists so that a later process with the same
// number cannot pass for the one that was armed.

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// readInitIdentity reads the identity of a process from the machine.
func readInitIdentity(pid int) (InitIdentity, error) {
	ticks, err := stageStartTicks(pid)
	if err != nil {
		return InitIdentity{}, err
	}
	namespace, err := stageNamespaceID(pid)
	if err != nil {
		return InitIdentity{}, err
	}
	boot, err := stageBootID()
	if err != nil {
		return InitIdentity{}, err
	}
	return InitIdentity{PID: pid, StartTicks: ticks, BootID: boot, NamespaceID: namespace}, nil
}

// stageBootID reads the identifier of the running boot.
func stageBootID() (string, error) {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", fmt.Errorf("the boot id cannot be read: %w", err)
	}
	boot := strings.TrimSpace(string(data))
	if boot == "" {
		return "", fmt.Errorf("%w: the boot id is empty", ErrInvalid)
	}
	return boot, nil
}

// stageNamespaceID reads the inode of a process's PID namespace.
func stageNamespaceID(pid int) (uint64, error) {
	link, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/pid", pid))
	if err != nil {
		return 0, fmt.Errorf("the pid namespace of %d cannot be read: %w", pid, err)
	}
	return stageNamespaceInode(link)
}

// stageNamespaceInode parses the inode out of a namespace link.
func stageNamespaceInode(link string) (uint64, error) {
	start := strings.Index(link, "[")
	end := strings.Index(link, "]")
	if start < 0 || end <= start {
		return 0, fmt.Errorf("%w: the namespace link %q is malformed", ErrInvalid, link)
	}
	inode, err := strconv.ParseUint(link[start+1:end], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: the namespace link %q is malformed: %v", ErrInvalid, link, err)
	}
	return inode, nil
}

// stageStartTicks reads the start time of a process in clock ticks.
func stageStartTicks(pid int) (uint64, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, fmt.Errorf("the stat of %d cannot be read: %w", pid, err)
	}
	// The command name sits in parentheses and may hold spaces, so the
	// fields after it are counted from the closing parenthesis.
	text := string(data)
	close := strings.LastIndex(text, ")")
	if close < 0 {
		return 0, fmt.Errorf("%w: the stat of %d is malformed", ErrInvalid, pid)
	}
	fields := strings.Fields(text[close+1:])
	// The state is the first field after the name and the start time is
	// the twentieth field after it.
	if len(fields) < 20 {
		return 0, fmt.Errorf("%w: the stat of %d is malformed", ErrInvalid, pid)
	}
	ticks, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: the start time of %d is malformed: %v", ErrInvalid, pid, err)
	}
	return ticks, nil
}

// stageProcessTgid reads the thread group of a process.
func stageProcessTgid(pid int) (int, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0, fmt.Errorf("the status of %d cannot be read: %w", pid, err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "Tgid:") {
			continue
		}
		value := strings.TrimSpace(strings.TrimPrefix(line, "Tgid:"))
		tgid, err := strconv.Atoi(value)
		if err != nil {
			return 0, fmt.Errorf("%w: the thread group of %d is malformed: %v", ErrInvalid, pid, err)
		}
		return tgid, nil
	}
	return 0, fmt.Errorf("%w: the status of %d names no thread group", ErrInvalid, pid)
}

// openProcessPidfd opens the pidfd of a process.
//
// The pidfd of a thread is refused: it dies with the thread, and the
// proof needs the process.
func openProcessPidfd(pid int) (int, error) {
	tgid, err := stageProcessTgid(pid)
	if err != nil {
		return -1, err
	}
	if tgid != pid {
		return -1, fmt.Errorf("%w: %d is a thread, not a process", ErrInvalid, pid)
	}
	return sysPidfdOpen(pid, 0)
}

// stageInitPresent reports whether the init is still on the machine. A
// process that is gone is not proof of anything; it only says that
// there is nothing left to check.
func stageInitPresent(init InitIdentity) (bool, error) {
	if _, err := os.Stat(fmt.Sprintf("/proc/%d", init.PID)); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("%w: the init cannot be examined: %v", ErrConfinementUnavailable, err)
	}
	return true, nil
}

// verifyInitOutside checks the init from the trusted side: the process
// is still the one that was armed and it still lives in the namespace
// it was armed in.
func verifyInitOutside(init InitIdentity) error {
	if err := init.Validate(); err != nil {
		return err
	}
	boot, err := stageBootID()
	if err != nil {
		return err
	}
	if boot != init.BootID {
		return fmt.Errorf("%w: the init belongs to boot %s, not to %s", ErrOperationMismatch, init.BootID, boot)
	}
	ticks, err := stageStartTicks(init.PID)
	if err != nil {
		return fmt.Errorf("%w: the init cannot be examined again: %v", ErrConfinementUnavailable, err)
	}
	if ticks != init.StartTicks {
		return fmt.Errorf("%w: the process number %d was reused", ErrConfinementUnavailable, init.PID)
	}
	namespace, err := stageNamespaceID(init.PID)
	if err != nil {
		return fmt.Errorf("%w: the namespace of the init cannot be examined again: %v", ErrConfinementUnavailable, err)
	}
	if namespace != init.NamespaceID {
		return fmt.Errorf("%w: the init lives in another pid namespace", ErrConfinementUnavailable)
	}
	return nil
}

// verifyInitInside checks that the process is the init of its own PID
// namespace. It runs on the inside, where the process number of the
// init is one.
func verifyInitInside() error {
	if syscall.Getpid() != 1 {
		return fmt.Errorf("%w: the wrapper is process %d, not the init of its namespace", ErrConfinementUnavailable, syscall.Getpid())
	}
	fields, err := stageNamespaceIDs()
	if err != nil {
		return err
	}
	if len(fields) == 0 || fields[len(fields)-1] != "1" {
		return fmt.Errorf("%w: the wrapper is not the init of its namespace", ErrConfinementUnavailable)
	}
	return nil
}

// stageNamespaceIDs reads the process numbers of a process in every
// namespace it belongs to, from the innermost one out.
func stageNamespaceIDs() ([]string, error) {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return nil, fmt.Errorf("the status of the process cannot be read: %w", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "NSpid:") {
			continue
		}
		return strings.Fields(strings.TrimPrefix(line, "NSpid:")), nil
	}
	return nil, fmt.Errorf("%w: the status of the process names no namespace", ErrInvalid)
}

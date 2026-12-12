//go:build linux && amd64

package fileversion

// This file holds the lookup of a process inside the namespace of the
// stage.
//
// The writer announces the process number it carries inside the
// namespace. The host needs the process number the machine knows, and
// the number inside the namespace is not it: the lookup reads the
// namespace of every process and the numbers it carries in the
// namespace of the stage.

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// stageRunWait waits for the gate of the stage to arrive. The command
// stays inside the stage while it waits, so the launcher owns a run
// that is still there.
func stageRunWait(op stageProbeOp) stageProbeOpResult {
	result := stageProbeOpResult{Kind: op.Kind, Path: op.Path}
	if !stageWaitForGate(op.Gate, 60*time.Second) {
		result.Err = "the gate did not arrive"
		return result
	}
	result.OK = true
	return result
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

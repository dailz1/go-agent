//go:build linux && amd64

package fileversion

// This file holds the cgroup v2 half of the stop proof: the
// population evidence and the delegation measurement.
//
// The population of an exclusive leaf is an addition to the proof of a
// stop, never a replacement for it. The reap of the namespace's init
// stays the necessary condition, because a process cannot leave its PID
// namespace and the kernel kills the rest of the namespace when the
// init is reaped. What the leaf adds is the evidence that nothing
// outside the namespace was enrolled in it.
//
// What does not count is as important as what does. An empty
// cgroup.procs says that the file was empty when it was read, not that
// the leaf is empty. A frozen leaf holds its processes; they are not
// gone. A missing directory and a failed read say nothing at all.
//
// Whether the machine can offer the leaf at all is measured by doing
// it: a disposable leaf is created, a gated helper is enrolled in it,
// the leaf is seen populated, the helper is killed and reaped, the leaf
// is seen empty, and the leaf is removed. A machine that cannot do that
// offers no cgroup evidence, and the proof falls back to the reap of
// the init alone.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// cgroupPollInterval is the pause between two readings of the events of
// a leaf. The population changes when a process leaves, and the kernel
// reports it when it does.
const cgroupPollInterval = 10 * time.Millisecond

// cgroupProbeDeadline is the deadline of the delegation measurement.
const cgroupProbeDeadline = 10 * time.Second

// stageCgroupRootOf is the seam the tests use to describe a machine
// whose cgroup delegation is refused.
var stageCgroupRootOf = stageCgroupRoot

// stageCgroupRoot returns the absolute path of the cgroup the process
// belongs to.
//
// The unified hierarchy is resolved from the mount table and the
// process's own line, and a machine with no such line is refused.
func stageCgroupRoot() (string, error) {
	mounts, err := hostMounts()
	if err != nil {
		return "", err
	}
	point := ""
	for _, mount := range mounts {
		if mount.FSType == "cgroup2" {
			point = mount.Point
			break
		}
	}
	if point == "" {
		return "", fmt.Errorf("%w: this machine has no cgroup v2 hierarchy", ErrConfinementUnavailable)
	}
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", fmt.Errorf("the cgroup of the process cannot be read: %w", err)
	}
	own := ""
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "0::") {
			own = strings.TrimPrefix(line, "0::")
			break
		}
	}
	if own == "" {
		return "", fmt.Errorf("%w: the process holds no cgroup v2 line", ErrConfinementUnavailable)
	}
	return filepath.Join(point, own), nil
}

// cgroupEvents reads the events of a leaf.
func cgroupEvents(path string) (populated bool, frozen bool, err error) {
	data, err := os.ReadFile(filepath.Join(path, "cgroup.events"))
	if err != nil {
		return false, false, fmt.Errorf("the events of %s cannot be read: %w", path, err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		switch fields[0] {
		case "populated":
			populated = fields[1] == "1"
		case "frozen":
			frozen = fields[1] == "1"
		}
	}
	return populated, frozen, nil
}

// waitCgroupEmpty rereads the events of a leaf until its population is
// zero.
//
// The file is read from its start every time, so a short read cannot
// leave a stale value behind. A frozen leaf is not an empty leaf: its
// processes are held, not gone.
func waitCgroupEmpty(path string, deadline time.Time) (bool, error) {
	for {
		populated, frozen, err := cgroupEvents(path)
		if err != nil {
			return false, err
		}
		if frozen {
			return false, fmt.Errorf("%w: the cgroup %s is frozen", ErrConfinementUnavailable, path)
		}
		if !populated {
			return true, nil
		}
		if !time.Now().Before(deadline) {
			return false, fmt.Errorf("%w: the cgroup %s is still populated", ErrStopPending, path)
		}
		time.Sleep(cgroupPollInterval)
	}
}

// stageCgroupEmpty reports whether a leaf holds no process. A missing
// leaf and a failed read are errors: they prove nothing.
func stageCgroupEmpty(path string) (bool, error) {
	populated, frozen, err := cgroupEvents(path)
	if err != nil {
		return false, err
	}
	if frozen {
		return false, fmt.Errorf("%w: the cgroup %s is frozen", ErrConfinementUnavailable, path)
	}
	return !populated, nil
}

// cgroupKill kills every process of a leaf.
func cgroupKill(path string) error {
	file, err := os.OpenFile(filepath.Join(path, "cgroup.kill"), os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("the kill file of %s cannot be opened: %w", path, err)
	}
	defer file.Close()
	if _, err := file.WriteString("1\n"); err != nil {
		return fmt.Errorf("the cgroup %s cannot be killed: %w", path, err)
	}
	return nil
}

// cgroupEnroll moves a process into a leaf and checks that it arrived.
//
// The membership is read back, because a write that the kernel refused
// leaves the process where it was. The identity that comes back is the
// one that may be used as evidence: the leaf was populated at least
// once by the process that was enrolled in it.
func cgroupEnroll(path string, pid int) (CgroupIdentity, error) {
	file, err := os.OpenFile(filepath.Join(path, "cgroup.procs"), os.O_WRONLY, 0)
	if err != nil {
		return CgroupIdentity{}, fmt.Errorf("the process file of %s cannot be opened: %w", path, err)
	}
	if _, err := file.WriteString(strconv.Itoa(pid) + "\n"); err != nil {
		file.Close()
		return CgroupIdentity{}, fmt.Errorf("the process %d cannot be enrolled in %s: %w", pid, path, err)
	}
	if err := file.Close(); err != nil {
		return CgroupIdentity{}, fmt.Errorf("the process file of %s cannot be closed: %w", path, err)
	}
	members, err := cgroupMembers(path)
	if err != nil {
		return CgroupIdentity{}, err
	}
	for _, member := range members {
		if member == pid {
			return CgroupIdentity{Path: path, Enrolled: true}, nil
		}
	}
	return CgroupIdentity{}, fmt.Errorf("%w: the process %d did not arrive in %s", ErrConfinementUnavailable, pid, path)
}

// cgroupMembers reads the processes of a leaf.
func cgroupMembers(path string) ([]int, error) {
	data, err := os.ReadFile(filepath.Join(path, "cgroup.procs"))
	if err != nil {
		return nil, fmt.Errorf("the process file of %s cannot be read: %w", path, err)
	}
	var members []int
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		pid, err := strconv.Atoi(line)
		if err != nil {
			return nil, fmt.Errorf("%w: the process file of %s is malformed: %v", ErrInvalid, path, err)
		}
		members = append(members, pid)
	}
	return members, nil
}

// newCgroupLeaf creates a disposable leaf under a cgroup.
func newCgroupLeaf(parent string) (CgroupIdentity, error) {
	for attempt := 0; attempt < 8; attempt++ {
		path := filepath.Join(parent, fmt.Sprintf("fileversion-%d-%d", os.Getpid(), attempt))
		if err := os.Mkdir(path, 0o755); err != nil {
			if os.IsExist(err) {
				continue
			}
			return CgroupIdentity{}, fmt.Errorf("the cgroup leaf %s cannot be created: %w", path, err)
		}
		return CgroupIdentity{Path: path}, nil
	}
	return CgroupIdentity{}, fmt.Errorf("%w: no cgroup leaf could be created under %s", ErrConfinementUnavailable, parent)
}

// removeCgroupLeaf removes a leaf that holds no process.
func removeCgroupLeaf(identity CgroupIdentity) error {
	if !identity.Valid() {
		return nil
	}
	if err := os.Remove(identity.Path); err != nil {
		return fmt.Errorf("the cgroup leaf %s cannot be removed: %w", identity.Path, err)
	}
	return nil
}

// stageGatedHelper is a child process that waits for a gate. It cannot
// start a subprocess of its own before the gate is opened, so it can be
// enrolled before it does anything.
type stageGatedHelper struct {
	command *exec.Cmd
	gate    *os.File
}

// startStageGatedHelper starts a helper that waits for its gate.
func startStageGatedHelper() (*stageGatedHelper, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("the gate of the helper cannot be created: %w", err)
	}
	shell := "/bin/sh"
	if _, err := os.Stat(shell); err != nil {
		shell = "/usr/bin/sh"
	}
	command := exec.Command(shell, "-c", "read line")
	command.Stdin = reader
	if err := command.Start(); err != nil {
		reader.Close()
		writer.Close()
		return nil, fmt.Errorf("the helper cannot be started: %w", err)
	}
	reader.Close()
	return &stageGatedHelper{command: command, gate: writer}, nil
}

// pid returns the process number of the helper.
func (h *stageGatedHelper) pid() int { return h.command.Process.Pid }

// kill stops the helper.
func (h *stageGatedHelper) kill() {
	if h.command.Process != nil {
		_ = h.command.Process.Kill()
	}
}

// wait reaps the helper.
func (h *stageGatedHelper) wait() {
	_ = h.command.Wait()
	h.gate.Close()
}

// probeCgroupDelegation measures whether this machine can offer an
// exclusive leaf.
//
// The measurement is a real one: a disposable leaf is created, a gated
// helper is enrolled in it, the leaf is seen populated, the helper is
// killed and reaped, the leaf is seen empty and the leaf is removed.
func probeCgroupDelegation() error {
	root, err := stageCgroupRootOf()
	if err != nil {
		return err
	}
	leaf, err := newCgroupLeaf(root)
	if err != nil {
		return err
	}
	defer removeCgroupLeaf(leaf)
	helper, err := startStageGatedHelper()
	if err != nil {
		return err
	}
	defer helper.kill()
	if _, err := cgroupEnroll(leaf.Path, helper.pid()); err != nil {
		return err
	}
	populated, _, err := cgroupEvents(leaf.Path)
	if err != nil {
		return err
	}
	if !populated {
		return fmt.Errorf("%w: the leaf %s is not populated", ErrConfinementUnavailable, leaf.Path)
	}
	helper.kill()
	helper.wait()
	empty, err := waitCgroupEmpty(leaf.Path, time.Now().Add(cgroupProbeDeadline))
	if err != nil {
		return err
	}
	if !empty {
		return fmt.Errorf("%w: the leaf %s did not empty", ErrConfinementUnavailable, leaf.Path)
	}
	return nil
}

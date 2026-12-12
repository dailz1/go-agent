//go:build linux && amd64

package fileversion

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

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

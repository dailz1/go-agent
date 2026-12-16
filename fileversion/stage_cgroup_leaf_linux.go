//go:build linux && amd64

package fileversion

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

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

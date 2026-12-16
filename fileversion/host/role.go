package host

// This file holds the re-exec role dispatch of the host executable. The
// confined staging area re-executes the host binary itself inside the
// namespaces, so the host must recognize that it was re-executed before
// it starts an ordinary session.

import (
	"fmt"
	"os"
	"strconv"

	"github.com/dailz1/go-agent/fileversion"
)

// DispatchRole reports the role this process was re-executed as inside
// the confined staging area.
//
// The role marker alone selects nothing: the operation is authorized
// only by the private one-shot control pipe the launcher created for
// this process. The pipe must be a pipe, must deliver exactly one
// authorization record for this role, and is consumed by the read, so an
// authorization cannot be replayed.
//
// An empty role means this is an ordinary host process. An error means
// the process looks like a role process but is not authorized: the
// caller must fail closed and must not continue as an ordinary host.
func DispatchRole() (fileversion.Role, error) {
	marker := os.Getenv(fileversion.EnvRoleMarker)
	if marker == "" {
		return "", nil
	}
	role, err := fileversion.ParseRole(marker)
	if err != nil {
		return "", fmt.Errorf("fileversion/host: %w", err)
	}
	if err := consumeRoleControl(role); err != nil {
		return "", err
	}
	return role, nil
}

// consumeRoleControl reads the one authorization record from the private
// control pipe and closes it. A pipe that is missing, that is not a pipe
// or that carries no record for this role refuses the operation.
func consumeRoleControl(role fileversion.Role) error {
	raw := os.Getenv(fileversion.EnvControlFD)
	if raw == "" {
		return fmt.Errorf("fileversion/host: role %q carries no control pipe", role)
	}
	fd, err := strconv.Atoi(raw)
	if err != nil || fd < 3 {
		return fmt.Errorf("fileversion/host: role %q carries no usable control pipe descriptor %q", role, raw)
	}
	pipe := os.NewFile(uintptr(fd), "fileversion-control")
	if pipe == nil {
		return fmt.Errorf("fileversion/host: role %q carries no usable control pipe descriptor %q", role, raw)
	}
	defer pipe.Close()
	info, err := pipe.Stat()
	if err != nil {
		return fmt.Errorf("fileversion/host: the control pipe of role %q cannot be examined: %w", role, err)
	}
	if info.Mode()&os.ModeNamedPipe == 0 {
		return fmt.Errorf("fileversion/host: the control descriptor %d of role %q is not a pipe", fd, role)
	}
	if err := fileversion.ReadRoleControlRecord(pipe, role); err != nil {
		return fmt.Errorf("fileversion/host: role %q is not authorized: %w", role, err)
	}
	return nil
}

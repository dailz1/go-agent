//go:build linux

package main

// The re-exec roles of the confined staging area on Linux: the host
// program is re-executed into the sandbox as the launcher and as the
// wrapper, and the library owns both bodies. The payload is the command
// itself and never runs the body of the host program.
//
// The bodies own the descriptors the launcher handed the re-executed
// process, so they run in a re-executed process alone: a body that finds
// no request closes the descriptor it was given.

import (
	"github.com/dailz1/go-agent/fileversion"
)

// stageRoleBody is the body of a re-exec role, the exit code its failure
// asks for, and whether the host program has a body for the role at all.
//
// The launcher answers the launcher request and owns the wait of the
// run; the wrapper builds the synthetic root and becomes the parent of
// the command. The payload is the command itself and has no body here.
func stageRoleBody(role fileversion.Role) (serve func() error, exit int, ok bool) {
	switch role {
	case fileversion.RoleLauncher:
		return fileversion.ServeLauncherRole, 71, true
	case fileversion.RoleWrapper:
		return fileversion.ServeWrapperRole, 70, true
	default:
		return nil, 0, false
	}
}

// serveStageMeasure runs the payload of the capability probe: the
// request arrives on the standard input and the result leaves on the
// standard output.
func serveStageMeasure() error {
	return fileversion.ServeStageMeasureRole()
}

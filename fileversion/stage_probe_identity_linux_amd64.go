//go:build linux && amd64

package fileversion

import (
	"fmt"
	"os"
	"path/filepath"
)

// reservedRuntimePaths are the paths a registered root may not be. The
// synthetic root is built next to a trusted empty mountpoint, and a
// workspace that collides with a runtime path would put the two on top
// of each other.
var reservedRuntimePaths = map[string]bool{
	"/":      true,
	"/bin":   true,
	"/boot":  true,
	"/dev":   true,
	"/etc":   true,
	"/lib":   true,
	"/lib64": true,
	"/proc":  true,
	"/run":   true,
	"/sbin":  true,
	"/sys":   true,
	"/tmp":   true,
	"/usr":   true,
	"/var":   true,
}

// probeIdentity checks the identity the sandbox runs as and the
// reachability of every path the sandbox shows.
//
// The identity is judged by reachability (R23): a supplementary group
// that can write a path the sandbox shows is a way out of the stage, so
// every visible path is checked against the groups the identity holds.
func (s *Stager) probeIdentity() []Reason {
	var reasons []Reason
	if s.cfg.ServiceUID <= 0 {
		reasons = append(reasons, Reason{
			Code:   ReasonUnsupportedPrincipal,
			Step:   ProbeStepPreconditions,
			Detail: "the service identity is privileged; the confined stage needs a dedicated unprivileged identity",
		})
	} else if euid := os.Geteuid(); euid != 0 && euid != s.cfg.ServiceUID {
		reasons = append(reasons, Reason{
			Code:   ReasonUnsupportedPrincipal,
			Step:   ProbeStepPreconditions,
			Detail: fmt.Sprintf("the service identity %d is not the launching identity %d; an unprivileged launcher maps only its own identity", s.cfg.ServiceUID, euid),
		})
	}

	groups := heldGroups()
	for _, path := range s.cfg.VisiblePaths {
		if path == "" {
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			if os.IsNotExist(err) {
				// A path that does not exist is not visible to
				// anything yet.
				continue
			}
			reasons = append(reasons, Reason{
				Code:   ReasonPathConflict,
				Step:   ProbeStepPreconditions,
				Errno:  errnoOf(err),
				Detail: fmt.Sprintf("the visible path %s cannot be examined: %v", path, err),
			})
			continue
		}
		if info.Mode().Perm()&0o020 == 0 {
			continue
		}
		_, gid, ok := fileOwner(info)
		if !ok || !groups[gid] {
			continue
		}
		reasons = append(reasons, Reason{
			Code:   ReasonUnsafeGroups,
			Step:   ProbeStepPreconditions,
			Detail: fmt.Sprintf("the visible path %s is writable through group %d", path, gid),
		})
	}
	return reasons
}

// probeExecutable checks the executable the sandbox re-execs. It must be
// an absolute path to a regular file that only the service identity or
// root may write: a file the tool could rewrite would let it replace the
// wrapper it runs under.
func (s *Stager) probeExecutable() []Reason {
	path := s.cfg.Executable
	if path == "" || !filepath.IsAbs(path) {
		return []Reason{{
			Code:   ReasonUntrustedExecutable,
			Step:   ProbeStepPreconditions,
			Detail: "the re-executed executable must be an absolute path",
		}}
	}
	info, err := os.Stat(path)
	if err != nil {
		return []Reason{{
			Code:   ReasonUntrustedExecutable,
			Step:   ProbeStepPreconditions,
			Errno:  errnoOf(err),
			Detail: fmt.Sprintf("the re-executed executable %s cannot be examined: %v", path, err),
		}}
	}
	if !info.Mode().IsRegular() {
		return []Reason{{
			Code:   ReasonUntrustedExecutable,
			Step:   ProbeStepPreconditions,
			Detail: fmt.Sprintf("the re-executed executable %s is not a regular file", path),
		}}
	}
	if info.Mode().Perm()&0o022 != 0 {
		return []Reason{{
			Code:   ReasonUntrustedExecutable,
			Step:   ProbeStepPreconditions,
			Detail: fmt.Sprintf("the re-executed executable %s is writable by others", path),
		}}
	}
	uid, _, ok := fileOwner(info)
	if !ok || (uid != 0 && int(uid) != s.cfg.ServiceUID) {
		return []Reason{{
			Code:   ReasonUntrustedExecutable,
			Step:   ProbeStepPreconditions,
			Detail: fmt.Sprintf("the re-executed executable %s is owned by uid %d, which is neither root nor the service identity", path, uid),
		}}
	}
	return nil
}

// probeRoot checks the registered root: it must exist, be a directory and
// be canonical, because the stage binds the copy onto that exact path.
func (s *Stager) probeRoot() []Reason {
	root := s.cfg.Root
	if root == "" || !filepath.IsAbs(root) {
		return []Reason{{
			Code:   ReasonRootUnverified,
			Step:   ProbeStepPreconditions,
			Detail: "the registered root must be an absolute path",
		}}
	}
	info, err := os.Stat(root)
	if err != nil {
		return []Reason{{
			Code:   ReasonRootUnverified,
			Step:   ProbeStepPreconditions,
			Errno:  errnoOf(err),
			Detail: fmt.Sprintf("the registered root %s cannot be examined: %v", root, err),
		}}
	}
	if !info.IsDir() {
		return []Reason{{
			Code:   ReasonRootUnverified,
			Step:   ProbeStepPreconditions,
			Detail: fmt.Sprintf("the registered root %s is not a directory", root),
		}}
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return []Reason{{
			Code:   ReasonRootUnverified,
			Step:   ProbeStepPreconditions,
			Errno:  errnoOf(err),
			Detail: fmt.Sprintf("the registered root %s cannot be resolved: %v", root, err),
		}}
	}
	if resolved != root {
		return []Reason{{
			Code:   ReasonRootUnverified,
			Step:   ProbeStepPreconditions,
			Detail: fmt.Sprintf("the registered root %s is not canonical; it resolves to %s", root, resolved),
		}}
	}
	return nil
}

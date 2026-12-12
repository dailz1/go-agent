//go:build linux && amd64

package fileversion

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// probePathConflicts checks that the registered root does not collide
// with a reserved runtime path and that the requested target lies inside
// the registered root.
func (s *Stager) probePathConflicts(req Requirements) []Reason {
	var reasons []Reason
	root := s.cfg.Root
	if root == "" {
		return nil
	}
	if reservedRuntimePaths[filepath.Clean(root)] {
		reasons = append(reasons, Reason{
			Code:   ReasonPathConflict,
			Step:   ProbeStepPreconditions,
			Detail: fmt.Sprintf("the registered root %s collides with a reserved runtime path", root),
		})
	}
	// The synthetic root builds the workspace path inside itself, and it
	// mounts its own temporary area and its own runtime files over the
	// reserved paths. A root inside one of them would end up under the
	// temporary area or under a library, and the copy would be shadowed.
	for reserved := range reservedRuntimePaths {
		if reserved == "/" {
			continue
		}
		if withinRoot(root, reserved) {
			reasons = append(reasons, Reason{
				Code:   ReasonPathConflict,
				Step:   ProbeStepPreconditions,
				Detail: fmt.Sprintf("the registered root %s lies inside the reserved runtime path %s", root, reserved),
			})
			break
		}
	}
	if req.Target != "" {
		target, err := filepath.Abs(req.Target)
		if err == nil && !withinRoot(target, root) {
			reasons = append(reasons, Reason{
				Code:   ReasonPathConflict,
				Step:   ProbeStepPreconditions,
				Detail: fmt.Sprintf("the requested target %s lies outside the registered root", req.Target),
			})
		}
	}
	return reasons
}

// probeCoreHandler checks the host's crash-handler policy.
//
// A piped collector runs outside the namespaces and the kernel does not
// enforce RLIMIT_CORE for it, so the collector is checked instead: it
// must be an absolute path to a root-owned file that no one else may
// write, so the confined tool cannot substitute one. Whether the
// collector itself touches the workspace is a property of the
// deployment, not of this machine.
func (s *Stager) probeCoreHandler() []Reason {
	pattern, err := os.ReadFile("/proc/sys/kernel/core_pattern")
	if err != nil {
		return []Reason{{
			Code:   ReasonCoreDumpUnverified,
			Step:   ProbeStepPreconditions,
			Errno:  errnoOf(err),
			Detail: fmt.Sprintf("the host crash-handler policy cannot be read: %v", err),
		}}
	}
	text := strings.TrimSpace(string(pattern))
	switch {
	case text == "":
		return nil
	case strings.HasPrefix(text, "|"):
		fields := strings.Fields(strings.TrimPrefix(text, "|"))
		if len(fields) == 0 {
			return []Reason{{
				Code:   ReasonCoreDumpUnverified,
				Step:   ProbeStepPreconditions,
				Detail: "the host crash handler names no program",
			}}
		}
		return s.probeCoreCollector(fields[0])
	default:
		if !filepath.IsAbs(text) {
			// A relative pattern lands in the crashing process's
			// working directory, which inside the stage is the copy.
			return nil
		}
		if withinRoot(text, s.cfg.Root) {
			return []Reason{{
				Code:   ReasonCoreDumpWriteChannel,
				Step:   ProbeStepPreconditions,
				Detail: fmt.Sprintf("the host crash handler writes into the registered root: %s", text),
			}}
		}
		return nil
	}
}

// probeCoreCollector checks the piped crash collector.
func (s *Stager) probeCoreCollector(program string) []Reason {
	if !filepath.IsAbs(program) {
		return []Reason{{
			Code:   ReasonCoreDumpUnverified,
			Step:   ProbeStepPreconditions,
			Detail: fmt.Sprintf("the host crash collector %q is not an absolute path", program),
		}}
	}
	info, err := os.Stat(program)
	if err != nil {
		return []Reason{{
			Code:   ReasonCoreDumpUnverified,
			Step:   ProbeStepPreconditions,
			Errno:  errnoOf(err),
			Detail: fmt.Sprintf("the host crash collector %s cannot be examined: %v", program, err),
		}}
	}
	if !info.Mode().IsRegular() {
		return []Reason{{
			Code:   ReasonCoreDumpUnverified,
			Step:   ProbeStepPreconditions,
			Detail: fmt.Sprintf("the host crash collector %s is not a regular file", program),
		}}
	}
	if info.Mode().Perm()&0o022 != 0 {
		return []Reason{{
			Code:   ReasonCoreDumpUnverified,
			Step:   ProbeStepPreconditions,
			Detail: fmt.Sprintf("the host crash collector %s is writable by others", program),
		}}
	}
	uid, _, ok := fileOwner(info)
	if !ok || uid != 0 {
		return []Reason{{
			Code:   ReasonCoreDumpUnverified,
			Step:   ProbeStepPreconditions,
			Detail: fmt.Sprintf("the host crash collector %s is not owned by root", program),
		}}
	}
	return nil
}

// probeRequest checks what the requested tool needs from the stage.
func probeRequest(req Requirements) []Reason {
	var reasons []Reason
	if req.Network {
		reasons = append(reasons, Reason{
			Code:   ReasonNetworkRequired,
			Step:   ProbeStepPreconditions,
			Detail: "the confined stage has no network; the requested tool needs one",
		})
	}
	if req.RemoteWriter {
		reasons = append(reasons, Reason{
			Code:   ReasonRemoteWriterUnproven,
			Step:   ProbeStepPreconditions,
			Detail: "a writer outside this process cannot be attributed to the staging area",
		})
	}
	return reasons
}

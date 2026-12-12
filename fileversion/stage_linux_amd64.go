//go:build linux && amd64

package fileversion

// This file holds the linux/amd64 half of the confined staging area: the
// capability probe's step 1 and the entries that act on its answer.
//
// The probe's step 1 checks the machine and the request: the identity
// and the reachability of the paths the sandbox shows, the trusted
// executable, the registered root, the path conflicts, the crash-handler
// policy and the requested network and remote behavior. The isolation
// measurements of steps 2 to 4 arrive with the later staging tasks;
// they can only narrow what this file offers, never widen it.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// stopMethodNamespaceInitReap names the stop method the confined profile
// uses: the namespace's init process is reaped, and a reaped init leaves
// no writer inside the namespace.
const stopMethodNamespaceInitReap = "namespace-init-reap"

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

// Probe reports the strongest mode this executable, service identity,
// target and requested tool can reach on this machine.
//
// The probe runs on every admission and keeps nothing: a cached pass
// grants no authority.
func (s *Stager) Probe(ctx context.Context, req Requirements) Capability {
	capability := Capability{StopMethod: stopMethodNamespaceInitReap}
	if err := ctx.Err(); err != nil {
		capability.Mode = ModeNeither
		capability.Reasons = append(capability.Reasons, Reason{
			Code:   ReasonAborted,
			Step:   ProbeStepPreconditions,
			Detail: err.Error(),
		})
		return capability
	}

	blocked := false
	report := func(reasons []Reason) {
		for _, reason := range reasons {
			capability.Reasons = append(capability.Reasons, reason)
			blocked = true
		}
	}
	report(s.probeIdentity())
	report(s.probeExecutable())
	report(s.probeRoot())
	report(s.probePathConflicts(req))
	report(s.probeCoreHandler())
	report(probeRequest(req))

	// The writable profile needs two things this build can measure: a
	// bounded persistent slot and a working syscall observer. Without
	// the observer the logical byte cap has nothing to enforce it, so
	// there is no writable profile without it (R36). Their absence is
	// reported, but it does not block the read-only profile.
	if _, reasons := s.probeWritableProfile(); len(reasons) > 0 {
		capability.Reasons = append(capability.Reasons, reasons...)
	}

	// The writable profile is not established in this build: the
	// confinement measurement of the later steps arrives with the
	// staging task that completes the probe. The reason is always
	// reported, because it is what keeps the offered mode from being
	// read as the writable one.
	writable := Reason{
		Code:   ReasonWritableNotEstablished,
		Step:   ProbeStepWritable,
		Detail: "the writable profile is not established in this build",
	}
	capability.Reasons = append(capability.Reasons, writable)
	if req.Writable {
		// A writable request is never answered with a read-only mode.
		blocked = true
	}

	if blocked {
		capability.Mode = ModeNeither
		capability.StopMethod = ""
		return capability
	}
	capability.Mode = ModeReadOnly
	return capability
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

// Create materializes one staging area for a pinned pre-image.
//
// The capability is probed on every admission and the requested mode
// must be inside it. A request the machine cannot confine is refused
// with the probe's reasons, never answered with a weaker mode.
func (s *Stager) Create(ctx context.Context, p Preimage, want Mode) (*Stage, error) {
	if want != ModeWritable && want != ModeReadOnly {
		return nil, fmt.Errorf("%w: unknown staging mode %q", ErrInvalid, want)
	}
	if err := p.Validate(s.scope); err != nil {
		return nil, err
	}
	capability := s.Probe(ctx, Requirements{
		Target:   s.scope.Root,
		Writable: want == ModeWritable,
	})
	if err := capability.Validate(); err != nil {
		return nil, err
	}
	if capability.Mode == ModeNeither {
		return nil, &ConfinementError{Mode: capability.Mode, Reasons: capability.Reasons}
	}
	if want == ModeWritable && capability.Mode != ModeWritable {
		// A writable request is never answered with a read-only stage.
		return nil, &ConfinementError{Mode: capability.Mode, Reasons: capability.Reasons}
	}
	return nil, fmt.Errorf("%w: the confined staging area cannot be materialized in this build", ErrUnsupported)
}

// Reopen attaches to an existing operation for recovery. It never
// launches anything: a reattached stage may only be inspected and
// cleaned up.
func (s *Stager) Reopen(ctx context.Context, op OperationID) (*Stage, error) {
	if !op.Valid() {
		return nil, fmt.Errorf("%w: unknown operation %q", ErrInvalid, op)
	}
	if op != s.scope.Operation {
		return nil, fmt.Errorf("%w: operation %s is not this seat's operation", ErrOperationMismatch, op)
	}
	return nil, fmt.Errorf("%w: no staging area of operation %s can be reattached in this build", ErrUnsupported, op)
}

// Run admits the command at most once. Its outcome is not a stop
// credential.
func (s *Stage) Run(ctx context.Context, cmd Command) (Outcome, error) {
	if err := s.admit(cmd); err != nil {
		return Outcome{}, err
	}
	return Outcome{}, fmt.Errorf("%w: the confined staging area cannot run a command in this build", ErrUnsupported)
}

// ProveStopped fences further launches and obtains the producer's sealed
// proof, or reports that the proof is still pending.
func (s *Stage) ProveStopped(ctx context.Context) (ProducerSeal, error) {
	s.fence()
	return ProducerSeal{}, fmt.Errorf("%w: the confined staging area cannot prove a stop in this build", ErrUnsupported)
}

// ExtractPlan verifies the stopped copy and pins its net change. It
// never writes the live tree: applying the plan stays on the single
// write service.
func (s *Stage) ExtractPlan(ctx context.Context, seal ProducerSeal) (*Plan, error) {
	if err := seal.Validate(s.scope); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("%w: the confined staging area cannot extract a plan in this build", ErrUnsupported)
}

// Cleanup releases the stage only after the whole-operation stop proof
// and a synced final disposition.
func (s *Stage) Cleanup(ctx context.Context, stop OperationStop, end Disposition) error {
	if err := stop.Validate(s.scope); err != nil {
		return err
	}
	if err := end.Validate(s.scope); err != nil {
		return err
	}
	return fmt.Errorf("%w: the confined staging area cannot be cleaned up in this build", ErrUnsupported)
}

// heldGroups returns the groups the process holds: its supplementary
// groups and its effective group.
func heldGroups() map[uint32]bool {
	groups := map[uint32]bool{uint32(os.Getgid()): true}
	supplementary, err := os.Getgroups()
	if err != nil {
		return groups
	}
	for _, gid := range supplementary {
		groups[uint32(gid)] = true
	}
	return groups
}

// fileOwner returns the owner of a file.
func fileOwner(info os.FileInfo) (uid, gid uint32, ok bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return stat.Uid, stat.Gid, true
}

// errnoOf returns the errno an error carries, 0 when it carries none.
func errnoOf(err error) int {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return int(errno)
	}
	return 0
}

// withinRoot reports whether a path is the root or lies inside it.
func withinRoot(path, root string) bool {
	if root == "" {
		return false
	}
	cleanRoot := filepath.Clean(root)
	cleanPath := filepath.Clean(path)
	if cleanPath == cleanRoot {
		return true
	}
	return strings.HasPrefix(cleanPath, cleanRoot+string(filepath.Separator))
}

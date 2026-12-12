//go:build linux && amd64

package fileversion

import (
	"context"
	"fmt"
)

// This file holds the linux/amd64 half of the confined staging area: the
// capability probe's step 1 and the entries that act on its answer.
//
// The probe's step 1 checks the machine and the request: the identity
// and the reachability of the paths the sandbox shows, the trusted
// executable, the registered root, the path conflicts, the crash-handler
// policy and the requested network and remote behavior. The isolation
// measurements of steps 2 to 4 arrive with the later staging tasks;
// they can only narrow what this file offers, never widen it.

// stopMethodNamespaceInitReap names the stop method the confined profile
// uses: the namespace's init process is reaped, and a reaped init leaves
// no writer inside the namespace.
const stopMethodNamespaceInitReap = "namespace-init-reap"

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

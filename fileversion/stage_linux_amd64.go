//go:build linux && amd64

package fileversion

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
)

// This file holds the linux/amd64 half of the confined staging area: the
// capability probe and the entries that act on its answer.
//
// The probe's step 1 checks the machine and the request: the identity
// and the reachability of the paths the sandbox shows, the trusted
// executable, the registered root, the path conflicts, the crash-handler
// policy and the requested network and remote behavior. Step 2 measures
// the confinement itself and step 3 measures the writable profile; both
// can only narrow what the probe offers, never widen it.

// stopMethodNamespaceInitReap names the stop method the confined profile
// uses: the namespace's init process is reaped, and a reaped init leaves
// no writer inside the namespace.
const stopMethodNamespaceInitReap = "namespace-init-reap"

// stagePlatform holds what the platform of the stage keeps: the handle
// on the trusted launcher and the identity of the slot the copy lives on.
type stagePlatform struct {
	// launcher is the trusted launcher of the operation.
	launcher *Launcher

	// slot is the identity of the slot the copy was materialized on. It
	// is read again before the copy is read, so a slot whose mount was
	// swapped is refused.
	slot stageSlotIdentity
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

	// Step 2 measures the confinement itself. Without the measurement
	// there is no confinement, so a machine that cannot confine offers
	// neither a writable nor a read-only stage.
	isolation := s.probeIsolation(ctx, req)
	capability.Reasons = append(capability.Reasons, isolation...)
	if len(isolation) > 0 {
		blocked = true
	}

	// The writable profile needs the bounded slot and the observer, and
	// the proofs that need a sacrificial target and a lost supervisor.
	// Their absence is reported, but it does not block the read-only
	// profile.
	writableReasons := s.probeWritableChecks()
	capability.Reasons = append(capability.Reasons, writableReasons...)
	if len(writableReasons) > 0 {
		capability.Reasons = append(capability.Reasons, Reason{
			Code:   ReasonWritableNotEstablished,
			Step:   ProbeStepWritable,
			Detail: "the writable profile is not established on this machine",
		})
	}

	// The writable profile is offered only when the confinement was
	// measured and the profile's own checks hold. The reason is always
	// reported, because it is what keeps the offered mode from being
	// read as the writable one.
	if blocked {
		capability.Mode = ModeNeither
		capability.StopMethod = ""
		capability.Reasons = append(capability.Reasons, Reason{
			Code:   ReasonIsolationUnproven,
			Step:   ProbeStepIsolation,
			Detail: "the confinement was not measured on this machine",
		})
		return capability
	}
	if req.Writable {
		capability.Mode = ModeNeither
		capability.StopMethod = ""
		return capability
	}
	capability.Mode = ModeReadOnly
	return capability
}

// Create materializes one staging area for a pinned pre-image.
//
// The capability is probed on every admission and the requested mode must
// be inside it. A request the machine cannot confine is refused with the
// probe's reasons, never answered with a weaker mode.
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
	return s.materialize(ctx, p, want)
}

// materialize copies the pinned pre-image into the stage.
//
// The copy is made from the committed pre-image and never from a second
// read of the live tree. The writable stage lives on the bounded slot
// the host prepared; the read-only stage lives in a private directory
// of its own, bounded by the same limits table.
func (s *Stager) materialize(ctx context.Context, p Preimage, want Mode) (*Stage, error) {
	if s.cfg.Workspace == nil {
		return nil, fmt.Errorf("%w: the stage has no repository to materialize from", ErrInvalid)
	}
	base, identity, err := s.stageBase(want)
	if err != nil {
		return nil, err
	}
	tree := filepath.Join(base, "tree")
	if _, err := materializePreimage(ctx, materializeRequest{
		scope: s.scope, preimage: p, tree: tree, repo: s.cfg.Workspace,
	}); err != nil {
		return nil, err
	}
	stage := &Stage{
		scope:    s.scope,
		mode:     want,
		cfg:      s.cfg,
		preimage: p,
		tree:     tree,
		control:  filepath.Join(base, "control"),
		repo:     s.cfg.Workspace,
	}
	stage.platform.slot = identity
	return stage, nil
}

// stageBase returns the directory the stage of the given mode lives in.
//
// The writable stage lives on the bounded slot, so the copy and the
// records of the operation survive a restart. The read-only stage lives
// in a private directory, because it holds no candidate that has to
// survive.
func (s *Stager) stageBase(want Mode) (string, stageSlotIdentity, error) {
	if want == ModeWritable {
		if s.cfg.StageSlot == "" {
			return "", stageSlotIdentity{}, fmt.Errorf("%w: the host provides no bounded stage slot", ErrConfinementUnavailable)
		}
		identity, err := stageSlotObserver(s.cfg.StageSlot)
		if err != nil {
			return "", stageSlotIdentity{}, fmt.Errorf("%w: the stage slot %s cannot be read: %v",
				ErrConfinementUnavailable, s.cfg.StageSlot, err)
		}
		if err := verifyStageSlot(identity, s.cfg.ServiceUID); err != nil {
			return "", stageSlotIdentity{}, err
		}
		return identity.Path, identity, nil
	}
	if s.cfg.ControlDir != "" {
		return s.cfg.ControlDir, stageSlotIdentity{}, nil
	}
	base, err := os.MkdirTemp("", "fileversion-stage-")
	if err != nil {
		return "", stageSlotIdentity{}, fmt.Errorf("the private stage directory cannot be created: %w", err)
	}
	return base, stageSlotIdentity{}, nil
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

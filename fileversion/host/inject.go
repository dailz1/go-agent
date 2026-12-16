package host

// The policy gate of a managed run.
//
// The gate is the kernel's tool execution hook. Before a tool call
// runs, the gate resolves the call to the registration that was frozen
// for it, checks the policy frozen with that registration and prepares
// the operation the call runs under.
//
// The gate never re-resolves the execution handle. The handle was
// frozen with the registration, and the call runs the very handle the
// freeze took. The gate reads the registration, the policy and the
// operation; it never looks a tool up in a registry that may have
// changed since the freeze.
//
// A registration the frozen set does not know never reaches the gate:
// the kernel executes only the tools of the frozen set. A registration
// whose policy is missing is refused at the gate, before the tool
// runs.

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/dailz1/go-agent/agent"
)

// RunState is the part of the managed run the gate reads.
type RunState interface {
	// Switched reports whether the reply in flight switched lines. The
	// switch is sticky for the logical round.
	Switched() bool
}

// Gate is the policy gate of one frozen registration set.
type Gate struct {
	registry *Registry
	state    RunState
}

// NewGate returns the gate of one frozen registration set. The state
// may be nil: a run that never switches lines needs no answer.
func NewGate(registry *Registry, state RunState) *Gate {
	return &Gate{registry: registry, state: state}
}

// Hook is the kernel's tool execution hook.
//
// A refusal is the gate's answer to a call it does not admit: the
// kernel turns it into a tool result the model reads, and the tool does
// not run. An error ends the round, and it is reserved for a run that
// is ending anyway.
func (g *Gate) Hook(ctx context.Context, call agent.ToolHookCall) (string, error) {
	switch call.Phase {
	case agent.ToolHookPre:
		g.registry.slot.reset()
		op, err := g.Admit(ctx, call.Name, call.Args)
		if err != nil {
			if ctx.Err() != nil {
				return "", err
			}
			return err.Error(), nil
		}
		g.registry.slot.set(op)
		return "", nil
	case agent.ToolHookPost:
		g.registry.slot.reset()
		return "", nil
	}
	return "", nil
}

// Admit decides one tool call under the frozen policies and returns the
// operation the call runs under.
//
// The registration is resolved from the frozen set, never from a
// registry that may have changed. The handle the kernel will execute
// must still be the wrapper the freeze took: a tool replaced under the
// name after the freeze is refused instead of running under the policy
// of the registration it replaced (R13). The policy frozen with the
// registration decides: a policy that declares nothing is refused, a
// policy that names an impossible combination is refused, and a tool
// that touches the workspace is refused once the reply switched lines.
//
// A known-target call names its targets here, and the extractor is
// asked for them exactly once.
func (g *Gate) Admit(ctx context.Context, name string, args json.RawMessage) (*Operation, error) {
	registration, ok := g.registry.Lookup(name)
	if !ok {
		return nil, fmt.Errorf("fileversion/host: the tool %q has no registration in this run: %w", name, ErrInvalidConfig)
	}
	if !g.registry.bound(name) {
		return nil, fmt.Errorf("fileversion/host: the tool %q was replaced after the freeze: %w", name, ErrInvalidConfig)
	}
	policy := registration.Policy
	if err := policy.Validate(); err != nil {
		return nil, fmt.Errorf("fileversion/host: the registration %q is refused: %w", registration.ID, err)
	}
	if g.state != nil && g.state.Switched() && !policy.AllowsAfterSwitch() {
		return nil, fmt.Errorf("fileversion/host: the registration %q touches the workspace and the reply switched lines: %w",
			registration.ID, ErrReplan)
	}
	op := &Operation{Registration: registration}
	if policy.Access == KnownTargets {
		targets, err := policy.Targets(args)
		if err != nil {
			return nil, fmt.Errorf("fileversion/host: the registration %q names no usable target: %w", registration.ID, err)
		}
		op.Targets = targets
	}
	op.Write = policy.Writes
	return op, nil
}

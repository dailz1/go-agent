package host

// The frozen registrations of one managed run.
//
// The host owns the discovery of the tools and their registration. Before
// the agent is built, every discovered tool is frozen into a
// registration: the identity the run binds to, the live handle it
// executes, the policy that governs its workspace access and the
// description the run announced.
//
// Two rules run through the file.
//
// The registration snapshot and the live execution handle are two
// different things. The snapshot is the tool's frozen announcement; the
// handle is what executes. A registration keeps them apart.
//
// The frozen set holds no policy that outlives it. A source that is
// mutated after the freeze cannot reach the run: the replaced tool is
// not in the set, and the policy of the replaced tool is not applied to
// its successor (R13).

import (
	"fmt"
	"sync/atomic"

	"github.com/dailz1/go-agent/tool"
)

// Registration is one tool registration frozen for a managed run.
type Registration struct {
	// ID is the registration identity the run binds to.
	ID string

	// Tool is the live execution handle.
	Tool tool.Tool

	// Policy governs the registration's workspace access.
	Policy Policy

	// Description is the frozen description of the tool: the bytes the
	// run announced, taken once at the freeze.
	Description string
}

// Source is one tool the host discovered, with the policy that travels
// with it. The policy is never resolved from the tool's name or from an
// annotation: it comes with the tool.
type Source struct {
	// Tool is the live execution handle that was found.
	Tool tool.Tool

	// Policy governs the tool's workspace access.
	Policy Policy
}

// registrationCounter names the registrations of one process. The
// identity of a registration never repeats in the process, so no policy
// can travel from one registration to another by its identity.
var registrationCounter atomic.Uint64

// nextRegistrationID returns the identity of the next frozen
// registration.
func nextRegistrationID() string {
	return fmt.Sprintf("reg-%d", registrationCounter.Add(1))
}

// Registry is the frozen registration set of one managed run.
//
// The set is immutable once it is built: the registrations, the kernel
// tool registry and the name index are frozen together.
type Registry struct {
	entries []entry
	byName  map[string]int
	tools   *tool.Registry
	slot    *callSlot
}

// entry is one frozen registration with the snapshot the run announced.
type entry struct {
	registration Registration
	snapshot     tool.ToolInfo
}

// Freeze freezes the discovered tools into the registrations of one
// managed run.
//
// The identity, the live handle, the policy and the description are
// frozen here, before the agent is built. The set refuses a tool
// without a name and two tools that share one: a replaced tool must not
// slip into a run under the identity of the tool it replaced.
//
// The policy is not checked here. A run learns the policy of a call
// when the call is admitted, and a policy that declares nothing is
// refused there.
func Freeze(sources []Source) (*Registry, error) {
	registry := &Registry{
		byName: make(map[string]int, len(sources)),
		tools:  tool.NewRegistry(),
		slot:   &callSlot{},
	}
	for _, source := range sources {
		if source.Tool == nil {
			return nil, fmt.Errorf("fileversion/host: a discovered tool has no handle: %w", ErrInvalidConfig)
		}
		snapshot := source.Tool.Info()
		if snapshot.Name == "" {
			return nil, fmt.Errorf("fileversion/host: a discovered tool has no name: %w", ErrInvalidConfig)
		}
		if _, taken := registry.byName[snapshot.Name]; taken {
			return nil, fmt.Errorf("fileversion/host: the tool %q is discovered twice: %w", snapshot.Name, ErrInvalidConfig)
		}
		registration := Registration{
			ID:          nextRegistrationID(),
			Tool:        source.Tool,
			Policy:      source.Policy,
			Description: snapshot.Description,
		}
		registry.byName[snapshot.Name] = len(registry.entries)
		registry.entries = append(registry.entries, entry{registration: registration, snapshot: snapshot})
		wrapper := &managedTool{registration: registration, snapshot: snapshot, slot: registry.slot}
		if err := registry.tools.Register(wrapper); err != nil {
			return nil, fmt.Errorf("fileversion/host: register the tool %q: %w", snapshot.Name, err)
		}
	}
	return registry, nil
}

// Registrations returns the frozen registrations in discovery order.
func (r *Registry) Registrations() []Registration {
	out := make([]Registration, 0, len(r.entries))
	for _, e := range r.entries {
		out = append(out, e.registration)
	}
	return out
}

// ToolRegistry returns the kernel tool registry built from the frozen
// registrations. Every entry is the managed wrapper of a registration,
// so an execution runs under the registration's policy.
//
// The registry must not be changed after the freeze: a tool replaced
// under a name would run under the policy of the registration it
// replaced (R13).
func (r *Registry) ToolRegistry() *tool.Registry {
	return r.tools
}

// Lookup returns the frozen registration of a tool name.
//
// The index is built once, at the freeze, from the same handles the
// kernel executes. It is not a mirror of an external registry: a tool
// that replaces a frozen one afterwards is not in the set, so the
// policy of the frozen tool is never applied to it.
func (r *Registry) Lookup(name string) (Registration, bool) {
	index, ok := r.byName[name]
	if !ok {
		return Registration{}, false
	}
	return r.entries[index].registration, true
}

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

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/llm"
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
	// ID is the identity the caller froze with the tool. It is empty
	// when the host names the registration itself.
	ID string

	// Tool is the live execution handle that was found.
	Tool tool.Tool

	// Policy governs the tool's workspace access.
	Policy Policy
}

// registrationCounter names the registrations of one process. The
// identity of a registration never repeats in the process, so no policy
// can travel from one registration to another by its identity.
var registrationCounter atomic.Uint64

// sourceID returns the identity of one frozen registration.
//
// The identity the caller froze travels with the tool: the approval
// layer and the capture lane bind to it, and the host names one itself
// only when the caller named none.
func sourceID(source Source) string {
	if source.ID != "" {
		return source.ID
	}
	return nextRegistrationID()
}

// nextRegistrationID returns the identity of the next frozen
// registration.
func nextRegistrationID() string {
	return fmt.Sprintf("reg-%d", registrationCounter.Add(1))
}

// Registry is the frozen registration set of one managed run.
//
// The set is immutable once it is built: the registrations, the kernel
// tool registry and the name index are frozen together. The kernel tool
// registry stays inside the host, so a tool under a name cannot be
// replaced after the freeze (R13).
type Registry struct {
	entries []entry
	byName  map[string]int
	tools   *tool.Registry
	slot    *callSlot
}

// entry is one frozen registration with the snapshot the run announced
// and the wrapper the kernel executes.
type entry struct {
	registration Registration
	snapshot     tool.ToolInfo
	wrapper      *managedTool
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
	byID := make(map[string]bool, len(sources))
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
			ID:          sourceID(source),
			Tool:        source.Tool,
			Policy:      source.Policy,
			Description: snapshot.Description,
		}
		if byID[registration.ID] {
			return nil, fmt.Errorf("fileversion/host: the registration %q is frozen twice: %w",
				registration.ID, ErrInvalidConfig)
		}
		byID[registration.ID] = true
		registry.byName[snapshot.Name] = len(registry.entries)
		wrapper := &managedTool{registration: registration, snapshot: snapshot, slot: registry.slot}
		registry.entries = append(registry.entries, entry{
			registration: registration, snapshot: snapshot, wrapper: wrapper,
		})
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

// Agent builds the managed agent over the frozen registrations.
//
// The kernel tool registry of the frozen set stays inside the host: a
// caller that held it could replace a tool under a name, and the
// replacement would run under the policy of the registration it
// replaced (R13).
func (r *Registry) Agent(provider llm.Provider, options ...agent.Option) *agent.Agent {
	return agent.New(provider, r.tools, options...)
}

// Execution returns the managed execution wrapper of a frozen
// registration: the handle the kernel runs, which injects the
// operation into the context of the tool. It is the handle of the
// frozen run, not a lookup in a mutable registry.
func (r *Registry) Execution(name string) (tool.Tool, bool) {
	index, ok := r.byName[name]
	if !ok {
		return nil, false
	}
	return r.entries[index].wrapper, true
}

// bound reports whether the kernel tool registry still holds the
// wrapper of the frozen registration of the name.
//
// The kernel resolves the handle it executes from that registry, so a
// tool replaced under a name after the freeze would run under the
// policy of the registration it replaced. The gate refuses such a call
// instead of admitting it (R13).
func (r *Registry) bound(name string) bool {
	index, ok := r.byName[name]
	if !ok {
		return false
	}
	registered, found := r.tools.Get(name)
	return found && registered == tool.Tool(r.entries[index].wrapper)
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

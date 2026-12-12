package host

// The frozen source registry of one managed run.
//
// The host owns the discovery of the tools and their registration. A
// source registry is never mirrored by name: the host reads the
// execution handles the source holds, asks the policy set for the policy
// that travels with each handle, and freezes the identity, the handle,
// the policy and the description of every one of them together.
//
// A name is a place in a registry, and a registry may change under the
// host. A tool that replaces another under the same name is a different
// handle, and the policy of the tool it replaced is never applied to it
// (R13).
//
// A source that changed while it was frozen is not authenticated: the
// mirror reads the source once more when the freeze is done and refuses
// when the handles it read are not the ones the source holds now. The
// registrations keep the handles they were taken with, so a change of
// the source after the freeze never reaches the run.

import (
	"fmt"
	"reflect"
	"slices"

	"github.com/dailz1/go-agent/tool"
)

// PolicySet binds the policies of a source to the handles they govern.
//
// The binding is by handle. A policy is never resolved from the name of
// a tool: the name is a place in a registry, and the registry may be
// changed under the host.
type PolicySet interface {
	// PolicyOf returns the policy that travels with the handle, and
	// whether the handle carries one.
	PolicyOf(handle tool.Tool) (Policy, bool)
}

// mirrorStep is the seam of the mirror. A test observes the freeze and
// may change the source while it runs.
var mirrorStep = func(step string) {}

// HandlePolicies is the policy set of a host that discovered its own
// tools.
//
// The host discovers the tools and knows the policy of each of them, so
// it hands the mirror the pairs of handle and policy it found. The
// pairs are frozen here: a policy that changes after the mirror is
// called never reaches the run.
type HandlePolicies struct {
	// sources are the discovered tools with the policy of each.
	sources []Source
}

// NewHandlePolicies returns the policy set of the given sources.
func NewHandlePolicies(sources []Source) HandlePolicies {
	return HandlePolicies{sources: slices.Clone(sources)}
}

// PolicyOf returns the policy that travels with the handle.
//
// A handle the host never discovered carries no policy: the host does
// not guess one from the name of the tool.
func (p HandlePolicies) PolicyOf(handle tool.Tool) (Policy, bool) {
	for _, source := range p.sources {
		if sameHandle(source.Tool, handle) {
			return source.Policy, true
		}
	}
	return Policy{}, false
}

// Mirror freezes the source registry into the registrations of one run.
//
// The mirror reads the handles the source holds, asks the policy set for
// the policy of each handle and freezes the four facts of a registration
// together: the identity, the live handle, the policy and the frozen
// description.
//
// A handle without a policy is refused: the host never guesses a policy
// from a name, from an annotation or from a registry that changed after
// the freeze.
//
// The source is read twice: once for the handles it holds and once more
// when the freeze is done. A source that changed in between is refused,
// because a set of handles that never existed as a whole describes no
// run.
func Mirror(source *tool.Registry, policies PolicySet) ([]Registration, error) {
	if source == nil {
		return nil, fmt.Errorf("fileversion/host: the source registry is missing: %w", ErrInvalidConfig)
	}
	if policies == nil {
		return nil, fmt.Errorf("fileversion/host: the source registry has no policy set: %w", ErrInvalidConfig)
	}
	handles, err := readSource(source)
	if err != nil {
		return nil, err
	}
	mirrorStep("read")
	registrations := make([]Registration, 0, len(handles))
	for _, handle := range handles {
		policy, ok := policies.PolicyOf(handle.handle)
		if !ok {
			return nil, fmt.Errorf("fileversion/host: the tool %q carries no policy: %w", handle.name, ErrUnknownPolicy)
		}
		registrations = append(registrations, Registration{
			ID:          nextRegistrationID(),
			Tool:        handle.handle,
			Policy:      policy,
			Description: handle.info.Description,
		})
	}
	mirrorStep("frozen")
	again, err := readSource(source)
	if err != nil {
		return nil, err
	}
	if !sameHandles(handles, again) {
		return nil, fmt.Errorf("fileversion/host: the source registry changed while it was frozen: %w", ErrInvalidConfig)
	}
	return registrations, nil
}

// sourceHandle is one handle of a source registry with the frozen
// announcement of the tool it belongs to.
type sourceHandle struct {
	// name is the name the source holds the handle under.
	name string

	// handle is the live execution handle.
	handle tool.Tool

	// info is the frozen announcement of the tool.
	info tool.ToolInfo
}

// readSource reads the handles of a source registry.
//
// The names come from the frozen announcement of the registry and the
// handles from the registry itself. A handle that left the registry
// between the two reads is refused: the source changed under the read.
func readSource(source *tool.Registry) ([]sourceHandle, error) {
	infos := source.List()
	handles := make([]sourceHandle, 0, len(infos))
	for _, info := range infos {
		handle, ok := source.Get(info.Name)
		if !ok {
			return nil, fmt.Errorf("fileversion/host: the tool %q left the source registry while it was read: %w",
				info.Name, ErrInvalidConfig)
		}
		handles = append(handles, sourceHandle{name: info.Name, handle: handle, info: info})
	}
	return handles, nil
}

// sameHandles reports whether two reads of a source hold the same
// handles.
func sameHandles(first, second []sourceHandle) bool {
	if len(first) != len(second) {
		return false
	}
	for i := range first {
		if first[i].name != second[i].name {
			return false
		}
		if !sameHandle(first[i].handle, second[i].handle) {
			return false
		}
	}
	return true
}

// sameHandle reports whether two handles are the same execution handle.
//
// The handles are compared by identity and never by name: a tool that
// replaced another under the same name is a different handle, and the
// policy of the replaced tool belongs to the replaced tool alone.
func sameHandle(first, second tool.Tool) bool {
	if first == nil || second == nil {
		return isNilHandle(first) && isNilHandle(second)
	}
	firstType, secondType := reflect.TypeOf(first), reflect.TypeOf(second)
	if firstType != secondType {
		return false
	}
	if firstType.Comparable() {
		return first == second
	}
	firstValue, secondValue := reflect.ValueOf(first), reflect.ValueOf(second)
	if firstValue.Kind() == reflect.Pointer {
		return firstValue.Pointer() == secondValue.Pointer()
	}
	return false
}

// isNilHandle reports whether a handle is missing.
func isNilHandle(handle tool.Tool) bool {
	if handle == nil {
		return true
	}
	value := reflect.ValueOf(handle)
	switch value.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Interface:
		return value.IsNil()
	default:
		return false
	}
}

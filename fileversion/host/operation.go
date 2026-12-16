package host

// The managed operation of one tool call.
//
// The kernel's execution hook cannot replace the context the tool
// executes with: the kernel calls Execute itself, with the round's
// context. The managed execution wrapper therefore injects the
// operation into the context it hands to the tool, and a tool that
// needs the operation reads it back with OperationFromContext.
//
// The operation carries the frozen facts of the call: the registration
// it runs under, the approved targets of a known-target call and the
// write gate that runs an approved write through the version layer's
// write service.

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/dailz1/go-agent/tool"
)

// Operation is the managed operation one tool call runs under.
type Operation struct {
	// Registration is the frozen registration the call runs under.
	Registration Registration

	// Targets are the approved relative paths of a known-target call.
	// It is nil for every other access level.
	Targets []string

	// Write runs one approved write through the version layer's write
	// service. It is nil when the policy grants no write. A nested call
	// carries the gate of its parent, and that gate refuses every write
	// the frozen policy of the nested registration grants no way.
	Write WriteGate

	// Switch is the permit of a switch call: the plan the owner approved
	// and the grant and the consent the Pre bound to this call. It is nil
	// for every other call and for every nested call.
	Switch *switchPermit
}

// operationKey is the context key the operation travels under.
type operationKey struct{}

// WithOperation returns a context that carries the operation.
func WithOperation(ctx context.Context, op *Operation) context.Context {
	return context.WithValue(ctx, operationKey{}, op)
}

// OperationFromContext returns the operation the managed execution
// wrapper injected.
//
// A context without an operation is an error: a tool that runs outside
// a managed execution has no approved targets and no write gate, and it
// must not guess one.
func OperationFromContext(ctx context.Context) (*Operation, error) {
	op, ok := ctx.Value(operationKey{}).(*Operation)
	if !ok || op == nil {
		return nil, fmt.Errorf("fileversion/host: the context carries no managed operation")
	}
	return op, nil
}

// managedTool is the managed execution wrapper of one frozen
// registration. It announces the frozen snapshot and injects the
// operation into the context the tool executes with.
type managedTool struct {
	registration Registration
	snapshot     tool.ToolInfo
	slot         *callSlot
}

// Info returns the frozen announcement of the registration.
func (m *managedTool) Info() tool.ToolInfo {
	return m.snapshot
}

// Execute runs the live handle under the operation the gate prepared.
func (m *managedTool) Execute(ctx context.Context, args json.RawMessage) (*tool.ToolResult, error) {
	op, err := m.slot.operation()
	if err != nil {
		return nil, err
	}
	if op.Registration.ID != m.registration.ID {
		return nil, fmt.Errorf("fileversion/host: the operation of the registration %q does not belong to the tool of the registration %q",
			op.Registration.ID, m.registration.ID)
	}
	// The call reached its execution: a prepared record of such a call is
	// settled by its Post and never as a call that never started.
	m.slot.enter()
	return m.registration.Tool.Execute(WithOperation(ctx, op), args)
}

// callSlot holds the operation of the call in flight.
//
// The kernel executes the tool rounds serially whenever an execution
// hook is installed, so one call is in flight at a time. A Pre that
// ends the round never reaches the Post hook, so the next Pre starts
// from a clean slot.
type callSlot struct {
	mu      sync.Mutex
	current *Operation

	// entered reports that the call in flight reached its execution.
	// A call that never entered leaves a prepared record behind, and
	// that record is settled as a call that never started.
	entered bool
}

// reset forgets the operation of the previous call.
func (s *callSlot) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current = nil
	s.entered = false
}

// set stores the operation of the call in flight.
func (s *callSlot) set(op *Operation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current = op
}

// enter records that the call in flight reached its execution.
func (s *callSlot) enter() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entered = true
}

// enteredNow reports that the call in flight reached its execution.
func (s *callSlot) enteredNow() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.entered
}

// operation returns the operation of the call in flight.
func (s *callSlot) operation() (*Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current == nil {
		return nil, fmt.Errorf("fileversion/host: the tool call runs without a managed operation")
	}
	return s.current, nil
}

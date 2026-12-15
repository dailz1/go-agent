package host

// The inherited nested execution.
//
// A child agent and a codemode call run their own tools without the
// hook of the main agent: the kernel calls the tool of the child
// itself, and the hook of the main agent never sees it
// (codemode/bridge.go:438-468, agenttool/agenttool.go:80-96). The
// wrapper is therefore the only place where a nested call is admitted.
//
// Five rules run through the file.
//
// The nested call inherits the operation of the call in flight. The
// writes of the nested call belong to the operation of the parent, so
// the capture of the parent settles them and the node sequence of the
// parent carries them. There is one outer node sequence, and the nested
// call reports no node and no save point of its own.
//
// The nested call takes no seat and prepares no capture. A second seat
// would contend for the copy the parent holds, and a second capture
// would split one operation into two.
//
// The approval of the owner still applies. The nested execution
// bypasses the approval callback of the kernel as well, so the wrapper
// asks the owner itself, and the write of the nested call needs the
// grant of the parent: the write service refuses the grant of another
// operation.
//
// An independent root needs its own capture. A nested call that has no
// operation to inherit is refused, and so is a nested call that names
// another copy: the caller opens that root on its own and lets the run
// lane capture it.
//
// The frozen policy of the nested registration decides whether the
// nested call may write at all. The grant of the parent decides which
// paths it may write, and the gate of the parent runs the write that
// passes, so the write of the nested call keeps the operation, the
// ordinal and the node of the parent. A registration whose policy grants
// no write, one that touches no path of the workspace or one that only
// reads, is refused every write whatever the grant of the parent
// covers.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/tool"
)

// Domain is the operation domain a nested call inherits.
//
// The domain names the operation the nested call belongs to and the copy
// it acts on. The writers of the nested call are the writers of that
// operation, so the stop proof of the parent covers them.
type Domain struct {
	// Operation is the operation of the parent call.
	Operation fileversion.OperationID

	// Copy is the copy the parent call acts on.
	Copy fileversion.CopyState
}

// domainKey is the context key the inherited domain travels under.
type domainKey struct{}

// WithDomain returns a context that carries the inherited domain.
func WithDomain(ctx context.Context, domain Domain) context.Context {
	return context.WithValue(ctx, domainKey{}, domain)
}

// DomainFromContext returns the domain the nested call inherited.
//
// A context without a domain is an error: a call that runs outside the
// inherited execution acts under no operation of its own.
func DomainFromContext(ctx context.Context) (Domain, error) {
	domain, ok := ctx.Value(domainKey{}).(Domain)
	if !ok {
		return Domain{}, fmt.Errorf("fileversion/host: the context carries no inherited domain")
	}
	return domain, nil
}

// NestedRequest is one nested execution.
type NestedRequest struct {
	// ID is the registration identity of the nested tool.
	ID string

	// Args are the raw arguments of the nested call.
	Args json.RawMessage

	// Copy names the copy the nested call acts on. An empty copy is the
	// copy of the parent: the shared root. A copy of another root needs
	// its own capture, and the wrapper refuses it.
	Copy string
}

// ExecuteNested runs one registered tool under the operation of the call
// in flight.
//
// The call is the shared-root case: the nested tool acts on the copy of
// the parent.
func (r *Run) ExecuteNested(ctx context.Context, id string, args json.RawMessage) (*tool.ToolResult, error) {
	return r.ExecuteNestedOn(ctx, NestedRequest{ID: id, Args: args})
}

// ExecuteNestedOn runs one registered tool under the operation of the
// call in flight, on the copy the request names.
//
// The nested call is admitted against the frozen registration of its
// identity, and it runs the live handle that registration froze. The
// operation of the parent is handed to the nested tool, and the write
// gate of that operation is the one the nested call writes through: the
// grant of the parent covers the paths the nested call touches, and the
// write service refuses a grant of another operation.
//
// The nested call prepares no capture of its own and takes no seat, so
// the capture of the parent settles its writes and the node sequence of
// the parent carries them.
//
// The frozen policy of the nested registration still binds the nested
// call: a registration whose policy grants no write writes through no
// grant of the parent, and every write of it is refused.
func (r *Run) ExecuteNestedOn(ctx context.Context, req NestedRequest) (*tool.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("fileversion/host: the parent operation was cancelled: %w", err)
	}
	registration, ok := r.registrationByID(req.ID)
	if !ok {
		return nil, fmt.Errorf("fileversion/host: the registration %q is not frozen in this run: %w",
			req.ID, ErrInvalidConfig)
	}
	// The guard of the round comes before the parent operation is
	// resolved: a nested execution is a composite operation that can
	// reach the root, and the refusal of a switched reply may not depend
	// on the call in flight.
	if err := r.guardNestedSwitch(registration); err != nil {
		return nil, err
	}
	parent, err := r.nestedParent()
	if err != nil {
		return nil, err
	}
	if err := registration.Policy.Validate(); err != nil {
		return nil, fmt.Errorf("fileversion/host: the registration %q is refused: %w", registration.ID, err)
	}
	if err := CheckApprovalDeclaration(registration); err != nil {
		return nil, err
	}
	if _, isSwitch := registration.Tool.(*switchTool); isSwitch {
		// The main agent alone switches: a nested call inherits the
		// operation of its parent, and the switch needs the seat and the
		// duty of the running turn bound to its own approval. The owner
		// is not asked about a call that cannot run.
		return nil, fmt.Errorf("fileversion/host: the nested call %q is the switch tool, and only the main agent switches: %w",
			registration.ID, ErrNotWired)
	}
	if req.Copy != "" && req.Copy != parent.grant.SourceC.CopyID {
		return nil, fmt.Errorf("fileversion/host: the nested call acts on the copy %q and the parent on %q: an independent root needs its own capture: %w",
			req.Copy, parent.grant.SourceC.CopyID, ErrNotWired)
	}
	targets, err := nestedTargets(registration, req.Args)
	if err != nil {
		return nil, err
	}
	for _, target := range targets {
		if _, ok := rowOfPath(parent.rows, target); !ok {
			return nil, fmt.Errorf("fileversion/host: the approval of the parent call does not cover %q: %w",
				target, ErrGrantMismatch)
		}
	}
	if err := r.nestedApproval(ctx, registration, parent, targets, req.Args); err != nil {
		return nil, err
	}
	nested := &Operation{
		Registration: registration,
		Targets:      targets,
		Write:        nestedWriteGate{parent: parent, registration: registration},
	}
	ctx = WithOperation(ctx, nested)
	ctx = WithDomain(ctx, Domain{Operation: parent.operation, Copy: parent.grant.SourceC})
	result, err := registration.Tool.Execute(ctx, req.Args)
	if err != nil {
		return nil, fmt.Errorf("fileversion/host: the nested call %q failed: %w", registration.ID, err)
	}
	return result, nil
}

// nestedWriteGate is the write gate of a nested call.
//
// Two authorities meet in the write of a nested call. The grant of the
// parent decides which paths the nested call may write: the gate of the
// parent carries that grant and the rows it covers. The frozen policy of
// the nested registration decides whether the nested call may write at
// all: a registration whose policy grants no write writes through no
// grant of the parent, and every write of it is refused.
//
// The gate of the parent runs the write that passes, so the write of the
// nested call keeps the operation, the ordinal and the node of the
// parent.
type nestedWriteGate struct {
	// parent is the write gate of the call in flight.
	parent *writeGate

	// registration is the frozen registration of the nested call.
	registration Registration
}

// Write runs one write of the nested call.
//
// The policy of the nested registration is asked first: a registration
// that grants no write never reaches the grant of the parent.
func (g nestedWriteGate) Write(ctx context.Context, path string, content []byte) (fileversion.WriteReceipt, error) {
	switch g.registration.Policy.Access {
	case NoWorkspace:
		return fileversion.WriteReceipt{}, fmt.Errorf(
			"fileversion/host: the registration %q touches no path of the workspace and grants no write of %q: %w",
			g.registration.ID, path, ErrWriteNotGranted)
	case ReadOnly:
		return fileversion.WriteReceipt{}, fmt.Errorf(
			"fileversion/host: the registration %q only reads the workspace and grants no write of %q: %w",
			g.registration.ID, path, ErrWriteNotGranted)
	}
	return g.parent.Write(ctx, path, content)
}

// nestedParent returns the write gate of the call in flight.
//
// The gate holds the operation of the parent, the grant it was admitted
// with and the rows that grant covers. A call that prepared no capture
// has no gate, and a nested call under it has nothing to inherit.
func (r *Run) nestedParent() (*writeGate, error) {
	op, err := r.slot.operation()
	if err != nil {
		return nil, fmt.Errorf("fileversion/host: the nested call has no parent operation: %w", ErrNotWired)
	}
	gate, ok := op.Write.(*writeGate)
	if !ok || gate == nil {
		return nil, fmt.Errorf("fileversion/host: the parent call holds no capture: an independent root needs its own capture: %w",
			ErrNotWired)
	}
	return gate, nil
}

// registrationByID returns the frozen registration of an identity.
func (r *Run) registrationByID(id string) (Registration, bool) {
	for _, registration := range r.session.registry.Registrations() {
		if registration.ID == id {
			return registration, true
		}
	}
	return Registration{}, false
}

// nestedTargets returns the approved paths of the nested call.
//
// A known-target call names its paths with the extractor of its frozen
// policy. Every other access level approves no path.
func nestedTargets(registration Registration, args json.RawMessage) ([]string, error) {
	if registration.Policy.Access != KnownTargets {
		return nil, nil
	}
	targets, err := registration.Policy.Targets(args)
	if err != nil {
		return nil, fmt.Errorf("fileversion/host: the registration %q names no usable target: %w",
			registration.ID, err)
	}
	return targets, nil
}

// guardNestedSwitch refuses a nested call of a reply that switched lines.
//
// A nested execution is a composite operation that can reach the root, so
// the guard of the round covers it: a registration that touches the
// workspace is refused once the reply switched lines, whatever it
// declares about approvals. A registration that touches no path of the
// workspace is pure conversation and may continue.
func (r *Run) guardNestedSwitch(registration Registration) error {
	if r.approvals.switchedNow() && !registration.Policy.AllowsAfterSwitch() {
		return fmt.Errorf("fileversion/host: the nested call %q touches the workspace and the reply switched lines: %w",
			registration.ID, ErrReplan)
	}
	return nil
}

// nestedApproval asks the owner for the approval of one nested call.
//
// The nested execution bypasses the approval callback of the kernel, so
// the wrapper asks the owner itself. The answer is the permission to run
// the nested call: the write of the nested call is authorized by the
// grant of the parent, and the write service refuses the grant of
// another operation.
//
// The guard of the round runs at the entry of the lane, before the
// parent operation is resolved: a nested execution is a composite
// operation that can reach the root, and the refusal of a switched reply
// may not depend on the call in flight.
//
// The preview of the nested call carries the paths of the nested call
// and the plan of the parent: the nested call changes nothing the
// approval of the parent does not already cover.
func (r *Run) nestedApproval(ctx context.Context, registration Registration, parent *writeGate,
	targets []string, args json.RawMessage) error {
	info := registration.Tool.Info()
	if !info.RequiresApproval {
		return nil
	}
	if r.session.approval == nil {
		return fmt.Errorf("fileversion/host: the nested call %q has no approval callback: %w",
			registration.ID, ErrNotWired)
	}
	result, err := r.WaitStart(ctx)
	if err != nil {
		return err
	}
	state, err := r.session.copyState(ctx)
	if err != nil {
		return err
	}
	preview := Preview{
		Tool:         info.Name,
		Args:         escapeArgs(args),
		ArgBytes:     len(args),
		Targets:      escapePaths(targets),
		Manual:       escapePaths(result.Manual),
		Unknown:      escapePaths(result.Unknown),
		Copy:         state.CopyID,
		Generation:   state.Generation,
		Source:       fileversion.VersionRef{LineID: result.Line, NodeID: result.Node},
		Plan:         parent.grant.PlanOrScopeDigest,
		Expires:      timeNow().Add(r.approvalTTL()),
		Registration: registration.ID,
	}
	if sink := r.session.preview; sink != nil {
		sink(preview)
	}
	if !r.session.approval(info, bytes.Clone(args)) {
		return fmt.Errorf("fileversion/host: the owner refused the nested call %q: %w",
			registration.ID, ErrGrantMissing)
	}
	return nil
}

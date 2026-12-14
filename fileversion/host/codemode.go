package host

// The one-shot codemode instances of a managed run.
//
// A codemode call runs a script that calls tools of its own. The script
// runs inside an exclusive instance: the instance owns a private source
// registry and a private exposed registry, it is built for one call and
// it is discarded after that call. Two instances never serve one
// operation at the same time, and an instance is never reused inside one
// operation or one round.
//
// The instance is a nested execution (nested.go). It inherits the
// operation of the call in flight and the copy that call acts on, and
// the writes of the script go through the write gate of that call. The
// capture of the parent settles the writes of the script, and the
// instance prepares no capture of its own.
//
// Two authorities bound the writes of the script. The grant of the parent
// decides the paths: the write service refuses a path the grant of the
// parent does not cover, and the refusal names the grant that does not
// match. The frozen policy of the registration decides whether the
// script may write at all: a write-script codemode needs a write-granting
// policy, and a registration whose policy grants no write writes through
// no grant of the parent.
//
// The approval of the owner still applies to the tools the script calls.
// The script bypasses the approval callback of the kernel, so the host
// asks the owner itself about every inner call that needs one, and the
// read credentials of the run still stand for the bytes they were issued
// for.
//
// The stopping proof of the instance is the Close of the instance really
// returning. The Close of the codemode package drains the executions, the
// host workers and the observer of the instance for real, and the host
// waits for it: the live state of the workspace is read only after the
// join. The return of an RPC, the exit of the parent process, the return
// of a child agent, a sample of the state and an expired deadline are no
// proof.
//
// The background mode of the codemode package stays disabled. A script
// that writes in the background outlives the call that started it, and
// the join of the instance would not be the join of that writer.
//
// The instance is the execution domain of the codemode, and the role
// dispatch of the re-executed host (role.go) hands the codemode call of
// its operation to it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/dailz1/go-agent/codemode"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/tool"
)

const (
	// codemodeToolName is the name of the outer tool of the adapter.
	codemodeToolName = "codemode"

	// codemodeToolDescription is the description the outer tool announces.
	codemodeToolDescription = "runs one script in an exclusive instance and calls the tools of the run from it; the script is the code parameter"
)

// Codemode is the one-shot codemode adapter of a managed run.
//
// The adapter owns no instance: every call builds an exclusive instance
// of its own, and the instance is discarded after the join.
type Codemode struct {
	// cfg is the configuration of the instances the adapter builds.
	cfg codemode.Config

	// name is the name of the outer tool.
	name string

	// description is the description the outer tool announces.
	description string
}

// NewCodemode returns the one-shot codemode adapter of a managed run.
//
// The adapter builds no instance: the instance of one call is built when
// the call arrives. The configuration is the configuration of the
// instances, and the budgets of the background mode stay unset: the
// background mode of the codemode package is disabled for a managed run,
// because a script that writes in the background outlives the call that
// started it and the join of the instance would not be the join of that
// writer.
func NewCodemode(cfg codemode.Config) (*Codemode, error) {
	if cfg.YieldAfter != 0 || cfg.ResultRetention != 0 || cfg.MaxRunRecords != 0 {
		return nil, fmt.Errorf("fileversion/host: the codemode adapter carries the budgets of the background mode and the background mode is disabled: %w",
			ErrInvalidConfig)
	}
	return &Codemode{cfg: cfg, name: codemodeToolName, description: codemodeToolDescription}, nil
}

// Tool returns the stable outer tool of the adapter.
//
// The tool is the registration of the run: the model calls it, the
// kernel runs it, and the tool builds the exclusive instance of that
// call.
func (c *Codemode) Tool() tool.Tool {
	return &codemodeTool{adapter: c}
}

// codemodeTool is the stable outer tool of the one-shot codemode.
//
// The tool owns no instance: the instance of one call is built when the
// call arrives, and it is discarded after the join.
type codemodeTool struct {
	// adapter is the adapter that built the tool.
	adapter *Codemode
}

// Info announces the outer tool.
//
// The tool declares its parameters, so the model can form a call the
// instance accepts: the script is the code parameter, and the catalog
// version of the instance is optional because the adapter fills it in
// when the caller names none.
func (t *codemodeTool) Info() tool.ToolInfo {
	parameters := tool.NewParameterSchema()
	parameters.Properties["code"] = tool.Param("string", "the script the instance runs")
	parameters.Properties["catalog_version"] = tool.Param("string",
		"the catalog version of the instance; the adapter fills it in when the caller names none")
	parameters.Required = []string{"code"}
	return tool.ToolInfo{
		Name:             t.adapter.name,
		Description:      t.adapter.description,
		Parameters:       parameters,
		RequiresApproval: true,
	}
}

// Execute runs one codemode call in an exclusive instance of its own.
//
// The call is a nested execution: it inherits the operation of the call
// in flight and the copy that call acts on, and the writes of the script
// go through the write gate of that call.
func (t *codemodeTool) Execute(ctx context.Context, args json.RawMessage) (*tool.ToolResult, error) {
	op, err := OperationFromContext(ctx)
	if err != nil {
		return tool.NewErrorResult("the codemode call failed: %v", &codemodeFailure{
			err: fmt.Errorf("the codemode call ran without an operation: %w", err),
		}), nil
	}
	parent, _, _, err := parentGate(op)
	if err != nil {
		return tool.NewErrorResult("the codemode call failed: %v", &codemodeFailure{
			err: fmt.Errorf("the codemode call inherited no write gate of the parent: %w", err),
		}), nil
	}
	result, err := parent.run.ExecuteCodemode(ctx, t.adapter, args)
	if err != nil {
		return tool.NewErrorResult("the codemode call failed: %v", err), nil
	}
	return result, nil
}

// codemodeFailure reports how a codemode call ended.
//
// The failure carries the two facts the model needs: whether the script
// of the call ran, and whether the effects of the script were captured
// and settled. A call that was refused before the script ran leaves
// nothing behind, and a call whose script ran and never joined leaves
// writes the capture of the parent never took over. The message says
// which of the two happened, so a failure is never read as a refusal
// that stopped the script.
type codemodeFailure struct {
	// err is the failure the call ended with.
	err error

	// ran reports that the script of the call ran.
	ran bool

	// settled reports that the effects of the script were captured and settled.
	settled bool
}

// Error names the failure and the two facts.
func (f *codemodeFailure) Error() string {
	state := "the script of the call did not run, so no effect of it was captured and settled"
	switch {
	case f.ran && f.settled:
		state = "the script of the call ran and its effects were captured and settled with the capture of the parent"
	case f.ran:
		state = "the script of the call ran and its effects were not captured and settled"
	}
	return fmt.Sprintf("%s: %v", state, f.err)
}

// Unwrap gives the failure the call ended with.
func (f *codemodeFailure) Unwrap() error { return f.err }

// codemodeNotStarted is a failure that stopped a codemode call before
// its script ran.
//
// The preparation of the call can fail before the script starts: the
// arguments are no JSON object, the arguments name no script, or the
// exposed registry holds no outer tool. The outer tool tells the model
// whether the script ran, so those failures have to be distinguishable
// from a failure of the script itself.
type codemodeNotStarted struct {
	// err is the failure that stopped the call before the script.
	err error
}

// Error names the failure.
func (e *codemodeNotStarted) Error() string { return e.err.Error() }

// Unwrap gives the failure that stopped the call before the script.
func (e *codemodeNotStarted) Unwrap() error { return e.err }

// codemodeStarted reports whether the script of a call started.
//
// The second result is the failure that stopped the call before the
// script, and it is nil when the script started or when the call failed
// for another reason.
func codemodeStarted(err error) (bool, error) {
	if err == nil {
		return true, nil
	}
	var notStarted *codemodeNotStarted
	if errors.As(err, &notStarted) {
		return false, notStarted.err
	}
	return true, nil
}

// ExecuteCodemode runs one codemode call in an exclusive instance.
//
// The call is a nested execution: it inherits the operation of the call
// in flight and the copy that call acts on, and the writes of the script
// go through the write gate of that call. The instance of the call is
// built for that call alone, the Close of the instance is waited for,
// and the instance is discarded. The live state of the workspace is read
// only after the join.
//
// This is the execution domain of the codemode: the role dispatch of the
// re-executed host hands the codemode call of its operation to it.
func (r *Run) ExecuteCodemode(ctx context.Context, adapter *Codemode, args json.RawMessage) (*tool.ToolResult, error) {
	if adapter == nil {
		return nil, &codemodeFailure{
			err: fmt.Errorf("fileversion/host: the codemode call has no adapter: %w", ErrNotWired),
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, &codemodeFailure{
			err: fmt.Errorf("fileversion/host: the codemode call was cancelled: %w", err),
		}
	}
	op, err := OperationFromContext(ctx)
	if err != nil {
		return nil, &codemodeFailure{
			err: fmt.Errorf("fileversion/host: the codemode call ran without an operation: %w", err),
		}
	}
	parent, operation, copy, err := parentGate(op)
	if err != nil {
		return nil, &codemodeFailure{err: err}
	}
	registration, ok := r.session.registrationOf(adapter.name)
	if !ok {
		return nil, &codemodeFailure{err: fmt.Errorf(
			"fileversion/host: the codemode tool %q has no registration in this run: %w",
			adapter.name, ErrInvalidConfig)}
	}
	if err := r.admitCodemode(registration, parent, args); err != nil {
		return nil, &codemodeFailure{err: err}
	}
	targets, err := nestedTargets(registration, args)
	if err != nil {
		return nil, &codemodeFailure{err: err}
	}
	// The script runs under the nested operation: the writes of the
	// script go through the write gate of the parent, and the frozen
	// policy of the registration decides whether they may write at all.
	nested := &Operation{
		Registration: registration,
		Targets:      targets,
		Write:        nestedWriteGate{parent: parent, registration: registration},
	}
	ctx = WithOperation(ctx, nested)
	domain := Domain{Operation: operation, Copy: copy}
	ctx = WithDomain(ctx, domain)
	instance, err := newCodemodeInstance(ctx, adapter, parent, domain)
	if err != nil {
		return nil, &codemodeFailure{err: err}
	}
	result, runErr := instance.Run(ctx, args)
	// The join: the Close of the instance has to really return before the
	// live state of the workspace is read.
	instance.Close()
	started, notStarted := codemodeStarted(runErr)
	if !instance.Joined() {
		return nil, &codemodeFailure{
			err: fmt.Errorf("fileversion/host: the codemode instance did not join: %w", ErrStopUnconfirmed),
			ran: started,
		}
	}
	if runErr != nil {
		if notStarted != nil {
			// The script never started: nothing ran and nothing was left.
			return nil, &codemodeFailure{err: notStarted}
		}
		return nil, &codemodeFailure{err: runErr, ran: true, settled: true}
	}
	return result, nil
}

// DispatchCodemodeRole runs the codemode execution domain of a host.
//
// The host executable dispatches its role before it starts anything
// (role.go): the confined staging area re-executes the host binary
// inside the namespaces, and the codemode execution domain is one of the
// domains a re-executed host serves. A host that serves this domain
// runs the one exclusive instance of the codemode call it was given and
// joins that instance before it returns.
//
// The role marker alone authorizes nothing: the control pipe of the role
// carries the authorization, and the dispatcher consumed it already.
func DispatchCodemodeRole(ctx context.Context, run *Run, adapter *Codemode, args json.RawMessage) (*tool.ToolResult, error) {
	if run == nil {
		return nil, fmt.Errorf("fileversion/host: the codemode execution domain has no run: %w", ErrNotWired)
	}
	return run.ExecuteCodemode(ctx, adapter, args)
}

// admitCodemode performs the nested-lane admission of one codemode call.
//
// The guard of the round comes first: a codemode call is a nested
// execution that can reach the root, and the refusal of a switched reply
// may not depend on the call in flight. Then the policy of the frozen
// registration, the declaration of its approval and the rows of the
// parent: the grant of the parent bounds the paths the script may write,
// and a path the grant of the parent does not cover is refused before
// the instance writes it.
func (r *Run) admitCodemode(registration Registration, parent *writeGate, args json.RawMessage) error {
	if err := r.guardNestedSwitch(registration); err != nil {
		return err
	}
	if err := registration.Policy.Validate(); err != nil {
		return fmt.Errorf("fileversion/host: the registration %q is refused: %w", registration.ID, err)
	}
	if err := CheckApprovalDeclaration(registration); err != nil {
		return err
	}
	if !writesWorkspace(registration.Policy) {
		return fmt.Errorf("fileversion/host: the registration %q grants no write and the codemode instance may write nothing: %w",
			registration.ID, ErrWriteNotGranted)
	}
	targets, err := nestedTargets(registration, args)
	if err != nil {
		return err
	}
	for _, target := range targets {
		if _, ok := rowOfPath(parent.rows, target); !ok {
			return fmt.Errorf("fileversion/host: the approval of the parent call does not cover %q: %w",
				target, ErrGrantMismatch)
		}
	}
	return nil
}

// parentGate returns the write gate of the call in flight with the
// operation and the copy it acts on.
//
// The gate of a call in flight is the write gate of the call itself, and
// the gate of a nested call is the gate of its parent. The codemode
// instance inherits the operation and the copy of that gate: the
// operation the writes of the script belong to, and the copy the stop
// proof names.
func parentGate(op *Operation) (*writeGate, fileversion.OperationID, fileversion.CopyState, error) {
	switch gate := op.Write.(type) {
	case *writeGate:
		return gate, gate.operation, gate.grant.SourceC, nil
	case nestedWriteGate:
		return gate.parent, gate.parent.operation, gate.parent.grant.SourceC, nil
	default:
		return nil, "", fileversion.CopyState{}, fmt.Errorf(
			"fileversion/host: the codemode call inherited no write gate of the parent: %w", ErrNotWired)
	}
}

// codemodeInstance is the exclusive instance the host drives.
//
// The interface is the seam of the instance: the host drives the instance
// through it, and a test replaces it with a double that observes the
// join and the reuse.
type codemodeInstance interface {
	// Run runs the script of one call in the instance.
	Run(ctx context.Context, args json.RawMessage) (*tool.ToolResult, error)

	// Close drains the instance for real.
	Close()

	// Joined reports that the Close of the instance really returned.
	Joined() bool

	// Tools returns the names the instance exposes to the script.
	Tools() []string

	// Domain returns the domain the instance inherited.
	Domain() Domain
}

// CodemodeInstance is the exclusive one-shot instance of one codemode call.
//
// The instance is used once: a second script on the same instance is
// refused, and the instance of one call is never the instance of another
// call.
type CodemodeInstance struct {
	// adapter is the adapter that built the instance.
	adapter *Codemode

	// mode is the codemode instance itself.
	mode *codemode.CodeMode

	// exposed is the private registry the outer tool of the instance lives in.
	exposed *tool.Registry

	// domain is the domain the instance inherited.
	domain Domain

	// tools are the names the instance exposed to the script. They are
	// read when the instance is built: the Close of the instance
	// unregisters the outer tool of the instance from its registry.
	tools []string

	// mu guards the fields below.
	mu sync.Mutex

	// used reports that the instance ran a script already.
	used bool

	// joined reports that the Close of the instance really returned.
	joined bool
}

// newCodemodeInstance builds the exclusive instance of one codemode call.
//
// The instance owns a private source registry and a private exposed
// registry. The source registry holds the tools the script may call: the
// frozen registrations of the run, without the outer tool of the adapter
// itself. The exposed registry holds the outer tool of the instance.
//
// The background mode of the codemode package stays disabled: the
// instance is built without it, so a script that writes in the background
// outlives the call that started it, and the join of the instance would
// not be the join of that writer.
//
// The approval of the owner still applies to the tools the script calls:
// the callback of the instance asks the owner about every inner call that
// needs one.
var newCodemodeInstance = func(ctx context.Context, adapter *Codemode, parent *writeGate, domain Domain) (codemodeInstance, error) {
	source := tool.NewRegistry()
	for _, registration := range parent.run.session.registry.Registrations() {
		if registration.Tool == nil {
			continue
		}
		name := registration.Tool.Info().Name
		if name == adapter.name {
			// The outer tool of the adapter never runs inside a script:
			// a script that called it would build a second instance.
			continue
		}
		if err := source.Register(registration.Tool); err != nil {
			return nil, fmt.Errorf("fileversion/host: the private source registry of the codemode instance holds no %q: %w",
				name, err)
		}
	}
	exposed := tool.NewRegistry()
	mode, err := codemode.Connect(ctx, source, exposed, adapter.cfg,
		codemode.WithApproval(innerApprovalOf(ctx, adapter, parent)))
	if err != nil {
		return nil, fmt.Errorf("fileversion/host: the codemode instance was not built: %w", err)
	}
	instance := &CodemodeInstance{adapter: adapter, mode: mode, exposed: exposed, domain: domain}
	instance.tools = instance.exposedNames()
	return instance, nil
}

// Run runs one script in the instance.
//
// The instance runs one script: a second script on the same instance is
// refused. The catalog version of the instance is filled in when the
// caller names none, so a caller that runs a script of its own does not
// have to read the catalog of the instance first.
func (i *CodemodeInstance) Run(ctx context.Context, args json.RawMessage) (*tool.ToolResult, error) {
	i.mu.Lock()
	if i.used {
		i.mu.Unlock()
		return nil, fmt.Errorf("fileversion/host: the codemode instance ran a script already: %w", ErrInvalidConfig)
	}
	i.used = true
	i.mu.Unlock()
	call, err := i.callArgs(args)
	if err != nil {
		return nil, err
	}
	handle, ok := i.exposed.Get(i.mode.Name())
	if !ok {
		return nil, &codemodeNotStarted{
			err: fmt.Errorf("fileversion/host: the codemode instance holds no outer tool: %w", ErrInvalidConfig),
		}
	}
	return handle.Execute(ctx, call)
}

// callArgs returns the arguments of the script call.
//
// The catalog version of the instance is filled in when the caller names
// none: the caller of the instance does not have to read the catalog
// first. Arguments the caller names are kept as they are, and a stale
// catalog version is refused by the instance itself.
func (i *CodemodeInstance) callArgs(args json.RawMessage) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(args, &fields); err != nil {
		return nil, &codemodeNotStarted{
			err: fmt.Errorf("fileversion/host: the arguments of the codemode call are no JSON object: %w", err),
		}
	}
	if _, ok := fields["code"]; !ok {
		return nil, &codemodeNotStarted{
			err: fmt.Errorf("fileversion/host: the codemode call names no script: %w", ErrInvalidConfig),
		}
	}
	if _, ok := fields["catalog_version"]; !ok {
		version, err := json.Marshal(i.mode.CatalogVersion())
		if err != nil {
			return nil, &codemodeNotStarted{
				err: fmt.Errorf("fileversion/host: the catalog version of the codemode instance is no text: %w", err),
			}
		}
		fields["catalog_version"] = version
	}
	call, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("fileversion/host: the arguments of the codemode call could not be rebuilt: %w", err)
	}
	return call, nil
}

// Close drains the instance for real.
//
// The Close of the codemode package waits for the executions, the host
// workers and the observer of the instance to exit, and it unregisters
// the outer tool of the instance. The host waits for it: the live state
// of the workspace is read only after the join.
func (i *CodemodeInstance) Close() {
	i.mu.Lock()
	joined := i.joined
	i.mu.Unlock()
	if joined {
		return
	}
	i.mode.Close()
	i.mu.Lock()
	i.joined = true
	i.mu.Unlock()
}

// codemodeDrainSnapshot reads the drain state of an instance.
//
// The seam is a package var so a test can hand the join a state that
// reports a writer that is still live. The join of an instance is a
// proof only when no run, no host call and no virtual machine is left.
var codemodeDrainSnapshot = func(mode *codemode.CodeMode) codemode.Snapshot { return mode.Snapshot() }

// Joined reports that the Close of the instance really returned.
//
// The report is the state of the instance after the drain: no live run,
// no host call outstanding and no VM that did not exit. A sample of the
// state alone is no proof: the Close of the instance has to have
// returned as well.
func (i *CodemodeInstance) Joined() bool {
	i.mu.Lock()
	joined := i.joined
	i.mu.Unlock()
	if !joined {
		return false
	}
	snapshot := codemodeDrainSnapshot(i.mode)
	return snapshot.LiveRuns == 0 && snapshot.HostOutstanding == 0 && snapshot.VMsNotExited == 0
}

// Tools returns the names the instance exposed to the script.
//
// The list is the exposed registry of the instance: the outer tool of
// the instance and nothing else. The wait tool of the background mode
// would appear here, and its absence is the proof that the background
// mode stays disabled.
func (i *CodemodeInstance) Tools() []string {
	return slices.Clone(i.tools)
}

// exposedNames returns the names the exposed registry of the instance
// holds.
func (i *CodemodeInstance) exposedNames() []string {
	infos := i.exposed.List()
	names := make([]string, 0, len(infos))
	for _, info := range infos {
		names = append(names, info.Name)
	}
	slices.Sort(names)
	return names
}

// Domain returns the domain the instance inherited.
//
// The domain names the operation the instance belongs to and the copy it
// acts on: the writers of the script are the writers of that operation,
// so the stop proof of the parent covers them.
func (i *CodemodeInstance) Domain() Domain {
	return i.domain
}

// innerApprovalOf returns the approval callback of one instance.
//
// The script bypasses the approval callback of the kernel, so the host
// asks the owner itself. The answer is the permission to run the inner
// call: the write of the inner call is authorized by the grant of the
// parent, and the write service refuses a grant of another operation.
//
// A tool the frozen set does not know is refused, and so is an inner
// call of a registration that writes without asking for an approval.
func innerApprovalOf(ctx context.Context, adapter *Codemode, parent *writeGate) codemode.ApprovalFunc {
	return func(info tool.ToolInfo, args json.RawMessage) bool {
		registration, ok := parent.run.session.registrationOf(info.Name)
		if !ok {
			return false
		}
		if err := CheckApprovalDeclaration(registration); err != nil {
			return false
		}
		targets, err := nestedTargets(registration, args)
		if err != nil {
			return false
		}
		if err := parent.run.nestedApproval(ctx, registration, parent, targets, args); err != nil {
			return false
		}
		return true
	}
}

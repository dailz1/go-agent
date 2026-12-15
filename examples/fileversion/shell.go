package main

// The confined shell adapter.
//
// The tool runs one command inside the bounded private copy of the
// workspace the staging service offers. Its policy is UnknownWrites: the
// command writes a set the call does not name, so the policy carries the
// staging capability that probed the machine and the stopping capability
// that proves the writers of the call stopped, and no target extractor.
//
// The adapter probes on every call and keeps nothing. A probe that
// answers Neither is a refusal the model reads: the refusal names the
// mode and every reason the probe gave, so the caller learns why the
// shell is closed on this machine instead of guessing.
//
// Two seams of the landed host bound what the adapter can do after a
// probe that offers a stage. The direct tool lane of the managed run
// refuses an unknown write set before the tool runs, so the model reaches
// the tool through the direct lane only as that refusal. And the import
// of a sealed plan needs the seat, the capture handle and the pinned
// pre-image of the call, which the managed run owns and hands to no
// tool. The adapter therefore creates no stage and writes nothing after a
// passing probe: it reports the seam as a soft result, and the stopping
// capability answers every call with the proof of an operation that
// never started.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/fileversion/host"
	"github.com/dailz1/go-agent/tool"
)

// shellToolName is the name the confined shell is announced under.
const shellToolName = "shell"

// shellMaxOutputBytes bounds the bytes one shell call may change.
const shellMaxOutputBytes = 1 << 20

// shellSettings is the machine configuration the shell probes with.
type shellSettings struct {
	// Executable is the host executable the sandbox re-execs.
	Executable string

	// ServiceUID and ServiceGID are the identity the sandbox runs as.
	ServiceUID int
	ServiceGID int

	// VisiblePaths are the paths the sandbox shows.
	VisiblePaths []string

	// StageSlot is the bounded persistent slot a writable copy lives on.
	StageSlot string

	// ControlDir is the directory the durable records of an operation of
	// the staging area live in; empty keeps them in a private directory.
	ControlDir string
}

// shellScope names the scope of one shell call: the operation, the copy
// and the registered root the staging area serves.
type shellScope struct {
	// Operation is the operation the staging area belongs to.
	Operation fileversion.OperationID

	// Copy is the physical copy the call acts on.
	Copy fileversion.CopyState

	// Root is the canonical absolute path of the registered root.
	Root string
}

// sessionScope reports the copy and the registered root of the session.
type sessionScope func(ctx context.Context) (host.SessionStatus, error)

// shellLane is the confined shell with its policy.
type shellLane struct {
	// Tool is the confined shell tool.
	Tool tool.Tool

	// Policy is the policy the tool is frozen with.
	Policy host.Policy

	stager *shellStager
}

// newShellLane returns the confined shell over the machine configuration.
//
// The scope source reports the session the shell serves: the session is
// open when the first call arrives, never when the lane is built.
func newShellLane(settings shellSettings, scope sessionScope) *shellLane {
	stager := &shellStager{settings: settings}
	return &shellLane{
		Tool: shellTool{stager: stager, scope: scope},
		Policy: host.Policy{
			Access:         host.UnknownWrites,
			MaxOutputBytes: shellMaxOutputBytes,
			Stopper:        shellStopper{},
			Stager:         stager,
			Writes:         refusingWriteGate{},
		},
	}
}

// shellStager is the staging capability of the confined shell.
//
// The capability probes the real staging service of the version layer
// over the registered root. The scope of a call is bound when the call
// arrives: the probe of one call serves the operation and the copy of
// that call.
type shellStager struct {
	settings shellSettings

	mu    sync.Mutex
	scope shellScope
}

// bind records the scope of the call in flight.
func (s *shellStager) bind(scope shellScope) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scope = scope
}

// scopeNow returns the scope of the call in flight.
func (s *shellStager) scopeNow() shellScope {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.scope
}

// Probe reports the confinement the staging service offers for the call.
//
// The probe runs on every call and keeps nothing. A scope that admits
// nothing is reported as a confinement that is unavailable, with the
// reason saying why.
func (s *shellStager) Probe(ctx context.Context, req fileversion.Requirements) fileversion.Capability {
	scope := s.scopeNow()
	cfg, err := stageConfig(s.settings.Executable, s.settings, scope.Root)
	if err != nil {
		return fileversion.Capability{Mode: fileversion.ModeNeither, Reasons: []fileversion.Reason{{
			Code: fileversion.ReasonUnsupportedPlatform, Step: fileversion.ProbeStepPreconditions, Detail: err.Error(),
		}}}
	}
	stager, err := fileversion.NewStager(fileversion.StageScope{
		Operation: scope.Operation, Copy: scope.Copy, Root: scope.Root,
	}, cfg)
	if err != nil {
		return fileversion.Capability{Mode: fileversion.ModeNeither, Reasons: []fileversion.Reason{{
			Code: fileversion.ReasonUnsupportedPlatform, Step: fileversion.ProbeStepPreconditions, Detail: err.Error(),
		}}}
	}
	return stager.Probe(ctx, req)
}

// Create creates no stage: the pinned pre-image of a call is the tree of
// its head node, which the managed run reads and hands to no tool.
func (s *shellStager) Create(_ context.Context, _ fileversion.Preimage, _ fileversion.Mode) (*fileversion.Stage, error) {
	return nil, fmt.Errorf("the stage of the shell call %q needs the pinned pre-image of the call, the tree of its head node, which the managed run owns: %w",
		s.scopeNow().Operation, host.ErrConfinementUnavailable)
}

// shellStopper proves that the writers of one shell call stopped.
//
// The adapter creates no stage, so a shell call starts no writer: the
// proof of every call is the proof of an operation that never started.
type shellStopper struct{}

// VerifyStop answers the proof of an operation that never started.
func (shellStopper) VerifyStop(_ context.Context, op fileversion.OperationID) (fileversion.StopProof, error) {
	return fileversion.StopProof{
		Stop: fileversion.StopEvidence{
			Method: "host", IssuerID: "fileversion-example", ExecutionDomain: "managed-run",
			ArmID: string(op), OperationID: op,
		},
		Disposition: fileversion.DispositionNeverStarted,
		SealID:      "shell:" + string(op),
	}, nil
}

// shellTool is the confined shell tool.
type shellTool struct {
	// stager is the staging capability the tool probes with.
	stager *shellStager

	// scope reports the copy and the registered root of the session.
	scope sessionScope
}

// Info announces the confined shell.
func (shellTool) Info() tool.ToolInfo {
	parameters := tool.NewParameterSchema()
	parameters.Properties["command"] = tool.Param("string", "the command line to run inside the private copy of the workspace")
	parameters.Properties["cwd"] = tool.Param("string", "the working directory inside the copy; the copy's root when empty")
	parameters.Required = []string{"command"}
	return tool.ToolInfo{
		Name:             shellToolName,
		Description:      "runs one command inside a bounded private copy of the workspace and returns its output; the live workspace changes only through the approved net write-back of the copy",
		Parameters:       parameters,
		RequiresApproval: true,
	}
}

// Execute probes the machine and runs the command when the probe offers
// a stage.
//
// A call without an operation and a probe that answers Neither are soft
// results the model reads. A probe that offers a stage reaches the seam
// the managed run owns; the result names it and nothing was written.
func (t shellTool) Execute(ctx context.Context, args json.RawMessage) (*tool.ToolResult, error) {
	var request struct {
		Command string `json:"command"`
		Cwd     string `json:"cwd"`
	}
	if err := json.Unmarshal(args, &request); err != nil || strings.TrimSpace(request.Command) == "" {
		return tool.NewErrorResult("the %s call names no command", shellToolName), nil
	}
	op, err := host.OperationFromContext(ctx)
	if err != nil {
		return tool.NewErrorResult("the %s call carries no approved operation: the owner was not asked or refused the call", shellToolName), nil
	}
	if err := t.bind(ctx, op); err != nil {
		return tool.NewErrorResult("%v", err), nil
	}
	capability := t.stager.Probe(ctx, fileversion.Requirements{
		Tool: shellToolName, Target: t.stager.scopeNow().Root, Writable: true,
	})
	if capability.Mode == fileversion.ModeNeither {
		return tool.NewErrorResult("%s", shellRefusal(capability)), nil
	}
	return tool.NewErrorResult("the %s call found a %s stage, but the stage of a call is materialized from the pinned pre-image of its head node, which the managed run owns and hands to no tool, and the import of its net change needs the seat of the call: nothing was staged and nothing was written",
		shellToolName, capability.Mode), nil
}

// bind records the scope of the call: the operation of the registration,
// the copy and the registered root the session reported.
func (t shellTool) bind(ctx context.Context, op *host.Operation) error {
	status, err := t.scope(ctx)
	if err != nil {
		return err
	}
	t.stager.bind(shellScope{
		Operation: fileversion.OperationID(op.Registration.ID + ":shell"),
		Copy: fileversion.CopyState{
			CopyID: status.Copy, RegistrationID: status.Registration.RegistrationID, Generation: status.Generation,
		},
		Root: status.Registration.CanonicalPath,
	})
	return nil
}

// shellRefusal renders the refusal of a probe that offers no stage.
//
// Every reason of the probe is one line: its stable code, the step it
// came from and its sentence.
func shellRefusal(capability fileversion.Capability) string {
	var out strings.Builder
	fmt.Fprintf(&out, "the %s is closed on this machine: the probe answered %s", shellToolName, capability.Mode)
	for _, reason := range capability.Reasons {
		fmt.Fprintf(&out, "\n  - %s (step %d): %s", reason.Code, reason.Step, reason.Detail)
	}
	return out.String()
}

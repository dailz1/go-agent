package host

// The capture policy of a frozen registration.
//
// A policy says how much of the workspace a tool may touch and which
// host capabilities enforce that. It is frozen with the registration
// before the agent is built, so a run never resolves a policy from a
// tool's name, from an annotation or from a registry that changed after
// the freeze.
//
// The access levels are closed: NoWorkspace, ReadOnly, KnownTargets and
// UnknownWrites. A policy that names none of them declares nothing, and
// a policy that declares nothing is refused rather than guessed.
//
// Three capabilities are host capabilities. The stopper proves that the
// writers of an operation stopped, the stager offers the bounded
// private copy an unknown write set may write, and the write gate runs
// an approved write through the version layer's write service. None of
// them is inferred from a tool's name: naming the target paths of a
// known-target call does not authorize an arbitrary write
// implementation.

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/dailz1/go-agent/fileversion"
)

// Access is the workspace access a policy grants.
type Access uint8

const (
	// AccessUnknown is the zero access: the policy declares nothing.
	AccessUnknown Access = iota

	// NoWorkspace grants access to nothing of the workspace. A tool with
	// this access may continue after the reply switched lines.
	NoWorkspace

	// ReadOnly grants access to the reads of the workspace. The tool
	// touches the workspace, so it is refused once the reply switched
	// lines.
	ReadOnly

	// KnownTargets grants access to the paths the policy's extractor
	// names. The writes go through the write service.
	KnownTargets

	// UnknownWrites grants access to a write set the tool does not
	// name. The tool writes into a bounded private copy, and its net
	// change returns through the write service.
	UnknownWrites
)

// String names the access level.
func (a Access) String() string {
	switch a {
	case NoWorkspace:
		return "NoWorkspace"
	case ReadOnly:
		return "ReadOnly"
	case KnownTargets:
		return "KnownTargets"
	case UnknownWrites:
		return "UnknownWrites"
	default:
		return "Unknown"
	}
}

// PathExtractor extracts the approved relative paths of one tool call.
// The paths are the ones the capture lane may read and the ones the
// write service may write.
type PathExtractor func(args json.RawMessage) ([]string, error)

// Stopper is the host capability that proves the writers of an
// operation stopped, including the descendants the operation started.
type Stopper interface {
	// VerifyStop proves the stopping fact of the operation and returns
	// the durable proof. It fails while a writer is alive.
	VerifyStop(ctx context.Context, op fileversion.OperationID) (fileversion.StopProof, error)
}

// Stager is the host capability that offers the bounded private copy an
// unknown write set may write.
type Stager interface {
	// Probe reports the confinement the staging service can offer.
	Probe(ctx context.Context, req fileversion.Requirements) fileversion.Capability

	// Create creates the bounded private copy the call may write. The
	// copy cannot write through to the live workspace.
	Create(ctx context.Context, p fileversion.Preimage, want fileversion.Mode) (*fileversion.Stage, error)
}

// WriteGate is the host capability that runs one approved write through
// the version layer's write service. A policy that grants a write
// carries one: naming the paths does not authorize an arbitrary write
// implementation.
type WriteGate interface {
	// Write runs the write of one approved path through the write
	// service and returns its receipt.
	Write(ctx context.Context, path string, content []byte) (fileversion.WriteReceipt, error)
}

// Policy is the frozen policy of one registration.
type Policy struct {
	// Access is the workspace access the policy grants.
	Access Access

	// Targets extracts the approved relative paths of a known-target
	// call. It is nil for every other access level.
	Targets PathExtractor

	// MaxOutputBytes is the cap the call's output must respect.
	MaxOutputBytes int64

	// Stopper proves that the call's writers stopped.
	Stopper Stopper

	// Stager offers the bounded private copy of an unknown write set.
	Stager Stager

	// Writes runs an approved write through the write service.
	Writes WriteGate
}

// Validate checks the combination of access level and capabilities.
//
// The rules are the ones the capture contract fixes. A known-target
// call needs an extractor and the enforcement of the write service: the
// declared paths alone do not authorize an arbitrary write
// implementation. An unknown write set needs the isolation of a
// bounded private copy, the capacity of the write service and a
// stopping capability. Every policy bounds its output.
//
// A policy that names no access level declares nothing, and that is
// unknown rather than invalid.
func (p Policy) Validate() error {
	switch p.Access {
	case AccessUnknown:
		return fmt.Errorf("fileversion/host: the policy declares no access: %w", ErrUnknownPolicy)
	case NoWorkspace, ReadOnly:
		if p.Targets != nil {
			return fmt.Errorf("fileversion/host: the %s policy names target paths: %w", p.Access, ErrInvalidPolicy)
		}
		if p.Writes != nil {
			return fmt.Errorf("fileversion/host: the %s policy carries a write gate: %w", p.Access, ErrInvalidPolicy)
		}
		if p.Stager != nil {
			return fmt.Errorf("fileversion/host: the %s policy carries a stager: %w", p.Access, ErrInvalidPolicy)
		}
	case KnownTargets:
		if p.Targets == nil {
			return fmt.Errorf("fileversion/host: the known-target policy has no extractor: %w", ErrInvalidPolicy)
		}
		if p.Writes == nil {
			return fmt.Errorf("fileversion/host: the known-target policy has no write service: %w", ErrInvalidPolicy)
		}
		if p.Stager != nil {
			return fmt.Errorf("fileversion/host: the known-target policy carries a stager: %w", ErrInvalidPolicy)
		}
		if p.Stopper == nil {
			return fmt.Errorf("fileversion/host: the known-target policy has no stopping capability: %w", ErrStopUnconfirmed)
		}
	case UnknownWrites:
		if p.Targets != nil {
			return fmt.Errorf("fileversion/host: the unknown-write policy names target paths: %w", ErrInvalidPolicy)
		}
		if p.Writes == nil {
			return fmt.Errorf("fileversion/host: the unknown-write policy has no write service: %w", ErrInvalidPolicy)
		}
		if p.Stager == nil {
			return fmt.Errorf("fileversion/host: the unknown-write policy has no isolation: %w", ErrConfinementUnavailable)
		}
		if p.Stopper == nil {
			return fmt.Errorf("fileversion/host: the unknown-write policy has no stopping capability: %w", ErrStopUnconfirmed)
		}
	default:
		return fmt.Errorf("fileversion/host: the policy names the unknown access %d: %w", p.Access, ErrInvalidPolicy)
	}
	if p.MaxOutputBytes <= 0 {
		return fmt.Errorf("fileversion/host: the %s policy bounds no output: %w", p.Access, ErrInvalidPolicy)
	}
	return nil
}

// AllowsAfterSwitch reports whether a registration may still run after
// the reply switched lines.
//
// A tool that touches the workspace is refused: the switched reply no
// longer describes the workspace the call would read or write. A tool
// that never touches the workspace may continue.
func (p Policy) AllowsAfterSwitch() bool {
	return p.Access == NoWorkspace
}

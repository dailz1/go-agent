package main

// The fake program: a deterministic model of a resident modeling program.
//
// The program holds the resident state beside the managed run, and the two
// sides talk over a pair of pipes. The adapter sends the commands and the
// program answers with its events: WROTE with the file list of an export,
// READY when it stops at a barrier, DONE with the outcome of the command
// and MAY_EXIT when it has nothing left to do. Every exchange has a
// deadline, and no exchange waits for a clock.
//
// The fake injects the failures a real program produces: the wrong
// identity, the wrong hash, the wrong dirty version, a pre-image that
// changed while it was queued, an answer that comes too late and a
// program that is lost while it works.

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/dailz1/go-agent/fileversion"
)

// The fake implements the adapter contract of the fileversion package.
var _ fileversion.ProgramAdapter = (*Program)(nil)

// Barrier names a point where the fake program stops and waits for the
// release of the adapter.
type Barrier string

const (
	// BarrierBeforeReplace stops the program before it replaces a file.
	BarrierBeforeReplace Barrier = "beforeReplace"

	// BarrierAfterExport stops the program after it wrote an export.
	BarrierAfterExport Barrier = "afterExport"

	// BarrierDuringLoad stops the program while it loads a target.
	BarrierDuringLoad Barrier = "duringLoad"

	// BarrierBeforeConfirm stops the program before it confirms a result.
	BarrierBeforeConfirm Barrier = "beforeConfirm"
)

// Fault names a failure the fake program injects.
type Fault string

const (
	// FaultNone injects no failure.
	FaultNone Fault = ""

	// FaultWrongInstance reports another instance than the credential names.
	FaultWrongInstance Fault = "wrongInstance"

	// FaultWrongProject reports another engineering project.
	FaultWrongProject Fault = "wrongProject"

	// FaultWrongRoot names another root registration than the credential.
	FaultWrongRoot Fault = "wrongRoot"

	// FaultWrongHash reports another content hash than the export holds.
	FaultWrongHash Fault = "wrongHash"

	// FaultWrongDirtyVersion reports another dirty version.
	FaultWrongDirtyVersion Fault = "wrongDirtyVersion"

	// FaultQueuedImageChanged changes the bytes of a file that was queued
	// for replacement, so the pre-image the program reported is stale.
	FaultQueuedImageChanged Fault = "queuedImageChanged"

	// FaultLateReceipt answers after the deadline of the operation.
	FaultLateReceipt Fault = "lateReceipt"

	// FaultProcessLost loses the program while it works.
	FaultProcessLost Fault = "processLost"

	// FaultCrash ends the program before it answers.
	FaultCrash Fault = "crash"
)

// ProgramConfig is the configuration of the fake program.
type ProgramConfig struct {
	// InstanceID is the identity of the program instance.
	InstanceID string

	// EngineeringProjectID is the engineering project the instance holds.
	EngineeringProjectID string

	// Resident is the directory the resident files live in.
	Resident string

	// Files are the files of the program, in path order.
	Files []fileversion.ProgramFile

	// Barrier is the point the program stops at, empty for none.
	Barrier Barrier

	// Fault is the failure the program injects, empty for none.
	Fault Fault

	// Deadline bounds one exchange with the program.
	Deadline time.Duration

	// OnBarrier is called when the program stops at a barrier. The hook
	// may block: the program stays at the barrier until the hook returns.
	OnBarrier func(Barrier)

	// OnAttempt is called when an attempt of the program is registered.
	// The hook may block: the program does not start the attempt before
	// the hook returns.
	OnAttempt func(op fileversion.OperationID, state string)

	// OnEvent is called by the program when it writes an event. The hook
	// must not block: the program waits for its own protocol. The empty
	// event means that the program closed the pipe of its events.
	OnEvent func(event string)

	// LoadedHash is the content hash the program has open. It is empty
	// when the program accepts any target.
	LoadedHash string
}

// Program is the controllable fake of a resident modeling program.
//
// The fake holds the resident files, it exports them on request and it
// opens a target. Its barriers hold the program at a named point until the
// adapter releases it, and its faults make it answer with the wrong
// identity, with a stale pre-image, late or not at all.
//
// The adapter serializes the resident mutations: a second attempt waits for
// the first one, and the state of that attempt says so.
type Program struct {
	// Config is the configuration the program was started with.
	Config ProgramConfig

	mu       sync.Mutex
	run      sync.Mutex
	attempts map[string]string
	order    []string
	commands *os.File
	events   *os.File
	reader   *bufio.Reader
	ended    chan struct{}
	closed   bool
}

// NewProgram starts the fake program with the given configuration.
//
// The program runs in its own goroutine and the two sides talk over a pair
// of pipes. A deadline of zero bounds no exchange.
func NewProgram(cfg ProgramConfig) (*Program, error) {
	if cfg.InstanceID == "" || cfg.EngineeringProjectID == "" {
		return nil, fmt.Errorf("the fake program names no instance or no engineering project")
	}
	if cfg.Deadline == 0 {
		cfg.Deadline = 10 * time.Second
	}
	commandRead, commandWrite, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("the command pipe of the fake program: %w", err)
	}
	eventRead, eventWrite, err := os.Pipe()
	if err != nil {
		commandRead.Close()
		commandWrite.Close()
		return nil, fmt.Errorf("the event pipe of the fake program: %w", err)
	}
	p := &Program{
		Config:   cfg,
		attempts: map[string]string{},
		commands: commandWrite,
		events:   eventRead,
		reader:   bufio.NewReader(eventRead),
		ended:    make(chan struct{}),
	}
	process := &programProcess{
		Commands: commandRead,
		Events:   eventWrite,
		Script: programScript{
			Files:      cfg.Files,
			Resident:   cfg.Resident,
			Barrier:    cfg.Barrier,
			Fault:      cfg.Fault,
			Deadline:   cfg.Deadline,
			LoadedHash: cfg.LoadedHash,
			OnEvent:    cfg.OnEvent,
		},
		reader: bufio.NewReader(commandRead),
	}
	go func() {
		defer close(p.ended)
		_ = process.run()
	}()
	return p, nil
}

// Close stops the program and releases the pipes.
func (p *Program) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	p.commands.Close()
	return p.events.Close()
}

// Save exports or replaces the resident state under the credential.
//
// The credential names the program and the dirty version of the attempt,
// and the export names the exclusive directory the program writes into.
func (p *Program) Save(ctx context.Context, req fileversion.SaveRequest) (fileversion.SaveReceipt, error) {
	if err := p.checkCredential(req.Credential, "save"); err != nil {
		return fileversion.SaveReceipt{}, err
	}
	switch req.Mode {
	case "export":
		if req.ExportDir == "" {
			return fileversion.SaveReceipt{}, fmt.Errorf("the save names no export directory: %w", fileversion.ErrInvalid)
		}
	case "inPlace":
	default:
		return fileversion.SaveReceipt{}, fmt.Errorf("unknown save mode %q: %w", req.Mode, fileversion.ErrInvalid)
	}
	op := req.Credential.OperationID
	p.begin(op)
	p.run.Lock()
	defer p.run.Unlock()
	p.setState(op, fileversion.ProgramStateRunning)
	manifest, err := p.exchange(p.exportCommand(req))
	if err != nil {
		p.setState(op, fileversion.ProgramStateSealedFailed)
		return fileversion.SaveReceipt{}, err
	}
	p.setState(op, fileversion.ProgramStateSealedComplete)
	return p.saveReceipt(req, manifest), nil
}

// Load opens the target of the credential in the program.
//
// The credential names the target node and the expected content hash of the
// target, and the report repeats the hash the program has open.
func (p *Program) Load(ctx context.Context, req fileversion.LoadRequest) (fileversion.LoadReceipt, error) {
	if err := p.checkCredential(req.Credential, "load"); err != nil {
		return fileversion.LoadReceipt{}, err
	}
	op := req.Credential.OperationID
	p.begin(op)
	p.run.Lock()
	defer p.run.Unlock()
	p.setState(op, fileversion.ProgramStateRunning)
	if _, err := p.exchange("LOAD " + req.Credential.ExpectedHash); err != nil {
		p.setState(op, fileversion.ProgramStateSealedFailed)
		return fileversion.LoadReceipt{}, err
	}
	p.setState(op, fileversion.ProgramStateSealedComplete)
	return p.loadReceipt(req), nil
}

// checkCredential verifies that the credential names this program and
// carries what the action needs.
//
// An identity number is no bearer secret, but the program still compares
// the fields it was given before it does any work.
func (p *Program) checkCredential(cred fileversion.ProgramCredential, action string) error {
	if cred.CredentialID == "" {
		return fmt.Errorf("the credential names no credential: %w", fileversion.ErrInvalid)
	}
	if cred.Program.InstanceID != p.Config.InstanceID ||
		cred.Program.EngineeringProjectID != p.Config.EngineeringProjectID {
		return fmt.Errorf("the credential names the program %q of %q, not %q of %q: %w",
			cred.Program.InstanceID, cred.Program.EngineeringProjectID,
			p.Config.InstanceID, p.Config.EngineeringProjectID, fileversion.ErrProgramIdentityMismatch)
	}
	switch action {
	case "save":
		if cred.ExportDirID == "" {
			return fmt.Errorf("the save credential names no export directory: %w", fileversion.ErrInvalid)
		}
	case "load":
		if cred.TargetNode == nil {
			return fmt.Errorf("the load credential names no target node: %w", fileversion.ErrInvalid)
		}
		if cred.ExpectedHash == "" {
			return fmt.Errorf("the load credential names no expected hash: %w", fileversion.ErrInvalid)
		}
	}
	return nil
}

// exportCommand is the command that writes the file list of the program.
func (p *Program) exportCommand(req fileversion.SaveRequest) string {
	if req.Mode == "inPlace" {
		return "INPLACE " + p.Config.Resident
	}
	return "EXPORT " + req.ExportDir
}

// begin registers an attempt of the program.
//
// The attempt starts queued: the program serializes the resident
// mutations, so it waits for the attempt that runs.
func (p *Program) begin(op fileversion.OperationID) {
	p.mu.Lock()
	key := string(op)
	if _, ok := p.attempts[key]; !ok {
		p.order = append(p.order, key)
	}
	p.attempts[key] = fileversion.ProgramStateQueued
	p.mu.Unlock()
	if p.Config.OnAttempt != nil {
		p.Config.OnAttempt(op, fileversion.ProgramStateQueued)
	}
}

// setState records the state of an attempt.
func (p *Program) setState(op fileversion.OperationID, state string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.attempts[string(op)] = state
}

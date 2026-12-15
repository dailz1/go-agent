package main

// The assembly of the managed session.

// The run subcommand turns a managed directory into a project, takes the
// process ownership of the session store before the store is opened,
// freezes the registrations of the run — the known-target edit tool, the
// confined shell, the one-shot codemode and, through the session, the
// five version tools — installs the approval callbacks of the owner and
// the fake modeling program, and opens the session. The loop serves the
// prompts. On exit the session is closed: a session that still owns
// work refuses, and the example reports the refusal and leaves with a
// non-zero code instead of swallowing it.

// The session store is the kernel's JSONL store behind a wrapper that
// notes which lifecycle records the kernel confirmed durable: the
// wrap-up of the loop prints the fact that a queued input record landed.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/codemode"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/fileversion/host"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/store"
)

// serve boots the project, owns the session store, opens the managed
// session, serves the prompts and closes everything it opened.
//
// The exit code reports work that stayed pending: a session that still
// owns a run, a prepared record or an obligation refuses to close, and
// the example says so instead of leaving with the code zero.
func serve(ctx context.Context, settings runSettings, provider llm.Provider, in io.Reader, out io.Writer) int {
	c := newConsole(in, out)
	if err := settings.prepare(); err != nil {
		c.printf("fileversion: %v\n", err)
		return 1
	}
	example, err := assemble(ctx, settings, provider, c)
	if err != nil {
		c.printf("fileversion: %v\n", err)
		return 1
	}
	code := 0
	if err := loop(ctx, example.session, c, example.handle); err != nil {
		c.printf("fileversion: %v\n", err)
		code = 1
	}
	return code | example.close(ctx, c)
}

// example is one open managed session with everything it owns.
type example struct {
	// session is the managed session.
	session *host.Session

	// handle serves the prompts of the owner.
	handle *sessionHandle

	// approver is the approval flow of the owner.
	approver *approver

	// records notes the lifecycle records the store confirmed.
	records *recordLog

	// shell is the confined shell lane of the run.
	shell *shellLane

	// edit is the known-target edit lane of the run.
	edit *editLane

	// owned is the session store the session borrows.
	owned *host.OwnedStore

	// program is the fake modeling program.
	program io.Closer
}

// assemble boots the project, owns the session store, builds the lanes
// of the run and opens the session.
func assemble(ctx context.Context, settings runSettings, provider llm.Provider, c *console) (*example, error) {
	if _, err := bootstrapProject(ctx, settings.project()); err != nil {
		return nil, err
	}
	executable, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("the executable of this process cannot be named: %w", err)
	}
	owned, records, err := ownStore(ctx, settings.Store)
	if err != nil {
		return nil, err
	}
	program, err := newHostProgram(settings.Store)
	if err != nil {
		_ = owned.Release()
		return nil, err
	}
	approver := newApprover(c)
	edit := newEditLane()
	var session *host.Session
	scope := func(ctx context.Context) (host.SessionStatus, error) { return session.Status(ctx) }
	shell := newShellLane(shellSettings{
		Executable: executable, ServiceUID: os.Getuid(), ServiceGID: os.Getgid(),
		VisiblePaths: []string{settings.Workspace, os.TempDir()}, StageSlot: settings.Slot,
		ControlDir: settings.stageControl(),
	}, scope)
	codemodeLane, codemodePolicy, err := newCodemodeLane(edit.stopper, settings.CodemodePaths)
	if err != nil {
		_ = owned.Release()
		return nil, err
	}
	session, err = host.Open(ctx, host.Config{
		RepositoryPath: settings.Repository, RootRegistryPath: settings.Registry,
		WorkspacePath: settings.Workspace, Project: settings.Project, CopyID: settings.Copy, ThreadID: settings.Thread,
		Store:        owned,
		Provider:     provider,
		AgentOptions: agentOptions(),
		Registrations: []host.Registration{
			{ID: "edit", Tool: edit.Tool, Policy: edit.Policy},
			{ID: "shell", Tool: shell.Tool, Policy: shell.Policy},
			{ID: "codemode", Tool: codemodeLane.Tool(), Policy: codemodePolicy},
		},
		ProgramAdapters: []host.ProgramAdapter{program}, Approval: approver.Approval,
		Preview:   approver.Preview,
		Writeback: approver.Writeback,
	})
	if err != nil {
		_ = owned.Release()
		return nil, err
	}
	return &example{
		session: session, approver: approver, records: records, owned: owned, program: program, shell: shell, edit: edit,
		handle: &sessionHandle{
			session: session, approver: approver, thread: settings.Thread, maxIterations: settings.MaxIterations, records: records,
			repository: func(ctx context.Context) (*fileversion.Store, error) {
				return fileversion.Open(ctx, settings.Repository)
			},
		},
	}, nil
}

// close closes the session, the fake program and the session store, and
// returns the exit code their refusals ask for: a session that still
// owns work reports the pending work and the code is not zero.
func (e *example) close(ctx context.Context, c *console) int {
	code := 0
	if err := e.session.Close(ctx); err != nil {
		code = 1
		if errors.Is(err, fileversion.ErrPendingWork) {
			c.printf("fileversion: the session still owns work and did not close: %v\n", err)
		} else {
			c.printf("fileversion: close the session: %v\n", err)
		}
	}
	if err := e.program.Close(); err != nil {
		c.printf("fileversion: stop the fake program: %v\n", err)
		code = 1
	}
	if err := e.owned.Release(); err != nil {
		c.printf("fileversion: release the session store: %v\n", err)
		code = 1
	}
	return code
}

// ownStore takes the process ownership of the session store and opens
// the kernel's JSONL store behind the wrapper that notes the confirmed
// records.
func ownStore(ctx context.Context, dir string) (*host.OwnedStore, *recordLog, error) {
	records := &recordLog{}
	owned, err := host.OwnStore(ctx, host.StoreConfig{
		Namespace:     storeNamespace,
		OwnershipRoot: dir,
		Open: func(ctx context.Context) (host.DurableStore, error) {
			opened, err := store.NewJSONL(filepath.Join(dir, "threads"))
			if err != nil {
				return nil, err
			}
			return &confirmingStore{DurableStore: opened, records: records}, nil
		},
	})
	return owned, records, err
}

// confirmingStore is the session store of the example: the kernel's
// store, and a note of every lifecycle record the kernel confirmed
// durable.
type confirmingStore struct {
	// DurableStore is the kernel's store.
	host.DurableStore

	// records receives the kinds of the confirmed records.
	records *recordLog
}

// SyncThreadRecord confirms that one exact record is durable and notes
// its kind.
func (s *confirmingStore) SyncThreadRecord(ctx context.Context, thread string, rec store.Record) error {
	if err := s.DurableStore.SyncThreadRecord(ctx, thread, rec); err != nil {
		return err
	}
	s.records.note(rec.Kind)
	return nil
}

// newCodemodeLane returns the one-shot codemode tool of the run with the
// policy it is frozen with.
//
// The adapter owns no instance: every call builds an exclusive instance
// of its own through the constructor of the host, and the background
// mode stays disabled. The outer tool needs a write-granting policy,
// because the instance inherits the write gate of the call: the paths
// are the ones a script may write through the edit tool of the run, and
// the stopping capability is the one of the edit tool, which records
// the receipts of the writes a script made through it.
func newCodemodeLane(stopper *editStopper, paths []string) (*host.Codemode, host.Policy, error) {
	if len(paths) == 0 {
		paths = []string{"codemode.out"}
	}
	adapter, err := host.NewCodemode(codemode.Config{})
	if err != nil {
		return nil, host.Policy{}, err
	}
	return adapter, host.Policy{
		Access:         host.KnownTargets,
		Targets:        func(json.RawMessage) ([]string, error) { return slices.Clone(paths), nil },
		MaxOutputBytes: editMaxOutputBytes,
		Stopper:        stopper,
		Writes:         refusingWriteGate{},
	}, nil
}

// hostProgram adapts the fake modeling program to the program adapter of
// the host: the host asks a program for its identity alone, and the
// example closes the program with the session.
type hostProgram struct {
	// program is the fake program.
	program *Program
}

// ProgramID names the program instance.
func (p *hostProgram) ProgramID() string {
	return p.program.Config.InstanceID
}

// Close stops the fake program.
func (p *hostProgram) Close() error {
	return p.program.Close()
}

// newHostProgram starts the fake modeling program of the example. Its
// resident directory lives beside the session store, outside the managed
// directory.
func newHostProgram(stateDir string) (*hostProgram, error) {
	resident := filepath.Join(stateDir, "program")
	if err := os.MkdirAll(resident, 0o700); err != nil {
		return nil, fmt.Errorf("create the resident directory of the fake program: %w", err)
	}
	program, err := NewProgram(ProgramConfig{
		InstanceID: "example-instance", EngineeringProjectID: "example-project", Resident: resident,
		Files: []fileversion.ProgramFile{{Path: "model/part.txt", Size: 4, Mode: 0o644}},
	})
	if err != nil {
		return nil, err
	}
	return &hostProgram{program: program}, nil
}

// agentOptions are the options of the managed agent: a system prompt that
// names the tools. The mandatory options of a managed session are
// installed by the host after them.
func agentOptions() []agent.Option {
	return []agent.Option{agent.WithSystemPrompt(
		"You edit a versioned workspace. Use edit_file to write a known file, list_versions and read_version to look at versions, " +
			"switch_version to move to another version, and shell only when a command is needed. Every write needs the owner's approval.")}
}

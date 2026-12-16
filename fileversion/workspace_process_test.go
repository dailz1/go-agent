//go:build linux

package fileversion

// The two-process acceptance of the workspace layer: two live host
// processes ordered by pipe handshakes and by the locks themselves.
//
// Every scenario runs the test binary again as a second process
// (TestWorkspaceProcessChild), hands it the fixture over the environment
// and drives it one command at a time over stdin. Every step the child
// takes answers with one event on stdout, and the lock seam of the package
// reports every lock the child takes, holds and releases, so the parent
// reads the order the two processes kept instead of inferring it. The
// deadline on every wait turns a hang into a failure; no step waits for a
// duration to establish an order.
//
// The evidence here is process evidence: a process that holds a lock, a
// process that is killed while it holds one. A killed process proves
// process recovery, never power loss; the power-cut evidence lives in the
// crash matrices.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const (
	wpScenarioEnv = "FILEVERSION_WP_SCENARIO"
	wpBriefEnv    = "FILEVERSION_WP_BRIEF"
)

// wpBrief is what a child process needs to open the fixture of its
// parent: the paths and the identity of the source copy.
type wpBrief struct {
	Repo      string `json:"repo"`
	Registry  string `json:"registry"`
	Root      string `json:"root"`
	Project   string `json:"project"`
	Namespace string `json:"namespace"`
	Copy      string `json:"copy"`

	Obligation ObligationID `json:"obligation"`
	Owner      Owner        `json:"owner"`
	Thread     ThreadRef    `json:"thread"`
	NewThread  ThreadRef    `json:"newThread"`
	Base       VersionRef   `json:"base"`
	Target     VersionRef   `json:"target"`

	// CapRoot holds the arenas of the capacity manager a child builds.
	CapRoot string `json:"capRoot"`
}

// wpCmd is one command of the parent to a child.
type wpCmd struct {
	Cmd       string `json:"cmd"`
	Op        string `json:"op,omitempty"`
	NewCopy   string `json:"newCopy,omitempty"`
	NewLine   string `json:"newLine,omitempty"`
	Line      uint64 `json:"line,omitempty"`
	Parent    uint64 `json:"parent,omitempty"`
	Node      uint64 `json:"node,omitempty"`
	File      string `json:"file,omitempty"`
	Content   string `json:"content,omitempty"`
	TimeoutMS int    `json:"timeoutMS,omitempty"`
}

// wpEvent is one event of a child to its parent.
type wpEvent struct {
	Ev   string `json:"ev"`
	Lock string `json:"lock,omitempty"`
	Err  string `json:"err,omitempty"`
	Dest string `json:"dest,omitempty"`
	Node uint64 `json:"node,omitempty"`
	Line uint64 `json:"line,omitempty"`
	Tag  string `json:"tag,omitempty"`

	LineAdvanced     bool   `json:"lineAdvanced,omitempty"`
	GenerationMoved  bool   `json:"generationMoved,omitempty"`
	LockOrder        bool   `json:"lockOrder,omitempty"`
	RootChanged      bool   `json:"rootChanged,omitempty"`
	DeadlineExceeded bool   `json:"deadlineExceeded,omitempty"`
	Completed        bool   `json:"completed,omitempty"`
	Kind             string `json:"kind,omitempty"`
}

// TestWorkspaceProcessChild is the child-process entry of the two-process
// tests. It does nothing unless the parent selected the scenario.
func TestWorkspaceProcessChild(t *testing.T) {
	if os.Getenv(wpScenarioEnv) == "" {
		t.Skip("child process entry")
	}
	var brief wpBrief
	if err := json.Unmarshal([]byte(os.Getenv(wpBriefEnv)), &brief); err != nil {
		fmt.Printf("{\"ev\":\"error\",\"err\":\"brief: %s\"}\n", err)
		os.Exit(3)
	}
	c := &wpChildState{brief: brief, pid: os.Getpid()}
	lockTrace = func(event, what string) { c.emit(wpEvent{Ev: "lock", Lock: event + " " + what}) }
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<20)
	for in.Scan() {
		var cmd wpCmd
		if err := json.Unmarshal(in.Bytes(), &cmd); err != nil {
			c.fail(fmt.Errorf("command %q: %w", in.Text(), err))
		}
		if cmd.Cmd == "quit" {
			c.emit(wpEvent{Ev: "bye"})
			return
		}
		if err := c.run(cmd); err != nil {
			c.fail(err)
		}
	}
}

// wpChildState is the state of one child between commands.
type wpChildState struct {
	brief     wpBrief
	pid       int
	out       sync.Mutex
	workspace *Workspace
	store     *Store
	registry  func()
	source    func()
	seat      *Seat
}

func (c *wpChildState) emit(event wpEvent) {
	c.out.Lock()
	defer c.out.Unlock()
	_ = json.NewEncoder(os.Stdout).Encode(event)
}

// fail reports the error classes the parent asserts on and exits.
func (c *wpChildState) fail(err error) {
	c.emit(wpEvent{Ev: "error", Err: err.Error(),
		LineAdvanced: errors.Is(err, ErrLineAdvanced), GenerationMoved: errors.Is(err, ErrGenerationChanged),
		LockOrder: errors.Is(err, ErrLockOrder), RootChanged: errors.Is(err, ErrRootChanged),
		DeadlineExceeded: errors.Is(err, context.DeadlineExceeded)})
	os.Exit(3)
}

// run performs one command; a failure returns to the caller, which
// reports it and exits.
func (c *wpChildState) run(cmd wpCmd) error {
	ctx := context.Background()
	switch cmd.Cmd {
	case "open":
		w, err := OpenWorkspace(ctx, c.brief.config(nil))
		if err != nil {
			return err
		}
		c.workspace = w
		c.emit(wpEvent{Ev: "opened"})
	case "open-store":
		s, err := Open(ctx, c.brief.Repo)
		if err != nil {
			return err
		}
		c.store = s
		c.emit(wpEvent{Ev: "opened"})
	case "open-store-nosync":
		s, err := Open(ctx, c.brief.Repo, withFS(wpNoSyncFS{osFS{}}))
		if err != nil {
			return err
		}
		c.store = s
		c.emit(wpEvent{Ev: "opened"})
	case "seat":
		seat, err := c.workspace.Acquire(ctx, AdmissionRequest{CopyID: c.brief.Copy, Thread: c.brief.Thread, Mode: "write"})
		if err != nil {
			return err
		}
		c.seat = seat
		c.emit(wpEvent{Ev: "seated"})
	case "seat-bounded":
		bounded, cancel := context.WithTimeout(ctx, time.Duration(cmd.TimeoutMS)*time.Millisecond)
		defer cancel()
		seat, err := c.workspace.Acquire(bounded, AdmissionRequest{CopyID: c.brief.Copy, Thread: c.brief.Thread, Mode: "write"})
		if err == nil {
			_ = seat.Release(ctx)
			c.emit(wpEvent{Ev: "seated"})
			return nil
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		c.emit(wpEvent{Ev: "seat-refused", Err: err.Error()})
	case "plan":
		intent, err := c.plan(ctx, OperationID(cmd.Op), cmd.NewCopy)
		if err != nil {
			return err
		}
		c.emit(wpEvent{Ev: "planned", Dest: intent.Plan.Destination.CanonicalPath, Node: uint64(intent.Plan.Node)})
	case "handoff":
		if _, err := c.workspace.HandoffBranch(ctx, BranchHandoff{Intent: OperationID(cmd.Op), Seat: c.seat, Owner: c.brief.Owner}); err != nil {
			return err
		}
		c.emit(wpEvent{Ev: "handed-off"})
	case "registry":
		release, err := c.workspace.acquireRegistry(ctx)
		if err != nil {
			return err
		}
		c.registry = release
		c.emit(wpEvent{Ev: "registry-held"})
	case "probe-source":
		// One nonblocking attempt on the copy lock of the source: the
		// observation that acquiring the source would block.
		path := filepath.Join(c.brief.Repo, copiesName, c.brief.Copy+".lock")
		fd, err := syscall.Open(path, lockOpenFlags, 0)
		if err != nil {
			return err
		}
		err = flock(nil, fd, syscall.LOCK_EX)
		_ = syscall.Close(fd)
		if !errors.Is(err, ErrBusy) {
			return fmt.Errorf("the source lock of %s was free while the other process held it: %v", c.brief.Copy, err)
		}
		c.emit(wpEvent{Ev: "source-busy"})
	case "wait-source":
		release, err := c.workspace.acquireCopy(ctx, c.brief.Copy)
		if err != nil {
			return err
		}
		c.source = release
		c.emit(wpEvent{Ev: "source-won"})
	case "drop-source":
		c.source()
		c.source = nil
		c.emit(wpEvent{Ev: "source-dropped"})
	case "drop-registry":
		c.registry()
		c.registry = nil
		c.emit(wpEvent{Ev: "registry-dropped"})
	case "advance-generation":
		if err := c.advanceGeneration(ctx, cmd.Op); err != nil {
			return err
		}
		c.emit(wpEvent{Ev: "advanced", Kind: "generation"})
	case "advance-head":
		if err := c.advanceHead(ctx, cmd.Op); err != nil {
			return err
		}
		c.emit(wpEvent{Ev: "advanced", Kind: "head"})
	case "materialize":
		capacity := NewCapacityManager(c.brief.capacityPlan(c.pid))
		outcome, err := c.workspace.MaterializeBranch(ctx, BranchMaterialize{Intent: OperationID(cmd.Op), Capacity: capacity, Limits: wpLimits()})
		if err != nil {
			c.emit(wpEvent{Ev: "materialized", Err: err.Error(),
				GenerationMoved: errors.Is(err, ErrGenerationChanged), LockOrder: errors.Is(err, ErrLockOrder)})
			return nil
		}
		c.emit(wpEvent{Ev: "materialized", Dest: outcome.Destination, Node: uint64(outcome.Node), Line: uint64(outcome.Line), Completed: outcome.Completed})
	case "commit":
		result, err := c.store.CommitNode(ctx, cmd.Op, NodeRequest{
			Line: LineID(cmd.Line), Parent: NodeID(cmd.Parent), NewLine: cmd.NewLine,
			Changes: []Change{blobChange(cmd.File, cmd.Content, 0o644)},
		})
		if err != nil {
			c.emit(wpEvent{Ev: "committed", Err: err.Error(), LineAdvanced: errors.Is(err, ErrLineAdvanced)})
			return nil
		}
		c.emit(wpEvent{Ev: "committed", Node: uint64(result.ID), Line: uint64(result.Line), Tag: cmd.Content})
	case "manifest":
		manifest, err := c.store.Manifest(ctx, NodeID(cmd.Node))
		if err != nil {
			return err
		}
		var names []string
		for _, entry := range manifest {
			names = append(names, entry.Path)
		}
		c.emit(wpEvent{Ev: "manifest", Tag: strings.Join(names, ",")})
	default:
		return fmt.Errorf("unknown command %q", cmd.Cmd)
	}
	return nil
}

// plan registers one branch the way the fixture does: the request of the
// source seat, the exact approval of the plan and the new copy identifier
// the parent named.
func (c *wpChildState) plan(ctx context.Context, op OperationID, newCopy string) (BranchIntent, error) {
	req := BranchRequest{
		Operation: op, Seat: c.seat, Obligation: c.brief.Obligation, Owner: c.brief.Owner,
		Copy:   CopyState{CopyID: c.brief.Copy, RegistrationID: c.workspace.Registration().RegistrationID, Generation: 1},
		Thread: c.brief.Thread, Base: c.brief.Base, TargetV: c.brief.Target, NewThread: c.brief.NewThread,
		NewCopyID: newCopy, FrontEnd: "ui",
		Rules:  Scope{MaxFileBytes: 1 << 20, MaxFiles: 256, MaxDepth: 8, MaxTotalBytes: 1 << 24},
		SaveOp: "op:save",
	}
	req.Approve = func(plan BranchPlan) (Consent, error) {
		digest, err := switchSelectionDigest(plan.Selection)
		if err != nil {
			return Consent{}, err
		}
		return Consent{
			Principal: "ui", DecisionID: "decision-" + string(op), ActorT: c.brief.Thread,
			SourceR: c.workspace.Registration(), SourceC: req.Copy, SourceV: plan.SourceV, SourceTree: plan.SourceTree,
			TargetV: plan.TargetV, SelectionDigest: digest, ScopeHash: plan.ScopeHash, SealDigest: plan.Seal.Digest,
		}, nil
	}
	return c.seat.PlanBranch(ctx, req)
}

// advanceGeneration moves the source to another line and another
// generation under the source lock, recorded the way a finished switch
// records its binding.
func (c *wpChildState) advanceGeneration(ctx context.Context, op string) error {
	other, err := c.workspace.store.CommitNode(ctx, op+"-other", NodeRequest{NewLine: "other-" + op, Parent: c.brief.Base.NodeID})
	if err != nil {
		return err
	}
	registration := c.workspace.Registration()
	_, executed, err := c.workspace.store.AppendOperation(ctx, op+"-bind", &BindAsk{
		Project: c.brief.Project,
		Effect: BindEffect{Reason: "switch", CopyID: c.brief.Copy, OldR: &registration, NewR: registration, NewGeneration: 2,
			OldV: &c.brief.Base, NewV: VersionRef{LineID: other.Line, NodeID: other.ID}, Thread: c.brief.Thread,
			ExpectedAfter: Expectation{CopyID: c.brief.Copy, ExpectedLine: other.Line, ExpectedGeneration: 2, AnchorNode: other.ID}},
	}, &BindOut{AtUTCns: 80, Generation: 2})
	if err != nil {
		return err
	}
	if !executed {
		return fmt.Errorf("the binding %q was not executed", op+"-bind")
	}
	return nil
}

// advanceHead moves the head of the source line at the same generation:
// the host seated the copy again and saved a round.
func (c *wpChildState) advanceHead(ctx context.Context, op string) error {
	seat, err := c.workspace.Acquire(ctx, AdmissionRequest{CopyID: c.brief.Copy, Mode: "write"})
	if err != nil {
		return err
	}
	defer func() { _ = seat.Release(ctx) }()
	if err := os.WriteFile(filepath.Join(c.brief.Root, "a.txt"), []byte("three"), 0o644); err != nil {
		return err
	}
	saved, err := c.workspace.store.CommitNode(ctx, op+"-later", NodeRequest{
		Line: c.brief.Base.LineID, Parent: c.brief.Base.NodeID, Changes: []Change{blobChange("a.txt", "three", 0o644)},
	})
	if err != nil {
		return err
	}
	state := CopyState{CopyID: c.brief.Copy, RegistrationID: c.workspace.Registration().RegistrationID, Generation: 1}
	var start RecordRef
	err = c.workspace.store.withReadIndex(ctx, func(idx *index) error {
		info, ok := idx.ext.records[recordKey("op:switch-duty", "boundary_open")]
		if !ok {
			return errors.New("the fixture holds no boundary_open record of the switch duty")
		}
		start = RecordRef{Seq: info.Seq, Op: "op:switch-duty", Step: "boundary_open"}
		return nil
	})
	if err != nil {
		return err
	}
	if err := c.append(ctx, op+"-run", &RunEstablishedAsk{
		Project: c.brief.Project, Obligation: c.brief.Obligation, StartRef: start, Witness: "directRequest", KernelRunID: "run-1",
	}, &RunEstablishedOut{AtUTCns: 40}); err != nil {
		return err
	}
	if err := c.append(ctx, op+"-exit", &RunExitAsk{
		Project: c.brief.Project, Obligation: c.brief.Obligation, Owner: c.brief.Owner, LastC: state, ExitToken: "exit", ExitClass: "done",
	}, &RunExitOut{AtUTCns: 43}); err != nil {
		return err
	}
	_, err = c.workspace.Savepoint(ctx, Savepoint{
		Operation: OperationID(op + "-finish"), Obligation: c.brief.Obligation, Owner: c.brief.Owner, LastC: state,
		SaveOp: "op:save", Node: saved.ID, Line: c.brief.Base.LineID, Generation: 1,
		Binding: &BindEffect{Reason: "save", CopyID: c.brief.Copy, NewR: c.workspace.Registration(),
			NewGeneration: 1, NewV: VersionRef{LineID: c.brief.Base.LineID, NodeID: saved.ID}},
	})
	return err
}

func (c *wpChildState) append(ctx context.Context, op string, ask RecordAsk, out RecordOut) error {
	_, executed, err := c.workspace.store.AppendOperation(ctx, op, ask, out)
	if err != nil {
		return err
	}
	if !executed {
		return fmt.Errorf("the operation %q was not executed", op)
	}
	return nil
}

func (b wpBrief) config(options []Option) WorkspaceConfig {
	return WorkspaceConfig{
		RepositoryPath: b.Repo, RootRegistryPath: b.Registry, WorkspacePath: b.Root,
		Project: b.Project, StoreNamespace: b.Namespace, ThreadID: b.Thread.ThreadID, Options: options,
	}
}

func (b wpBrief) capacityPlan(pid int) CapacityPlan {
	arena := func(name string, protect bool) CapacityArena {
		dir := filepath.Join(b.CapRoot, fmt.Sprintf("%s-%d", name, pid))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			panic(err)
		}
		return CapacityArena{FsID: "fs-" + name, Root: dir, ArenaID: name, Enforce: true, Protect: protect, Capacity: 1 << 20, MaxInodes: 256}
	}
	return CapacityPlan{Workspace: arena("workspace", false), Recovery: arena("recovery", true)}
}

func wpLimits() CaptureLimits {
	return CaptureLimits{MaxPaths: 64, MaxWrites: 64, MaxFileBytes: 1 << 20,
		MaxStageBytes: 1 << 20, MaxPublishedBytes: 1 << 20, MaxRecoveryBytes: 1 << 20}
}

// wpNoSyncFS drops every sync of the storage core: the bytes reach the
// operating system and nothing is made durable, which is what a writer
// leaves behind whose syncs never complete.
type wpNoSyncFS struct{ fsys }

func (f wpNoSyncFS) OpenFile(name string, flag int, perm os.FileMode) (file, error) {
	handle, err := f.fsys.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return wpNoSyncFile{handle}, nil
}

func (f wpNoSyncFS) OpenDir(name string) (file, error) {
	handle, err := f.fsys.OpenDir(name)
	if err != nil {
		return nil, err
	}
	return wpNoSyncFile{handle}, nil
}

type wpNoSyncFile struct{ file }

func (wpNoSyncFile) Sync() error { return nil }

// wpRecordFS is the real filesystem with a record of every sync, by
// path, in order.
type wpRecordFS struct {
	fsys
	mu     sync.Mutex
	synced []string
}

func (f *wpRecordFS) record(name string) {
	f.mu.Lock()
	f.synced = append(f.synced, name)
	f.mu.Unlock()
}

func (f *wpRecordFS) syncs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.synced)
}

func (f *wpRecordFS) OpenFile(name string, flag int, perm os.FileMode) (file, error) {
	handle, err := f.fsys.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return wpRecordFile{handle, name, f}, nil
}

func (f *wpRecordFS) OpenDir(name string) (file, error) {
	handle, err := f.fsys.OpenDir(name)
	if err != nil {
		return nil, err
	}
	return wpRecordFile{handle, name, f}, nil
}

type wpRecordFile struct {
	file
	name string
	fs   *wpRecordFS
}

func (h wpRecordFile) Sync() error {
	h.fs.record(h.name)
	return h.file.Sync()
}

// wpProc is a child of a two-process test.
type wpProc struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	lines chan string

	events []wpEvent
}

func startWPChild(t *testing.T, brief wpBrief) *wpProc {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("locate the test binary: %v", err)
	}
	encoded, err := json.Marshal(brief)
	if err != nil {
		t.Fatalf("encode the brief: %v", err)
	}
	cmd := exec.Command(self, "-test.run=^TestWorkspaceProcessChild$")
	cmd.Env = append(os.Environ(), wpScenarioEnv+"=workspace", wpBriefEnv+"="+string(encoded))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the child: %v", err)
	}
	p := &wpProc{cmd: cmd, stdin: stdin, lines: make(chan string, 256)}
	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 1<<20), 1<<20)
		for scanner.Scan() {
			p.lines <- scanner.Text()
		}
		close(p.lines)
	}()
	t.Cleanup(p.stop)
	return p
}

func (p *wpProc) pid() string { return fmt.Sprint(p.cmd.Process.Pid) }

func (p *wpProc) do(t *testing.T, cmd wpCmd) {
	t.Helper()
	encoded, err := json.Marshal(cmd)
	if err != nil {
		t.Fatalf("encode the command: %v", err)
	}
	if _, err := p.stdin.Write(append(encoded, '\n')); err != nil {
		t.Fatalf("write the command %s: %v", cmd.Cmd, err)
	}
}

// until returns the next event the predicate accepts. Every event read on
// the way is kept, in order, so a later assertion reads the whole trace of
// the child.
func (p *wpProc) until(t *testing.T, accept func(wpEvent) bool) wpEvent {
	t.Helper()
	deadline := time.After(childDeadline)
	for {
		select {
		case line, ok := <-p.lines:
			if !ok {
				t.Fatalf("the child exited before the expected event; its trace so far:%s", wpTrace(p.events))
			}
			if !strings.HasPrefix(line, "{") {
				continue
			}
			var event wpEvent
			if err := json.Unmarshal([]byte(line), &event); err != nil {
				t.Fatalf("the child printed %q: %v", line, err)
			}
			p.events = append(p.events, event)
			if event.Ev == "error" && !accept(event) {
				t.Fatalf("the child failed: %s", event.Err)
			}
			if accept(event) {
				return event
			}
		case <-deadline:
			t.Fatalf("no accepted event within %s; the trace so far:%s", childDeadline, wpTrace(p.events))
		}
	}
}

func (p *wpProc) expect(t *testing.T, name string) wpEvent {
	t.Helper()
	return p.until(t, func(event wpEvent) bool { return event.Ev == name })
}

// stop ends the child: a quit, a bounded wait and a kill only when the
// child did not leave.
func (p *wpProc) stop() {
	_, _ = io.WriteString(p.stdin, "{\"cmd\":\"quit\"}\n")
	_ = p.stdin.Close()
	waited := make(chan struct{})
	go func() {
		_ = p.cmd.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-time.After(childDeadline):
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		<-waited
	}
}

// wpTrace renders the events of a child for a failure message.
func wpTrace(events []wpEvent) string {
	var out strings.Builder
	for _, event := range events {
		fmt.Fprintf(&out, "\n  %s", wpDescribe(event))
		if event.Err != "" {
			fmt.Fprintf(&out, " (%s)", event.Err)
		}
	}
	return out.String()
}

// wpDescribe names an event the way the assertions do: a lock event by
// its phase and its lock, every other event by its name.
func wpDescribe(event wpEvent) string {
	if event.Ev == "lock" {
		return "lock " + event.Lock
	}
	return event.Ev
}

// wpAssertOrder fails when the wants do not appear in the trace in this
// order, each after the one before.
func wpAssertOrder(t *testing.T, events []wpEvent, wants ...string) {
	t.Helper()
	position := 0
	for _, want := range wants {
		found := -1
		for i := position; i < len(events); i++ {
			if wpDescribe(events[i]) == want {
				found = i
				break
			}
		}
		if found < 0 {
			t.Fatalf("the trace lacks %q after position %d:%s", want, position, wpTrace(events))
		}
		position = found + 1
	}
}

// wpAssertAbsent fails when the trace holds an event of the given text.
func wpAssertAbsent(t *testing.T, events []wpEvent, unwanted string) {
	t.Helper()
	for _, event := range events {
		if wpDescribe(event) == unwanted {
			t.Fatalf("the trace holds %q, which nothing here may do:%s", unwanted, wpTrace(events))
		}
	}
}

func wpIndexOf(events []wpEvent, name string) int {
	for i, event := range events {
		if event.Ev == name {
			return i
		}
	}
	return -1
}

// wpBriefOf writes the brief of a branch fixture for its children.
func wpBriefOf(t *testing.T, f *branchFixture) wpBrief {
	t.Helper()
	return wpBrief{
		Repo: f.repo, Registry: f.registryPath, Root: f.root, Project: operationProject, Namespace: "ns", Copy: "copy-1",
		Obligation: f.obligation, Owner: f.owner, Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
		NewThread: f.newThread, Base: f.base, Target: f.target, CapRoot: t.TempDir(),
	}
}

// wpCountRecords counts the records of one step the log holds.
func wpCountRecords(t *testing.T, s *Store, step string) int {
	t.Helper()
	count := 0
	requireOK(t, s.withReadIndex(t.Context(), func(idx *index) error {
		for key := range idx.ext.records {
			if strings.HasSuffix(key, "\x00"+step) {
				count++
			}
		}
		return nil
	}))
	return count
}

func wpOpenFresh(t *testing.T, repo string) *Store {
	t.Helper()
	s, err := Open(t.Context(), repo)
	if err != nil {
		t.Fatalf("open the repository: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// TestTwoProcessLockOrderSourceIntent runs the lock order of the two
// phases of a branch across two live processes.
//
// P1 holds the source (the seat of copy-1). P2 takes the registry lock,
// proves by one nonblocking attempt that the source would block it and
// then waits for the source without the project lock. P1 registers its
// intent under the project lock while P2 waits, hands the branch over and
// releases the source without ever asking for the registry. P2 wins the
// source next. Then P2 either moves the source to another generation
// (variant generation) or moves the head of the source line at the same
// generation (variant head), and P1, holding nothing, takes the locks of
// the second phase in order: the registry, the two copies in ascending
// identifier order and the project. The generation change makes P1 create
// nothing; the head change makes P1 create exactly once from the old
// pinned node, and a retry after the completion returns the same
// destination.
func TestTwoProcessLockOrderSourceIntent(t *testing.T) {
	if !platformSupported() {
		t.Skip("repository locking unavailable")
	}
	for _, variant := range []string{"generation", "head"} {
		for _, newCopy := range []string{"copy-0", "copy-2"} {
			t.Run(variant+"/new="+newCopy, func(t *testing.T) { wpLockOrderScenario(t, variant, newCopy) })
		}
	}
}

func wpLockOrderScenario(t *testing.T, variant, newCopy string) {
	t.Helper()
	f := newBranchFixture(t)
	// The children take the source seat; the fixture's own seat gives it up.
	requireOK(t, f.seat.Release(t.Context()))
	brief := wpBriefOf(t, f)
	op := OperationID("op:order")

	p2 := startWPChild(t, brief)
	p2.do(t, wpCmd{Cmd: "open"})
	p2.expect(t, "opened")
	p1 := startWPChild(t, brief)
	p1.do(t, wpCmd{Cmd: "open"})
	p1.expect(t, "opened")

	// P1 holds the source.
	p1.do(t, wpCmd{Cmd: "seat"})
	p1.expect(t, "seated")
	// P2 obtains the registration and observes that the source would block.
	p2.do(t, wpCmd{Cmd: "registry"})
	p2.expect(t, "registry-held")
	p2.do(t, wpCmd{Cmd: "probe-source"})
	p2.expect(t, "source-busy")
	// P2 waits for the source, holding the registry and nothing else.
	p2.do(t, wpCmd{Cmd: "wait-source"})
	p2.until(t, func(event wpEvent) bool { return wpDescribe(event) == "lock take copy:copy-1" })

	// P1 syncs its intent under the project lock while P2 waits.
	p1.do(t, wpCmd{Cmd: "plan", Op: string(op), NewCopy: newCopy})
	planned := p1.expect(t, "planned")
	wpAssertOrder(t, p1.events, "opened", "lock take copy:copy-1", "lock held copy:copy-1", "seated",
		"lock take project", "lock held project", "lock release project", "planned")
	if _, err := os.Lstat(filepath.Dir(planned.Dest)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the first phase created the parent of the destination: %v", err)
	}
	// P2 is still waiting: it has not won the source.
	wpAssertAbsent(t, p2.events, "source-won")

	// P1 completes the source and releases it without the registry: from its
	// open on, P1 never asks for the registry lock.
	p1.do(t, wpCmd{Cmd: "handoff", Op: string(op)})
	p1.expect(t, "handed-off")
	wpAssertOrder(t, p1.events, "planned", "lock take project", "lock release project", "lock release copy:copy-1", "handed-off")
	wpAssertAbsent(t, p1.events[wpIndexOf(p1.events, "opened")+1:], "lock take registry")

	// P2 wins the source next, and from its open on it held no project lock
	// while it waited.
	p2.expect(t, "source-won")
	wpAssertOrder(t, p2.events, "registry-held", "lock take copy:copy-1", "lock held copy:copy-1", "source-won")
	wpAssertAbsent(t, p2.events[wpIndexOf(p2.events, "opened")+1:wpIndexOf(p2.events, "source-won")], "lock take project")

	// P2 moves the source under the lock it won.
	switch variant {
	case "generation":
		// The store's own calls take the project lock under the locks P2 won.
		p2.do(t, wpCmd{Cmd: "advance-generation", Op: string(op)})
		p2.expect(t, "advanced")
		p2.do(t, wpCmd{Cmd: "drop-source"})
		p2.expect(t, "source-dropped")
		wpAssertOrder(t, p2.events, "source-won", "advanced", "lock release copy:copy-1", "source-dropped")
	case "head":
		p2.do(t, wpCmd{Cmd: "drop-source"})
		p2.expect(t, "source-dropped")
		p2.do(t, wpCmd{Cmd: "advance-head", Op: string(op)})
		p2.expect(t, "advanced")
		wpAssertOrder(t, p2.events, "source-dropped", "lock take copy:copy-1", "lock held copy:copy-1", "lock take project", "advanced")
	}
	p2.do(t, wpCmd{Cmd: "drop-registry"})
	p2.expect(t, "registry-dropped")

	// P1 reacquires in order and runs the second phase.
	p1.do(t, wpCmd{Cmd: "materialize", Op: string(op)})
	outcome := p1.expect(t, "materialized")
	order := []string{"lock take registry", "lock held registry"}
	if newCopy < "copy-1" {
		order = append(order, "lock take copy:"+newCopy, "lock take copy:copy-1")
	} else {
		order = append(order, "lock take copy:copy-1", "lock take copy:"+newCopy)
	}
	wpAssertOrder(t, p1.events, append(order, "lock take project", "materialized")...)

	// The parent reads the ledger through a handle of its own.
	s := wpOpenFresh(t, brief.Repo)
	switch variant {
	case "generation":
		if outcome.Err == "" || !outcome.GenerationMoved {
			t.Fatalf("the second phase answered %q, want the refusal of the moved generation", outcome.Err)
		}
		if _, err := os.Lstat(planned.Dest); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the refused second phase left a destination: %v", err)
		}
		if n := wpCountRecords(t, s, "dir_prepare"); n != 0 {
			t.Fatalf("the refused second phase wrote %d dir_prepare records", n)
		}
	case "head":
		if outcome.Err != "" || !outcome.Completed {
			t.Fatalf("the second phase answered %q, want the publication", outcome.Err)
		}
		if data, err := os.ReadFile(filepath.Join(outcome.Dest, "a.txt")); err != nil || string(data) != "one" {
			t.Fatalf("the destination holds %q, %v: the pinned target changed", data, err)
		}
		if n := wpCountRecords(t, s, "dir_prepare"); n != 1 {
			t.Fatalf("the second phase wrote %d dir_prepare records, want exactly one", n)
		}
		if n := wpCountRecords(t, s, "dir_complete"); n != 1 {
			t.Fatalf("the second phase wrote %d dir_complete records, want exactly one", n)
		}
		requireOK(t, s.withReadIndex(t.Context(), func(idx *index) error {
			node := idx.nodes[NodeID(outcome.Node)]
			if node == nil || node.Parent != brief.Target.NodeID || node.Line != LineID(outcome.Line) {
				return fmt.Errorf("the published node %v is not a child of the pinned target on a new line", outcome.Node)
			}
			if node.root.String() != nodeTreeHash(t, s, brief.Target.NodeID) {
				return errors.New("the published node carries another tree than the pinned target")
			}
			if idx.ext.copies["copy-1"].Node == 0 || idx.ext.copies["copy-1"].Generation != 1 {
				return errors.New("the materialization moved the source binding")
			}
			return nil
		}))
		// The retry after the completion returns the same destination and
		// creates nothing more.
		p1.do(t, wpCmd{Cmd: "materialize", Op: string(op)})
		retry := p1.expect(t, "materialized")
		if retry.Err != "" || retry.Dest != outcome.Dest || retry.Node != outcome.Node {
			t.Fatalf("the retry answered %+v, want the published outcome %+v", retry, outcome)
		}
		requireOK(t, s.Close())
		s = wpOpenFresh(t, brief.Repo)
		if n := wpCountRecords(t, s, "dir_prepare"); n != 1 {
			t.Fatalf("the retry wrote %d dir_prepare records in all, want one", n)
		}
	}
	assertInvariants(t, s)
	assertUsageMatchesTraversal(t, s)
}

// TestTwoProcessSameCopyExclusion seats the copy in one process and asks
// for the same copy from another: the second process gets no seat while
// the first one lives, and it seats the copy once the holder is killed.
func TestTwoProcessSameCopyExclusion(t *testing.T) {
	if !platformSupported() {
		t.Skip("repository locking unavailable")
	}
	f := newBranchFixture(t)
	requireOK(t, f.seat.Release(t.Context()))
	brief := wpBriefOf(t, f)
	holder := startWPChild(t, brief)
	holder.do(t, wpCmd{Cmd: "open"})
	holder.expect(t, "opened")
	other := startWPChild(t, brief)
	other.do(t, wpCmd{Cmd: "open"})
	other.expect(t, "opened")

	holder.do(t, wpCmd{Cmd: "seat"})
	holder.expect(t, "seated")
	// The second process asks with a bounded context: the wait for the
	// held copy runs out; a seat inside the bound is the failure pinned.
	other.do(t, wpCmd{Cmd: "seat-bounded", TimeoutMS: 1500})
	refused := other.until(t, func(event wpEvent) bool { return event.Ev == "seat-refused" || event.Ev == "seated" })
	if refused.Ev != "seat-refused" {
		t.Fatalf("the second process seated the copy the first one holds: %+v", refused)
	}
	if !strings.Contains(refused.Err, "context deadline exceeded") {
		t.Fatalf("the second process answered %q, want the wait for the held copy to run out", refused.Err)
	}
	// The parent's own handle is a third claim on the same copy.
	bounded, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	if _, err := f.workspace.Acquire(bounded, AdmissionRequest{CopyID: "copy-1", Mode: "write"}); err == nil {
		t.Fatal("the parent seated a copy another process holds")
	}

	// The holder dies with the seat: the next claim takes the copy over.
	if err := holder.cmd.Process.Kill(); err != nil {
		t.Fatalf("kill the holder: %v", err)
	}
	if err := holder.cmd.Wait(); err == nil {
		t.Fatal("the killed holder exited cleanly")
	}
	other.do(t, wpCmd{Cmd: "seat"})
	other.expect(t, "seated")
	wpAssertOrder(t, other.events, "seat-refused", "lock take copy:copy-1", "lock held copy:copy-1", "seated")
}

// TestTwoProcessSameLineHeadRace lets two processes advance one line from
// the same parent at the same signal: exactly one of them wins the head.
func TestTwoProcessSameLineHeadRace(t *testing.T) {
	if !platformSupported() {
		t.Skip("repository locking unavailable")
	}
	repo, _ := processRepo(t)
	probe, err := Open(t.Context(), repo)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	lines, err := probe.Lines(t.Context())
	if err != nil || len(lines) != 1 {
		t.Fatalf("lines: %v %v", lines, err)
	}
	main := lines[0]
	requireOK(t, probe.Close())
	brief := wpBrief{Repo: repo}

	first := startWPChild(t, brief)
	first.do(t, wpCmd{Cmd: "open-store"})
	first.expect(t, "opened")
	second := startWPChild(t, brief)
	second.do(t, wpCmd{Cmd: "open-store"})
	second.expect(t, "opened")
	children := []*wpProc{first, second}
	for _, child := range children {
		child.do(t, wpCmd{Cmd: "commit", Op: "op:race-" + child.pid(), Line: uint64(main.ID), Parent: uint64(main.Head),
			File: "race-" + child.pid() + ".txt", Content: child.pid()})
	}
	results := []wpEvent{first.expect(t, "committed"), second.expect(t, "committed")}
	var winner, loser wpEvent
	switch {
	case results[0].Err == "" && results[1].LineAdvanced:
		winner, loser = results[0], results[1]
	case results[1].Err == "" && results[0].LineAdvanced:
		winner, loser = results[1], results[0]
	default:
		t.Fatalf("the two commits answered %q and %q; want one winner and one refused advanced head", results[0].Err, results[1].Err)
	}
	s := wpOpenFresh(t, repo)
	assertInvariants(t, s)
	assertUsageMatchesTraversal(t, s)
	manifest, err := s.Manifest(t.Context(), NodeID(winner.Node))
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	var winnerFile, loserFile bool
	for _, entry := range manifest {
		winnerFile = winnerFile || entry.Path == "race-"+winner.Tag+".txt"
		loserFile = loserFile || entry.Path == "race-"+loser.Tag+".txt"
	}
	if !winnerFile || loserFile {
		t.Fatalf("the head holds the winner's file %v and the loser's file %v", winnerFile, loserFile)
	}
	requireOK(t, s.withReadIndex(t.Context(), func(idx *index) error {
		if idx.lines[main.ID].Head != NodeID(winner.Node) {
			return fmt.Errorf("the head of the line is %v, want the winner's node %v", idx.lines[main.ID].Head, winner.Node)
		}
		return nil
	}))
}

// TestDirectoryPhaseTwoCompetingWorkers runs the second phase of one
// handed-over branch from two processes at the same signal: the
// destination, the preparation and the completion come into being exactly
// once, and the worker that arrives second answers with the publication of
// the first or with a refusal, never with a second directory.
func TestDirectoryPhaseTwoCompetingWorkers(t *testing.T) {
	if !platformSupported() {
		t.Skip("repository locking unavailable")
	}
	f := newBranchFixture(t)
	op := OperationID("op:compete")
	intent := f.plan(t, op)
	f.handoff(t, intent)
	brief := wpBriefOf(t, f)
	requireOK(t, f.workspace.Close())

	workers := []*wpProc{startWPChild(t, brief), startWPChild(t, brief)}
	for _, worker := range workers {
		worker.do(t, wpCmd{Cmd: "open"})
		worker.expect(t, "opened")
	}
	// Both workers enter the second phase on the same signal.
	for _, worker := range workers {
		worker.do(t, wpCmd{Cmd: "materialize", Op: string(op)})
	}
	outcomes := []wpEvent{workers[0].expect(t, "materialized"), workers[1].expect(t, "materialized")}
	published := 0
	for _, outcome := range outcomes {
		if outcome.Err == "" {
			published++
		} else if !outcome.LockOrder && !outcome.GenerationMoved && !strings.Contains(outcome.Err, ErrPendingWork.Error()) {
			t.Fatalf("a worker answered %q", outcome.Err)
		}
	}
	if published == 0 {
		t.Fatalf("no worker published the branch: %+v", outcomes)
	}
	dest := outcomes[0].Dest
	if dest == "" {
		dest = outcomes[1].Dest
	}
	if published == 2 && (outcomes[0].Dest != outcomes[1].Dest || outcomes[0].Node != outcomes[1].Node) {
		t.Fatalf("the two workers published different outcomes: %+v", outcomes)
	}
	if _, err := os.Stat(filepath.Join(dest, "a.txt")); err != nil {
		t.Fatalf("the published destination holds no tree: %v", err)
	}
	entries, err := os.ReadDir(filepath.Dir(dest))
	if err != nil {
		t.Fatalf("read the parent of the destination: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("the second phase created %d destinations, want one", len(entries))
	}
	s := wpOpenFresh(t, brief.Repo)
	if n := wpCountRecords(t, s, "dir_prepare"); n != 1 {
		t.Fatalf("the two workers wrote %d dir_prepare records, want one", n)
	}
	if n := wpCountRecords(t, s, "dir_complete"); n != 1 {
		t.Fatalf("the two workers wrote %d dir_complete records, want one", n)
	}
	requireOK(t, s.withReadIndex(t.Context(), func(idx *index) error {
		if len(idx.ext.copies) != 2 {
			return fmt.Errorf("the ledger holds %d copies, want the source and the new one", len(idx.ext.copies))
		}
		return nil
	}))
	// The registry file names the destination root and its copy once: the
	// registry lock of the second phase serialized the two registrations of
	// the workers.
	registry, err := OpenRootRegistry(brief.Registry)
	if err != nil {
		t.Fatalf("open the registry: %v", err)
	}
	file, err := registry.read()
	if err != nil {
		t.Fatalf("read the registry: %v", err)
	}
	roots, copies := 0, 0
	for _, registered := range file.Roots {
		if registered.Registration.CanonicalPath != dest {
			continue
		}
		roots++
		for _, copy := range registered.CopyIDs {
			if copy == intent.Plan.NewCopyID {
				copies++
			}
		}
	}
	if roots != 1 || copies != 1 {
		t.Fatalf("the registry names the destination root %d times and its copy %d times; want once each", roots, copies)
	}
	assertInvariants(t, s)
}

// TestTwoLiveProcessesUnsyncedTailNoAdmissionSweepOrAck keeps one process
// alive after it wrote a complete but unsynced tail, and opens the
// repository in another: the new handle syncs the foreign tail through the
// takeover before it admits a commit, sweeps or appends a record, and it
// reads the tail the other process wrote.
func TestTwoLiveProcessesUnsyncedTailNoAdmissionSweepOrAck(t *testing.T) {
	if !platformSupported() {
		t.Skip("repository locking unavailable")
	}
	repo, _ := processRepo(t)
	probe, err := Open(t.Context(), repo)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	lines, err := probe.Lines(t.Context())
	if err != nil || len(lines) != 1 {
		t.Fatalf("lines: %v %v", lines, err)
	}
	main := lines[0]
	requireOK(t, probe.Close())
	writer := startWPChild(t, wpBrief{Repo: repo})
	writer.do(t, wpCmd{Cmd: "open-store-nosync"})
	writer.expect(t, "opened")
	writer.do(t, wpCmd{Cmd: "commit", Op: "op:tail", NewLine: "tail-line", Parent: uint64(main.Head), File: "tail.txt", Content: "unsynced"})
	committed := writer.expect(t, "committed")
	if committed.Err != "" {
		t.Fatalf("the writer did not commit: %s", committed.Err)
	}

	// The writer is alive. The reader opens with a record of every sync.
	record := &wpRecordFS{fsys: osFS{}}
	s, err := Open(t.Context(), repo, withFS(record))
	if err != nil {
		t.Fatalf("open beside the live writer: %v", err)
	}
	defer func() { _ = s.Close() }()
	logPath := filepath.Join(repo, logName)
	if !slices.Contains(record.syncs(), logPath) {
		t.Fatalf("the open synced %v and not the log: the foreign tail was admitted without the takeover sync", record.syncs())
	}
	folded, err := s.Lines(t.Context())
	if err != nil {
		t.Fatalf("lines: %v", err)
	}
	if !slices.ContainsFunc(folded, func(line LineInfo) bool { return line.Name == "tail-line" }) {
		t.Fatalf("the reader folded %v: the complete tail of the live writer is missing", folded)
	}
	// Admission, sweep and one record follow the takeover sync.
	before := len(record.syncs())
	if _, err := s.CommitNode(t.Context(), "op:after", NodeRequest{Line: main.ID, Parent: main.Head, Changes: []Change{blobChange("after.txt", "after", 0o644)}}); err != nil {
		t.Fatalf("commit after the takeover: %v", err)
	}
	if _, err := s.Sweep(t.Context()); err != nil {
		t.Fatalf("sweep after the takeover: %v", err)
	}
	if err := s.RenameLine(t.Context(), "op:rename", LineID(committed.Line), "tail-renamed"); err != nil {
		t.Fatalf("append a record after the takeover: %v", err)
	}
	if len(record.syncs()) == before {
		t.Fatal("the admission, the sweep and the record synced nothing")
	}
	writer.do(t, wpCmd{Cmd: "quit"})
	writer.expect(t, "bye")
	after := wpOpenFresh(t, repo)
	assertInvariants(t, after)
	assertUsageMatchesTraversal(t, after)
}

// TestTwoProcessCopiedMarkerRefused replaces a registered root by a copy
// of itself under the same path while another process holds it: the marker
// travels with the bytes and the physical identity does not, so the copy
// is never opened as the registered root.
func TestTwoProcessCopiedMarkerRefused(t *testing.T) {
	if !platformSupported() {
		t.Skip("repository locking unavailable")
	}
	f := newBranchFixture(t)
	requireOK(t, f.seat.Release(t.Context()))
	brief := wpBriefOf(t, f)
	child := startWPChild(t, brief)
	child.do(t, wpCmd{Cmd: "open"})
	child.expect(t, "opened")

	// The root is moved aside and a copy takes its place.
	aside := brief.Root + ".aside"
	requireOK(t, os.Rename(brief.Root, aside))
	t.Cleanup(func() { _ = os.RemoveAll(aside) })
	requireOK(t, wpCopyTree(t, aside, brief.Root))

	other := startWPChild(t, brief)
	other.do(t, wpCmd{Cmd: "open"})
	event := other.until(t, func(event wpEvent) bool { return event.Ev == "error" || event.Ev == "opened" })
	if event.Ev != "error" || !event.RootChanged {
		t.Fatalf("a copied marker under the registered path opened as the registered root: %+v", event)
	}
	wpAssertOrder(t, other.events, "lock take registry", "lock held registry", "lock release registry", "error")
	wpAssertAbsent(t, other.events, "lock take copy:copy-1")
	wpAssertAbsent(t, other.events, "lock take project")
}

// wpCopyTree copies one directory tree with its markers.
func wpCopyTree(t *testing.T, from, to string) error {
	t.Helper()
	return filepath.WalkDir(from, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		target := filepath.Join(to, relative)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode().Perm())
	})
}

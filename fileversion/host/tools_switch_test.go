package host

// The tests of the model-facing switch tool and of the interface
// operations of the session.
//
// The fixture is the real surface: a registered copy bound to the head of
// a line, an older node below it as the target, a bound thread and a real
// session store. The model path drives the switch through the kernel's
// approval callback and the serial Pre of the run; the interface path
// drives it through the explicit operations of the session. Both must
// land the same records, and the interface path must stay out while a
// run owns the session.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/tool"
)

// controlFixture is a session over a copy bound to the head of a line,
// with an older node below the head as the target of a switch.
type controlFixture struct {
	*sessionFixture
	session *Session
	owned   *OwnedStore

	// head is the committed version the copy shows and target the node
	// below it.
	head, target fileversion.NodeID
	line         fileversion.LineID

	// previews receives the previews of the approvals of the model path.
	previews []Preview
	mu       sync.Mutex
}

// newControlFixture builds the fixture with the provider, the
// registrations and the approval callback the caller names.
func newControlFixture(t *testing.T, provider llm.Provider, registrations []Registration,
	approval func(tool.ToolInfo, json.RawMessage) bool) *controlFixture {
	t.Helper()
	f := newSessionFixture(t)
	owned := f.ownStore(t, f.store)
	config := f.config(owned)
	config.Provider = provider
	config.Registrations = registrations
	config.Approval = approval
	fixture := &controlFixture{sessionFixture: f, owned: owned}
	config.Preview = func(p Preview) {
		fixture.mu.Lock()
		fixture.previews = append(fixture.previews, p)
		fixture.mu.Unlock()
	}
	session, err := Open(t.Context(), config)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = session.Close(t.Context()) })
	fixture.session = session
	handle, err := fileversion.Open(t.Context(), f.repo)
	if err != nil {
		t.Fatalf("fileversion.Open: %v", err)
	}
	t.Cleanup(func() { _ = handle.Close() })
	first := qaCommitNode(t, t.Context(), handle, "ctl:node-1", fileversion.NodeRequest{
		NewLine: "main",
		Changes: []fileversion.Change{{Path: "a.txt", Src: fileversion.Source{Data: []byte("one")}}},
	})
	second := qaCommitNode(t, t.Context(), handle, "ctl:node-2", fileversion.NodeRequest{
		Line:    first.Line,
		Parent:  first.ID,
		Changes: []fileversion.Change{{Path: "a.txt", Src: fileversion.Source{Data: []byte("two")}}},
	})
	registry, err := fileversion.OpenRootRegistry(f.registry)
	if err != nil {
		t.Fatalf("fileversion.OpenRootRegistry: %v", err)
	}
	registration, ok := registry.LookupRoot(f.work)
	if !ok {
		t.Fatal("the managed directory is not registered")
	}
	qaAppend(t, t.Context(), handle, "ctl:project", &fileversion.ProjectOpenAsk{
		Project: "proj-1", MetaProjectID: "meta-1", ShortRadix: 36, ShortWidth: 6,
	}, &fileversion.ProjectOpenOut{AtUTCns: 1})
	qaAppend(t, t.Context(), handle, "ctl:copy", &fileversion.CopyRegisterAsk{
		Project: "proj-1", CopyID: "copy-1", Registration: &registration,
		ScopeHash: "scope-1", Visibility: "online",
		InitialV:      fileversion.VersionRef{LineID: second.Line, NodeID: second.ID},
		BaselineImage: fileversion.NodeImage{Kind: "existing", NodeID: second.ID},
	}, &fileversion.CopyRegisterOut{
		AtUTCns: 2, NewCopyCodes: []uint64{1}, Generation: 1, CopyCode: 1,
		Node: second.ID, Line: second.Line,
	})
	if err := registry.RegisterCopy(t.Context(), registration.RegistrationID, "copy-1"); err != nil {
		t.Fatalf("RegisterCopy: %v", err)
	}
	qaAppend(t, t.Context(), handle, "ctl:bind", &fileversion.BindAsk{
		Project: "proj-1",
		Effect: fileversion.BindEffect{
			Reason: "register", CopyID: "copy-1", NewR: registration, NewGeneration: 1,
			NewV:   fileversion.VersionRef{LineID: second.Line, NodeID: second.ID},
			Thread: fileversion.ThreadRef{StoreNamespace: "ns-1", ThreadID: "th-1"},
			ExpectedAfter: fileversion.Expectation{
				CopyID: "copy-1", ExpectedLine: second.Line,
				ExpectedGeneration: 1, AnchorNode: second.ID,
			},
		},
	}, &fileversion.BindOut{AtUTCns: 3, Generation: 1})
	writeRunFile(t, f.work, "a.txt", "two")
	fixture.head, fixture.target, fixture.line = second.ID, first.ID, second.Line
	return fixture
}

// switchProvider is the provider of the model path: the first call asks
// the switch tool, the second ends the reply.
func switchProvider(args string) *approvalProvider {
	return &approvalProvider{name: switchToolName, args: json.RawMessage(args)}
}

// copyIsAt holds that the copy of the fixture shows a node at a
// generation.
func (f *controlFixture) copyIsAt(t *testing.T, node fileversion.NodeID, generation uint64) {
	t.Helper()
	state := f.ledger(t)
	for _, copy := range state.Copies {
		if copy.CopyID == "copy-1" {
			if copy.Node != node || copy.Generation != generation {
				t.Fatalf("the copy shows node %v at generation %d, want node %v at generation %d",
					copy.Node, copy.Generation, node, generation)
			}
			return
		}
	}
	t.Fatal("the copy of the fixture is not registered")
}

// lineHeadIs holds that the head of the line of the copy is a node.
func (f *controlFixture) lineHeadIs(t *testing.T, want fileversion.NodeID) {
	t.Helper()
	handle, err := fileversion.Open(t.Context(), f.repo)
	if err != nil {
		t.Fatalf("fileversion.Open: %v", err)
	}
	defer handle.Close()
	lines, err := handle.Lines(t.Context())
	if err != nil {
		t.Fatalf("Lines: %v", err)
	}
	for _, line := range lines {
		if line.ID == f.line {
			if line.Head != want {
				t.Fatalf("the head of the line is v%v, want v%v: the switch moved the line", line.Head, want)
			}
			return
		}
	}
	t.Fatal("the line of the copy is not in the repository")
}

// ledger reads the ledger of the project under the lock of the session:
// a run of the fixture may hold the version layer's project lock for its
// round-start scan, and the host never runs two of its own calls at the
// same time.
func (f *controlFixture) ledger(t *testing.T) fileversion.LedgerState {
	t.Helper()
	var state fileversion.LedgerState
	err := f.session.withProject(func() error {
		var err error
		state, err = f.session.ledger.ReadLedger(t.Context())
		return err
	})
	if err != nil {
		t.Fatalf("ReadLedger: %v", err)
	}
	return state
}

// siteIs holds the content of the one managed file.
func (f *controlFixture) siteIs(t *testing.T, want string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.work, "a.txt"))
	if err != nil {
		t.Fatalf("read the managed file: %v", err)
	}
	if string(data) != want {
		t.Fatalf("the managed file holds %q, want %q", data, want)
	}
}

// toolResults returns the text of every tool result of the history.
func toolResults(t *testing.T, history []llm.Message) []string {
	t.Helper()
	var out []string
	for _, message := range history {
		for _, block := range message.Content {
			if result, ok := block.(*llm.ToolResultBlock); ok {
				out = append(out, strings.TrimSpace(string(result.Content)))
			}
		}
	}
	return out
}

// TestSwitchToolRequiresApprovalAndExactPlan checks the declaration of
// the switch tool and the exactness of what the owner approved.
//
// The tool announces that it needs an approval, and the kernel asks the
// owner before it dispatches the call. An owner that refuses leaves the
// copy where it is. An owner that approves the plan sees the exact
// source, target and seal of the plan in the preview, and the committed
// switch shows exactly the target the preview named. A target swapped
// after the approval, in the plan the permit carries or in the consent
// the permit hands the lane, does not execute: the call is refused and
// the copy stays where it was.
func TestSwitchToolRequiresApprovalAndExactPlan(t *testing.T) {
	ctx := t.Context()

	t.Run("the tool announces the approval and the frozen set holds it", func(t *testing.T) {
		f := newControlFixture(t, switchProvider(`{"mode":"switch","node":"1"}`), nil, func(tool.ToolInfo, json.RawMessage) bool { return true })
		if !NewSwitchTool(f.session).Info().RequiresApproval {
			t.Fatal("the switch tool does not announce that it needs an approval")
		}
		registration, ok := f.session.registrationOf(switchToolName)
		if !ok {
			t.Fatal("the switch tool is not frozen in the registrations of the session")
		}
		if err := CheckApprovalDeclaration(registration); err != nil {
			t.Fatalf("CheckApprovalDeclaration: %v", err)
		}
		if got := len(f.session.registry.Registrations()); got != 5 {
			t.Fatalf("the session freezes %d tools, want the four query tools and the switch tool", got)
		}
	})

	t.Run("the owner refuses and the copy stays", func(t *testing.T) {
		f := newControlFixture(t, switchProvider(`{"mode":"switch","node":"1"}`), nil, func(tool.ToolInfo, json.RawMessage) bool { return false })
		run := f.startModelRun(t, "req-refuse")
		result, err := run.Run(ctx)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		f.copyIsAt(t, f.head, 1)
		f.siteIs(t, "two")
		results := toolResults(t, result.History)
		if len(results) != 1 {
			t.Fatalf("the history carries %d tool results, want the refusal of the kernel", len(results))
		}
	})

	t.Run("the owner approves the exact plan and the copy shows the target", func(t *testing.T) {
		f := newControlFixture(t, switchProvider(`{"mode":"switch","node":"1"}`), nil, func(tool.ToolInfo, json.RawMessage) bool { return true })
		run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "switch", HostRequestID: "req-approve"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		result, err := run.Run(ctx)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		f.mu.Lock()
		previews := f.previews
		f.mu.Unlock()
		if len(previews) != 1 {
			t.Fatalf("the owner saw %d previews, want exactly one", len(previews))
		}
		preview := previews[0]
		if preview.Tool != switchToolName || preview.Target != (fileversion.VersionRef{LineID: f.line, NodeID: f.target}) ||
			preview.Source != (fileversion.VersionRef{LineID: f.line, NodeID: f.head}) || preview.Plan == "" {
			t.Fatalf("the preview names %v, want the switch tool with the head as the source and the target", preview)
		}
		// The committed switch shows exactly the target the preview named.
		// The committed switch shows exactly the target the preview named,
		// and the finishing work of the run leaves it there: the line head
		// does not move and no end scan re-saves the switched tree.
		f.copyIsAt(t, f.target, 2)
		f.siteIs(t, "one")
		if switched, err := run.dutySwitched(t.Context()); err != nil || !switched {
			t.Fatalf("the committed model switch did not move the duty of the run: %v", err)
		}
		// The finishing work closed the duty on the switch frame: no end
		// scan re-saved the switched tree and the line head stayed.
		f.lineHeadIs(t, f.head)
		saved, err := run.WaitSaved(t.Context())
		if err != nil {
			t.Fatalf("WaitSaved: %v", err)
		}
		if saved.Saved || !strings.Contains(saved.Reason, "switched lines") {
			t.Fatalf("the savepoint of the switched run is %+v, want the switched reason", saved)
		}
		results := toolResults(t, result.History)
		if len(results) != 1 || !strings.HasPrefix(results[0], "历史操作 ") {
			t.Fatalf("the tool results are %q, want the fact line of the switch", results)
		}
	})

	t.Run("a target swapped in the permit after the approval does not execute", func(t *testing.T) {
		f := newControlFixture(t, switchProvider(`{"mode":"switch","node":"1"}`), nil, func(tool.ToolInfo, json.RawMessage) bool { return true })
		run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "switch", HostRequestID: "req-swap-plan"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		restore := switchPermitSeam
		switchPermitSeam = func(permit *switchPermit) {
			other := f.head
			permit.plan.Target = fileversion.VersionRef{LineID: f.line, NodeID: other}
		}
		t.Cleanup(func() { switchPermitSeam = restore })
		result, err := run.Run(ctx)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		f.copyIsAt(t, f.head, 1)
		f.siteIs(t, "two")
		if switched, _ := run.dutySwitched(t.Context()); switched {
			t.Fatal("a swapped target moved the duty of the run")
		}
		results := toolResults(t, result.History)
		if len(results) != 1 || !strings.Contains(results[0], "does not match the approval") {
			t.Fatalf("the tool results are %q, want the refusal of the swapped plan", results)
		}
	})

	t.Run("a target swapped in the consent after the approval does not execute", func(t *testing.T) {
		f := newControlFixture(t, switchProvider(`{"mode":"switch","node":"1"}`), nil, func(tool.ToolInfo, json.RawMessage) bool { return true })
		run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "switch", HostRequestID: "req-swap-consent"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		restore := switchPermitSeam
		switchPermitSeam = func(permit *switchPermit) {
			permit.approval.Consent.TargetV = fileversion.VersionRef{LineID: f.line, NodeID: f.head}
		}
		t.Cleanup(func() { switchPermitSeam = restore })
		result, err := run.Run(ctx)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		f.copyIsAt(t, f.head, 1)
		f.siteIs(t, "two")
		if switched, _ := run.dutySwitched(t.Context()); switched {
			t.Fatal("a swapped consent moved the duty of the run")
		}
		results := toolResults(t, result.History)
		if len(results) != 1 {
			t.Fatalf("the history carries %d tool results, want the refusal", len(results))
		}
	})

	t.Run("an invalid request is a soft result and asks nobody", func(t *testing.T) {
		asked := 0
		f := newControlFixture(t, switchProvider(`{"mode":"teleport","node":"1"}`), nil, func(tool.ToolInfo, json.RawMessage) bool {
			asked++
			return true
		})
		run := f.startModelRun(t, "req-invalid")
		result, err := run.Run(ctx)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if asked != 0 {
			t.Fatalf("the owner was asked %d times about an invalid request", asked)
		}
		results := toolResults(t, result.History)
		if len(results) != 1 || !strings.Contains(results[0], "invalid request") {
			t.Fatalf("the tool results are %q, want the soft refusal of the invalid request", results)
		}
		f.copyIsAt(t, f.head, 1)
	})
}

// TestSwitchToolRollbackModeBindsTheGuardTuple checks the rollback mode of
// the switch tool.
//
// The rollback lane takes the direct request of the model as a separate
// guard and verifies that the write grant, the consent's model grant and
// the consent's call name the same request under the same grant. The
// Pre of the call fills all four from the one dispatch: a permit whose
// grant and call named another request than its guard would be refused
// by the lane before anything is applied.
func TestSwitchToolRollbackModeBindsTheGuardTuple(t *testing.T) {
	f := newControlFixture(t, switchProvider(`{"mode":"rollback","node":"1","path":"a.txt"}`), nil,
		func(tool.ToolInfo, json.RawMessage) bool { return true })
	var seen *switchPermit
	restore := switchPermitSeam
	switchPermitSeam = func(permit *switchPermit) { seen = permit }
	t.Cleanup(func() { switchPermitSeam = restore })
	run := f.startModelRun(t, "req-rollback")
	result, err := run.Run(t.Context())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	// The seam runs before the Pre binds the permit; the bound permit is
	// the one the tool consumed, so the result proves the tuple held.
	if seen == nil || seen.plan == nil {
		t.Fatal("the approval closure planned no rollback")
	}
	results := toolResults(t, result.History)
	if len(results) != 1 || !factLine.MatchString(strings.SplitN(results[0], "\n", 2)[0]) {
		t.Fatalf("the tool results are %q, want the fact line of the rollback", results)
	}
	f.siteIs(t, "one")
	state := f.ledger(t)
	for _, copy := range state.Copies {
		if copy.CopyID == "copy-1" {
			if copy.Generation != 2 || copy.Node == f.target {
				t.Fatalf("the copy is at v%v/g%d, want the child of the saved source at generation 2", copy.Node, copy.Generation)
			}
			f.lineHeadIs(t, copy.Node)
		}
	}
	if switched, _ := run.dutySwitched(t.Context()); !switched {
		t.Fatal("the committed rollback did not move the duty of the run")
	}
}

// TestBranchIntentReturnsAwaitingMaterialization checks the branch mode
// of the switch tool.
//
// The model registers the intent of a directory branch at the head: the
// owner approves the plan, the intent is registered and the tool answers
// that it awaits its materialization. The source copy and its binding do
// not change, and the reply did not switch lines.
func TestBranchIntentReturnsAwaitingMaterialization(t *testing.T) {
	f := newControlFixture(t, switchProvider(`{"mode":"branch","node":"2","new_line_name":"side"}`), nil,
		func(tool.ToolInfo, json.RawMessage) bool { return true })
	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "branch", HostRequestID: "req-branch"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	result, err := run.Run(t.Context())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	results := toolResults(t, result.History)
	// The answer is the literal the row names, pinned here and not read
	// back from the constant the tool uses.
	if len(results) != 1 || !strings.HasPrefix(results[0], "已登记，等待物化") {
		t.Fatalf("the tool results are %q, want the awaiting-materialization answer", results)
	}
	if !strings.Contains(results[0], "intent ") || !strings.Contains(results[0], "destination ") {
		t.Fatalf("the answer %q names neither the intent nor the destination", results[0])
	}
	f.copyIsAt(t, f.head, 1)
	f.siteIs(t, "two")
	if switched, _ := run.dutySwitched(t.Context()); switched {
		t.Fatal("a branch intent moved the duty of the run")
	}
	// The intent is in the ledger: the project holds a directory
	// operation that is not done, and no destination exists yet.
	ledger := f.ledger(t)
	var intents int
	for _, pending := range ledger.Pending {
		if pending.Kind == "dir_intent" {
			intents++
		}
	}
	if intents != 1 {
		t.Fatalf("the ledger holds %d dir_intent holders, want the registered intent", intents)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(f.work), ".branches")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the branch intent created its destination: %v", err)
	}
}

// TestSwitchToolRefusedInNestedExecution checks that a nested call of the
// switch tool is refused before the owner is asked.
//
// Only the main agent switches: a nested call inherits the operation of
// its parent and cannot take the seat and the duty of the running turn.
// The four query tools ride along into nested executions and read; the
// switch tool is the one registration the nested lane refuses.
func TestSwitchToolRefusedInNestedExecution(t *testing.T) {
	asked := 0
	// The parent is a known-target writer with a capture of its own, so
	// the nested lane finds a parent operation and reaches the switch
	// check instead of refusing for the lack of a parent capture.
	parent := &nestedCaller{}
	stopper := &hookStopper{counter: &hookCounter{}, receiptBlob: qaBlobHash([]byte("two")).String()}
	f := newControlFixture(t, &approvalProvider{name: "caller", args: json.RawMessage(`{"path":"a.txt"}`)},
		[]Registration{{ID: "reg-caller", Tool: parent, Policy: Policy{
			Access: KnownTargets, Targets: func(json.RawMessage) ([]string, error) { return []string{"a.txt"}, nil },
			MaxOutputBytes: 1024, Stopper: stopper, Writes: &fakeWriteGate{},
		}}},
		func(info tool.ToolInfo, _ json.RawMessage) bool {
			if info.Name == switchToolName {
				asked++
			}
			return true
		})
	run := f.startModelRun(t, "req-nested")
	parent.run = run
	if _, err := run.Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if parent.failure == nil {
		t.Fatal("the nested switch call ran")
	}
	if !errors.Is(parent.failure, ErrNotWired) {
		t.Fatalf("the nested switch call returned %v, want ErrNotWired", parent.failure)
	}
	if asked != 0 {
		t.Fatalf("the owner was asked %d times about a nested switch", asked)
	}
	f.copyIsAt(t, f.head, 1)
}

// nestedCaller is a tool that calls the switch tool through the nested
// lane and records the failure.
type nestedCaller struct {
	run     *Run
	failure error
}

func (c *nestedCaller) Info() tool.ToolInfo {
	return tool.ToolInfo{Name: "caller", Description: "calls the switch tool nested", RequiresApproval: true}
}

func (c *nestedCaller) Execute(ctx context.Context, _ json.RawMessage) (*tool.ToolResult, error) {
	run := c.run
	registration, ok := run.session.registrationOf(switchToolName)
	if !ok {
		return tool.NewErrorResult("the switch tool is not frozen"), nil
	}
	_, err := run.ExecuteNested(ctx, registration.ID, json.RawMessage(`{"mode":"switch","node":"1"}`))
	c.failure = err
	if err != nil {
		return tool.NewTextResult("the nested switch was refused"), nil
	}
	return tool.NewTextResult("the nested switch ran"), nil
}

// startModelRun starts a managed run of the fixture.
func (f *controlFixture) startModelRun(t *testing.T, request string) *Run {
	t.Helper()
	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: request})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	return run
}

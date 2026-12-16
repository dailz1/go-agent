package host

// The tests of the fix round of the switch tool and the model-intent
// handoff.
//
// A failure of the version layer while the approval closure plans a
// switch is a hard error of the run: the owner never declined, and a
// refusal that says so would send the model looking for a consent
// problem where the ledger failed to write. The branch consent of the
// model carries the call the Pre bound, like the switch and the rollback
// consents do. A branch intent the model registered is handed over to
// the second phase once the run's save settled, so the owner can
// materialize it; a handoff that fails surfaces with the save.

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/tool"
)

// errPersist stands for a failure of the ledger's own I/O: none of the
// soft refusals of the version layer matches it.
var errPersist = &fs.PathError{Op: "write", Path: "log", Err: errors.New("persist: input/output error")}

// swapSeam replaces a seam of the lane for the rest of the test and
// returns the restore function.
func swapSeam[T any](slot *T, replacement T) func() {
	previous := *slot
	*slot = replacement
	return func() { *slot = previous }
}

// multiProvider asks the switch tool once per entry, then ends the reply.
type multiProvider struct {
	calls []string
	name  string
	mu    struct {
		sync.Mutex
		n int
	}
}

func (p *multiProvider) Name() string { return "host_multi_test" }

func (p *multiProvider) Chat(_ context.Context, _ []llm.Message, _ []tool.ToolInfo, _ ...llm.Option) (*llm.Message, *llm.Usage, error) {
	p.mu.Lock()
	index := p.mu.n
	p.mu.n++
	p.mu.Unlock()
	if index < len(p.calls) {
		message := llm.AssistantToolCallMessage(&llm.ToolUseBlock{
			ID: "call-" + strconv.Itoa(index+1), Name: p.name, Input: json.RawMessage(p.calls[index]),
		})
		return &message, &llm.Usage{}, nil
	}
	message := llm.AssistantMessage("done")
	return &message, &llm.Usage{}, nil
}

func (p *multiProvider) ChatStream(context.Context, []llm.Message, []tool.ToolInfo, ...llm.Option) (iter.Seq2[llm.Chunk, error], error) {
	return nil, llm.ErrStreamingNotSupported
}

// TestSwitchToolPersistenceFailureIsHard checks that a failure of the
// version layer while the approval closure plans a switch, a rollback or
// a branch intent is a hard error of the run.
//
// The owner is never asked about a plan that could not be made, and the
// kernel never reports the call as rejected by the user. The same holds
// when the owner refuses and the withdrawal of the refused request fails
// on the ledger: the failure is reported, not swallowed behind the
// refusal.
func TestSwitchToolPersistenceFailureIsHard(t *testing.T) {
	ctx := t.Context()
	t.Run("switch", func(t *testing.T) {
		f := newControlFixture(t, switchProvider(`{"mode":"switch","node":"1"}`), nil, func(tool.ToolInfo, json.RawMessage) bool { return true })
		run := f.startModelRun(t, "req-persist-switch")
		restore := swapSeam(&planSwitch, func(context.Context, *fileversion.Seat, fileversion.SwitchRequest) (fileversion.SwitchPlan, error) {
			return fileversion.SwitchPlan{}, errPersist
		})
		t.Cleanup(restore)
		_, err := run.Run(ctx)
		requirePersistFailure(t, f, run, err)
	})
	t.Run("rollback", func(t *testing.T) {
		f := newControlFixture(t, switchProvider(`{"mode":"rollback","node":"1","path":"a.txt"}`), nil, func(tool.ToolInfo, json.RawMessage) bool { return true })
		run := f.startModelRun(t, "req-persist-rollback")
		restore := swapSeam(&rollbackFile, func(context.Context, *fileversion.Seat, fileversion.RollbackRequest, func(fileversion.SwitchPlan) (fileversion.RollbackApproval, error)) (fileversion.RollbackResult, error) {
			return fileversion.RollbackResult{}, errPersist
		})
		t.Cleanup(restore)
		_, err := run.Run(ctx)
		requirePersistFailure(t, f, run, err)
	})
	t.Run("branch", func(t *testing.T) {
		f := newControlFixture(t, switchProvider(`{"mode":"branch","node":"2","leaf":"persist"}`), nil, func(tool.ToolInfo, json.RawMessage) bool { return true })
		run := f.startModelRun(t, "req-persist-branch")
		restore := swapSeam(&planBranch, func(context.Context, *fileversion.Seat, fileversion.BranchRequest) (fileversion.BranchIntent, error) {
			return fileversion.BranchIntent{}, errPersist
		})
		t.Cleanup(restore)
		_, err := run.Run(ctx)
		requirePersistFailure(t, f, run, err)
	})
	t.Run("the withdrawal of a refused request fails on the ledger", func(t *testing.T) {
		f := newControlFixture(t, switchProvider(`{"mode":"switch","node":"1"}`), nil, func(tool.ToolInfo, json.RawMessage) bool { return false })
		run := f.startModelRun(t, "req-persist-withdraw")
		restore := swapSeam(&cancelBranch, func(context.Context, *fileversion.Workspace, fileversion.BranchCancel) (fileversion.RecordRef, error) {
			return fileversion.RecordRef{}, errPersist
		})
		t.Cleanup(restore)
		_, err := run.Run(ctx)
		requirePersistFailure(t, f, run, err)
	})
}

// requirePersistFailure holds that the run failed with the injected
// failure, that the kernel did not report a refusal by the user, and that
// the copy stayed where it was.
func requirePersistFailure(t *testing.T, f *controlFixture, run *Run, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "input/output error") {
		t.Fatalf("Run returned %v, want the failure of the ledger", err)
	}
	// A hard error ends the stream before a reply; when the kernel did
	// finish a reply, none of its results may blame the user.
	if run.reply != nil {
		for _, message := range run.reply.History {
			for _, block := range message.Content {
				if result, ok := block.(*llm.ToolResultBlock); ok && strings.Contains(string(result.Content), "rejected by user") {
					t.Fatalf("the kernel reported the persistence failure as a refusal by the user: %q", result.Content)
				}
			}
		}
	}
	f.copyIsAt(t, f.head, 1)
	f.siteIs(t, "two")
}

// TestSwitchToolBranchConsentCarriesTheCall checks that the branch consent
// of the model names the call the Pre bound: the call identifier and the
// dispatch ordinal, like the switch and the rollback consents.
func TestSwitchToolBranchConsentCarriesTheCall(t *testing.T) {
	f := newControlFixture(t, switchProvider(`{"mode":"branch","node":"2","leaf":"callid"}`), nil,
		func(tool.ToolInfo, json.RawMessage) bool { return true })
	var seen *switchPermit
	restore := switchPermitSeam
	switchPermitSeam = func(permit *switchPermit) { seen = permit }
	t.Cleanup(func() { switchPermitSeam = restore })
	run := f.startModelRun(t, "req-branch-call")
	result, err := run.Run(t.Context())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(toolResults(t, result.History)) != 1 {
		t.Fatalf("the history carries %d tool results, want the branch intent", len(toolResults(t, result.History)))
	}
	consent, err := seen.branchConsent(*seen.branch)
	if err != nil {
		t.Fatalf("branchConsent: %v", err)
	}
	if consent.Call == nil || consent.Call.CallID != "call-1" || consent.Call.DispatchOrdinal != 1 ||
		consent.Call.Request != consent.ModelGrant.Request || consent.ModelGrant.GrantID != consent.DecisionID {
		t.Fatalf("the branch consent carries %+v, want the bound call call-1 at ordinal 1 under the grant %s", consent.Call, consent.DecisionID)
	}
}

// TestModelBranchIntentHandsOffAfterSave checks that a branch intent the
// model registered is handed over to the second phase once the run's save
// settled.
//
// Before the fix the intent stayed in its intent stage forever: the
// materialization needs the handoff record, and nothing wrote it after
// the model's run. Now WaitSaved returns with the handoff durable, the
// session is idle and the owner materializes the new copy. Two intents
// of one reply are both handed over, and a handoff the ledger refuses
// surfaces with the save instead of leaving an intent the owner cannot
// tell from a materializable one.
func TestModelBranchIntentHandsOffAfterSave(t *testing.T) {
	ctx := t.Context()
	t.Run("one intent", func(t *testing.T) {
		f := newControlFixture(t, switchProvider(`{"mode":"branch","node":"2","leaf":"model-a"}`), nil,
			func(tool.ToolInfo, json.RawMessage) bool { return true })
		var operation fileversion.OperationID
		restore := switchPermitSeam
		switchPermitSeam = func(permit *switchPermit) { operation = permit.operation }
		t.Cleanup(func() { switchPermitSeam = restore })
		run := f.startModelRun(t, "req-branch-handoff")
		if _, err := run.Run(ctx); err != nil {
			t.Fatalf("Run: %v", err)
		}
		status, err := f.session.MaterializeBranch(ctx, operation)
		if err != nil {
			t.Fatalf("MaterializeBranch after the save: %v", err)
		}
		if !status.Done {
			t.Fatalf("the materialization returned %+v, want the completion", status)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(f.work), ".branches")); err != nil {
			t.Fatalf("the materialized branch has no destination: %v", err)
		}
		// The source copy and its binding did not change.
		f.copyIsAt(t, f.head, 1)
		f.siteIs(t, "two")
	})
	t.Run("two intents are both handed over", func(t *testing.T) {
		provider := &multiProvider{name: switchToolName, calls: []string{
			`{"mode":"branch","node":"2","leaf":"model-b"}`, `{"mode":"branch","node":"2","leaf":"model-c"}`,
		}}
		f := newControlFixture(t, provider, nil, func(tool.ToolInfo, json.RawMessage) bool { return true })
		var operations []fileversion.OperationID
		restore := switchPermitSeam
		switchPermitSeam = func(permit *switchPermit) { operations = append(operations, permit.operation) }
		t.Cleanup(func() { switchPermitSeam = restore })
		run := f.startModelRun(t, "req-branch-two")
		if _, err := run.Run(ctx); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if len(operations) != 2 {
			t.Fatalf("the reply registered %d intents, want two", len(operations))
		}
		// Both intents passed the handoff. The first materializes; the
		// second planned its destination while .branches/ was missing,
		// and once the first created it the version layer refuses the
		// second's unconfirmed component for an explicit disposition —
		// a rule of the branch lane, reached only because the handoff
		// happened.
		if status, err := f.session.MaterializeBranch(ctx, operations[0]); err != nil || !status.Done {
			t.Fatalf("MaterializeBranch %s: %+v, %v", operations[0], status, err)
		}
		_, err := f.session.MaterializeBranch(ctx, operations[1])
		if err == nil || strings.Contains(err.Error(), "not handoff") {
			t.Fatalf("MaterializeBranch %s returned %v, want the refusal of the component rule past the handoff", operations[1], err)
		}
	})
	t.Run("a handoff the ledger refuses surfaces with the save", func(t *testing.T) {
		f := newControlFixture(t, switchProvider(`{"mode":"branch","node":"2","leaf":"model-d"}`), nil,
			func(tool.ToolInfo, json.RawMessage) bool { return true })
		run := f.startModelRun(t, "req-branch-handoff-fails")
		restore := swapSeam(&handoffBranch, func(context.Context, *fileversion.Workspace, fileversion.BranchHandoff) (fileversion.RecordRef, error) {
			return fileversion.RecordRef{}, errPersist
		})
		t.Cleanup(restore)
		_, err := run.Run(ctx)
		if err == nil || !strings.Contains(err.Error(), "input/output error") {
			t.Fatalf("Run returned %v, want the failed handoff surfaced with the save", err)
		}
	})
}

// TestUIInterfaceOperationKeepsTheCloseFailure checks that an interface
// operation that failed keeps the failure of its own duty close.
//
// The lane closes its duty and gives the seat back after every
// operation. When the operation failed and the close failed too, the
// owner gets both failures: the close failure alone would hide what the
// operation said, and the operation's failure alone would hide that the
// duty stayed open for the recovery.
func TestUIInterfaceOperationKeepsTheCloseFailure(t *testing.T) {
	ctx := t.Context()
	f := newControlFixture(t, newRunProvider(), nil, func(tool.ToolInfo, json.RawMessage) bool { return true })
	restore := swapSeam(&closeObligation, func(context.Context, *fileversion.Workspace, fileversion.CloseObligationRequest) error {
		return errPersist
	})
	t.Cleanup(restore)
	_, err := f.session.Switch(ctx, SwitchCommand{
		Operation: "ui-switch-close-fails",
		Target:    fileversion.VersionRef{LineID: f.line, NodeID: f.target},
	}, func(SwitchPreview) (string, error) { return "", nil })
	if err == nil || !errors.Is(err, ErrGrantMissing) || !strings.Contains(err.Error(), "input/output error") {
		t.Fatalf("Switch returned %v, want the refusal and the failure of the duty close", err)
	}
}

// TestModelBranchIntentInASwitchedRunIsNotHandedOver checks that a branch
// intent the reply registered before the same reply switched the copy is
// not handed over silently: the intent pinned the source at the old
// generation, and the handoff refuses it. The refusal surfaces with the
// save, and the intent stays in its intent stage for the recovery lane.
func TestModelBranchIntentInASwitchedRunIsNotHandedOver(t *testing.T) {
	ctx := t.Context()
	provider := &multiProvider{name: switchToolName, calls: []string{
		`{"mode":"branch","node":"2","leaf":"switched-run"}`, `{"mode":"switch","node":"1"}`,
	}}
	f := newControlFixture(t, provider, nil, func(tool.ToolInfo, json.RawMessage) bool { return true })
	var operation fileversion.OperationID
	restore := switchPermitSeam
	switchPermitSeam = func(permit *switchPermit) {
		if permit.branch != nil {
			operation = permit.operation
		}
	}
	t.Cleanup(func() { switchPermitSeam = restore })
	run := f.startModelRun(t, "req-branch-then-switch")
	_, err := run.Run(ctx)
	if err == nil || !strings.Contains(err.Error(), "not handed over") {
		t.Fatalf("Run returned %v, want the refused handoff surfaced with the save", err)
	}
	// The switch itself landed, and the intent stays unmaterializable.
	f.copyIsAt(t, f.target, 2)
	if _, err := f.session.MaterializeBranch(ctx, operation); err == nil || !strings.Contains(err.Error(), "not handoff") {
		t.Fatalf("MaterializeBranch returned %v, want the intent still in its intent stage", err)
	}
}

// TestModelSwitchRetryAfterRefusalPlansAFreshOperation checks that a
// second switch request of the same reply, after the owner refused the
// first, plans under a fresh operation: the refused request was
// withdrawn under its own identifier, and a retry that reused it would
// meet the cancelled request and never reach the owner again.
func TestModelSwitchRetryAfterRefusalPlansAFreshOperation(t *testing.T) {
	provider := &multiProvider{name: switchToolName, calls: []string{
		`{"mode":"switch","node":"1"}`, `{"mode":"switch","node":"1"}`,
	}}
	asked := 0
	f := newControlFixture(t, provider, nil, func(tool.ToolInfo, json.RawMessage) bool {
		asked++
		// The first request is refused, the second approved.
		return asked == 2
	})
	run := f.startModelRun(t, "req-retry")
	result, err := run.Run(t.Context())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if asked != 2 {
		t.Fatalf("the owner was asked %d times, want one refusal and one approval", asked)
	}
	results := toolResults(t, result.History)
	if len(results) != 2 || !strings.HasPrefix(results[1], "历史操作 ") {
		t.Fatalf("the tool results are %q, want the refusal then the committed switch", results)
	}
	f.copyIsAt(t, f.target, 2)
	f.siteIs(t, "one")
}

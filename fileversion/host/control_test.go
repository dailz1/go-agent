package host

// The tests of the interface operations of the session: the idle
// admission, the shared plan and the notice of the owner.
//
// The interface operations are explicit actions of the owner: they run
// only while the session is idle, they go through the same switch lane
// the model switch goes through, and the records they land are the
// records the model path lands. The notice the owner receives carries the
// fact line the model reads as its tool result.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/tool"
)

// TestUISwitchNeedsIdleAdmission checks that an interface switch enters
// only while the session is idle.
//
// A run that owns the session refuses the switch before a seat is taken,
// and so does the moment right after the kernel answered Done: the
// finishing work of the run still owns the session until the savepoint
// settled. Once the session is idle the switch runs, lands the same
// generation the model switch lands, and the notice the owner receives
// carries the fact line of the commit.
func TestUISwitchNeedsIdleAdmission(t *testing.T) {
	ctx := t.Context()
	command := SwitchCommand{Operation: "ui-switch-1", Target: fileversion.VersionRef{LineID: 1, NodeID: 0}}
	confirm := func(SwitchPreview) (string, error) { return "decision-1", nil }

	t.Run("a run that owns the session refuses the switch", func(t *testing.T) {
		provider := newRunProvider()
		provider.gate = make(chan struct{})
		f := newControlFixture(t, provider, nil, func(tool.ToolInfo, json.RawMessage) bool { return true })
		run := f.startModelRun(t, "req-running")
		done := make(chan error, 1)
		go func() {
			_, err := run.Run(ctx)
			done <- err
		}()
		select {
		case <-provider.entered:
		case <-ctx.Done():
			t.Fatal("the model call never arrived")
		}
		cmd := command
		cmd.Target.NodeID = f.target
		_, err := f.session.Switch(ctx, cmd, confirm)
		// The refusal is the host's idle admission, before any seat or
		// lock: a copy lock the run holds would refuse the same call with
		// another text, and that is not the admission.
		if !errors.Is(err, fileversion.ErrBusy) || !strings.Contains(err.Error(), "a run owns the session") {
			t.Fatalf("the switch during the run returned %v, want the idle admission's ErrBusy", err)
		}
		f.copyIsAt(t, f.head, 1)
		close(provider.gate)
		if err := <-done; err != nil {
			t.Fatalf("Run: %v", err)
		}
	})

	t.Run("the moment right after Done refuses the switch", func(t *testing.T) {
		f := newControlFixture(t, newRunProvider(), nil, func(tool.ToolInfo, json.RawMessage) bool { return true })
		run := f.startModelRun(t, "req-done")
		var afterDone error
		for event, err := range run.Stream(ctx) {
			if err != nil {
				t.Fatalf("Stream: %v", err)
			}
			if _, ok := event.(agent.DoneEvent); ok {
				// The producer is suspended at the yield of Done: the
				// finishing work has not run and the session is not idle.
				cmd := command
				cmd.Target.NodeID = f.target
				_, afterDone = f.session.Switch(ctx, cmd, confirm)
			}
		}
		if !errors.Is(afterDone, fileversion.ErrBusy) || !strings.Contains(afterDone.Error(), "a run owns the session") {
			t.Fatalf("the switch right after Done returned %v, want the idle admission's ErrBusy", afterDone)
		}
		// The stream ended: the finishing work settled and the session is
		// idle. The same switch runs now.
		cmd := command
		cmd.Target.NodeID = f.target
		status, err := f.session.Switch(ctx, cmd, confirm)
		if err != nil {
			t.Fatalf("Switch after the run: %v", err)
		}
		if !status.Done || !strings.HasPrefix(status.Text, "历史操作 ") {
			t.Fatalf("the idle switch returned %+v, want a committed switch with its fact line", status)
		}
		f.copyIsAt(t, f.target, 2)
		f.siteIs(t, "one")
	})

	t.Run("the idle switch lands the generation and queues the notice of the owner", func(t *testing.T) {
		f := newControlFixture(t, newRunProvider(), nil, func(tool.ToolInfo, json.RawMessage) bool { return true })
		var seen SwitchPreview
		cmd := command
		cmd.Target = fileversion.VersionRef{LineID: f.line, NodeID: f.target}
		status, err := f.session.Switch(ctx, cmd, func(preview SwitchPreview) (string, error) {
			seen = preview
			return "decision-1", nil
		})
		if err != nil {
			t.Fatalf("Switch: %v", err)
		}
		if seen.Operation != cmd.Operation || seen.Target != cmd.Target || seen.Source.NodeID != f.head || seen.Seal == "" {
			t.Fatalf("the owner decided on %+v, want the plan of the operation with the head as the source and the target", seen)
		}
		f.copyIsAt(t, f.target, 2)
		f.siteIs(t, "one")
		f.lineHeadIs(t, f.head)
		// The notice of the owner carries the same fact line.
		report, err := f.session.DeliverPending(ctx)
		if err != nil {
			t.Fatalf("DeliverPending: %v", err)
		}
		if len(report.Delivered) != 1 {
			t.Fatalf("the delivery handed over %d notices, want the one switch", len(report.Delivered))
		}
		if report.Delivered[0].Text != status.Text {
			t.Fatalf("the notice of the owner is %q, want the fact line of the status %q", report.Delivered[0].Text, status.Text)
		}
	})
}

// switchRecordKinds lists the record kinds an operation and its switch
// children landed, sorted: the request, the source save, the preview and
// plan parts, the preparation, the reservation and the commit frame.
func switchRecordKinds(t *testing.T, s *Session, op fileversion.OperationID) []string {
	t.Helper()
	var kinds []string
	for _, candidate := range []fileversion.OperationID{op,
		fileversion.OperationID(string(op) + ":source"), fileversion.OperationID(string(op) + ":preview"),
		fileversion.OperationID(string(op) + ":plan"), fileversion.OperationID(string(op) + ":prepare"),
		fileversion.OperationID(string(op) + ":reserve"), fileversion.OperationID(string(op) + ":commit"),
	} {
		status, err := s.queryOperation(t.Context(), string(candidate))
		if errors.Is(err, fileversion.ErrNotFound) {
			continue
		}
		if err != nil {
			t.Fatalf("the operation %s: %v", candidate, err)
		}
		kinds = append(kinds, status.Kinds...)
	}
	slices.Sort(kinds)
	return slices.Compact(kinds)
}

// factLine matches the fact line of a committed switch: the lookup digest
// of the operation, then the copy, the generation, the lines, the target
// node and the changed count, each as a six-character code.
var factLine = regexp.MustCompile(`^历史操作 [0-9a-f]{64}：副本 [0-9a-z]{6} 在代数 [0-9a-z]{6} 从线 [0-9a-z]{6} 切到 [0-9a-z]{6}，目标节点 [0-9a-z]{6}，变更 1 项。$`)

// TestModelAndUISharePersistedPlans checks that the two approval front ends
// land the same records and render the same fact line.
//
// The model switches through the approval of the owner and the Pre of
// the run; the owner switches through the explicit operation. Both
// operations commit the same kinds of records, both copies end at the
// target at the next generation, and the fact line the model reads as its
// tool result has the shape of the notice the owner receives. A second
// interface path that bound or recovered through other records would
// land another set of kinds.
func TestModelAndUISharePersistedPlans(t *testing.T) {
	ctx := t.Context()
	var modelOperation fileversion.OperationID
	f := newControlFixture(t, switchProvider(`{"mode":"switch","node":"1"}`), nil, func(tool.ToolInfo, json.RawMessage) bool { return true })
	restore := switchPermitSeam
	switchPermitSeam = func(permit *switchPermit) { modelOperation = permit.operation }
	t.Cleanup(func() { switchPermitSeam = restore })
	run := f.startModelRun(t, "req-model")
	result, err := run.Run(ctx)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	results := toolResults(t, result.History)
	if len(results) != 1 {
		t.Fatalf("the history carries %d tool results, want the switch", len(results))
	}
	modelText := strings.SplitN(results[0], "\n", 2)[0]
	if !factLine.MatchString(modelText) {
		t.Fatalf("the model read %q, want a fact line", modelText)
	}
	f.copyIsAt(t, f.target, 2)
	modelKinds := switchRecordKinds(t, f.session, modelOperation)

	g := newControlFixture(t, newRunProvider(), nil, func(tool.ToolInfo, json.RawMessage) bool { return true })
	uiStatus, err := g.session.Switch(ctx, SwitchCommand{
		Operation: "ui-switch-1",
		Target:    fileversion.VersionRef{LineID: g.line, NodeID: g.target},
	}, func(SwitchPreview) (string, error) { return "decision-1", nil })
	if err != nil {
		t.Fatalf("Switch: %v", err)
	}
	g.copyIsAt(t, g.target, 2)
	uiKinds := switchRecordKinds(t, g.session, "ui-switch-1")

	if !slices.Equal(modelKinds, uiKinds) {
		t.Fatalf("the model switch landed %v and the interface switch %v, want the same record kinds", modelKinds, uiKinds)
	}
	// The commit frame lands the binding in the same record (row 41), so
	// the kinds of a landed switch are exactly these six.
	want := []string{"boundary_saved", "plan_part", "reserve", "restore_prepared", "switch_commit", "switch_request"}
	if !slices.Equal(modelKinds, want) {
		t.Fatalf("the operations landed %v, want %v", modelKinds, want)
	}
	if !factLine.MatchString(uiStatus.Text) {
		t.Fatalf("the owner read %q, want a fact line of the same shape", uiStatus.Text)
	}
	// The line head stayed where it was on both paths: a history switch
	// moves no line.
	f.lineHeadIs(t, f.head)
	g.lineHeadIs(t, g.head)
}

// TestUIInterfaceOperationsRunTheSharedLanes checks the rollback, the
// branch in its two phases, the cancellation and the relocation of the
// owner through the version layer.
//
// The rollback puts one file back from a donor and lands a child of the
// saved source as the new head. The branch registers its intent, hands
// over, materializes a new copy under .branches/ and leaves the source
// copy where it is; a second branch is cancelled before anything is
// created. A relocation is admitted only while the session is idle, and
// its shape is checked by the version layer.
func TestUIInterfaceOperationsRunTheSharedLanes(t *testing.T) {
	ctx := t.Context()

	t.Run("the rollback lands a child of the saved source", func(t *testing.T) {
		f := newControlFixture(t, newRunProvider(), nil, func(tool.ToolInfo, json.RawMessage) bool { return true })
		var seen SwitchPreview
		status, err := f.session.RollbackFile(ctx, RollbackCommand{
			Operation: "ui-rollback-1",
			Donor:     fileversion.VersionRef{LineID: f.line, NodeID: f.target},
			Path:      "a.txt",
		}, func(preview SwitchPreview) (string, error) {
			seen = preview
			return "decision-1", nil
		})
		if err != nil {
			t.Fatalf("RollbackFile: %v", err)
		}
		if !status.Done || !factLine.MatchString(status.Text) {
			t.Fatalf("the rollback returned %+v, want a committed switch with its fact line", status)
		}
		if seen.Source.NodeID != f.head || seen.Target.NodeID != f.target || len(seen.Rows) != 1 {
			t.Fatalf("the owner decided on %+v, want the head as the source, the donor as the target and one row", seen)
		}
		f.siteIs(t, "one")
		state, err := f.session.ledger.ReadLedger(ctx)
		if err != nil {
			t.Fatalf("ReadLedger: %v", err)
		}
		for _, copy := range state.Copies {
			if copy.CopyID == "copy-1" {
				if copy.Generation != 2 {
					t.Fatalf("the copy is at generation %d, want 2", copy.Generation)
				}
				f.lineHeadIs(t, copy.Node)
			}
		}
	})

	t.Run("the branch materializes a new copy and the source stays", func(t *testing.T) {
		f := newControlFixture(t, newRunProvider(), nil, func(tool.ToolInfo, json.RawMessage) bool { return true })
		var seen BranchPreview
		status, err := f.session.PlanBranch(ctx, BranchCommand{
			Operation: "ui-branch-1",
			Target:    fileversion.VersionRef{LineID: f.line, NodeID: f.head},
			NewThread: fileversion.ThreadRef{StoreNamespace: "ns-1", ThreadID: "th-branch"},
		}, func(preview BranchPreview) (string, error) {
			seen = preview
			return "decision-1", nil
		})
		if err != nil {
			t.Fatalf("PlanBranch: %v", err)
		}
		if !status.Done || status.Kind != "dir_intent" {
			t.Fatalf("the first phase returned %+v, want a registered intent", status)
		}
		if seen.Target.NodeID != f.head || seen.Destination == "" || seen.NewThread.ThreadID != "th-branch" {
			t.Fatalf("the owner decided on %+v, want the target, the destination and the thread key", seen)
		}
		if _, err := os.Stat(filepath.Dir(seen.Destination)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the first phase created the branches directory: %v", err)
		}
		f.copyIsAt(t, f.head, 1)
		done, err := f.session.MaterializeBranch(ctx, "ui-branch-1")
		if err != nil {
			t.Fatalf("MaterializeBranch: %v", err)
		}
		if !done.Done {
			t.Fatalf("the second phase returned %+v, want the completion", done)
		}
		data, err := os.ReadFile(filepath.Join(seen.Destination, "a.txt"))
		if err != nil {
			t.Fatalf("the destination holds no managed file: %v", err)
		}
		if string(data) != "two" {
			t.Fatalf("the destination holds %q, want the content of the target", data)
		}
		// The source copy and its binding did not change.
		f.copyIsAt(t, f.head, 1)
		f.siteIs(t, "two")
	})

	t.Run("a cancelled branch creates nothing", func(t *testing.T) {
		f := newControlFixture(t, newRunProvider(), nil, func(tool.ToolInfo, json.RawMessage) bool { return true })
		var destination string
		_, err := f.session.PlanBranch(ctx, BranchCommand{
			Operation: "ui-branch-2",
			Target:    fileversion.VersionRef{LineID: f.line, NodeID: f.head},
			NewThread: fileversion.ThreadRef{StoreNamespace: "ns-1", ThreadID: "th-branch-2"},
		}, func(preview BranchPreview) (string, error) {
			destination = preview.Destination
			return "decision-1", nil
		})
		if err != nil {
			t.Fatalf("PlanBranch: %v", err)
		}
		status, err := f.session.CancelBranch(ctx, CancelBranchCommand{Intent: "ui-branch-2", DecisionID: "cancel-1", Reason: "changed my mind"})
		if err != nil {
			t.Fatalf("CancelBranch: %v", err)
		}
		if !status.Done || status.Kind != "operation_cancel" {
			t.Fatalf("the cancellation returned %+v, want the cancelled operation", status)
		}
		if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the cancelled branch left its destination: %v", err)
		}
		if _, err := f.session.MaterializeBranch(ctx, "ui-branch-2"); !errors.Is(err, fileversion.ErrBranchCancelled) {
			t.Fatalf("the materialization of a cancelled branch returned %v, want ErrBranchCancelled", err)
		}
	})

	t.Run("the relocation is admitted only while idle and checked by the lane", func(t *testing.T) {
		provider := newRunProvider()
		provider.gate = make(chan struct{})
		f := newControlFixture(t, provider, nil, func(tool.ToolInfo, json.RawMessage) bool { return true })
		run := f.startModelRun(t, "req-relocate")
		done := make(chan error, 1)
		go func() {
			_, err := run.Run(ctx)
			done <- err
		}()
		select {
		case <-provider.entered:
		case <-ctx.Done():
			t.Fatal("the model call never arrived")
		}
		_, err := f.session.Relocate(ctx, fileversion.RelocateRequest{
			Operation: "ui-relocate-1", Kind: fileversion.RelocateMove, ConfirmationID: "decision-1",
			Destination: filepath.Join(f.root, "moved"),
		})
		if !errors.Is(err, fileversion.ErrBusy) {
			t.Fatalf("the relocation during the run returned %v, want ErrBusy", err)
		}
		close(provider.gate)
		if err := <-done; err != nil {
			t.Fatalf("Run: %v", err)
		}
		_, err = f.session.Relocate(ctx, fileversion.RelocateRequest{Operation: "ui-relocate-2", Kind: "teleport", ConfirmationID: "decision-1"})
		if !errors.Is(err, fileversion.ErrInvalid) {
			t.Fatalf("the relocation of an unknown kind returned %v, want ErrInvalid from the lane", err)
		}
	})
}

// TestUIConfirmRefusalAppliesNothing checks that an owner decision that
// refuses leaves the saved source saved and applies nothing.
func TestUIConfirmRefusalAppliesNothing(t *testing.T) {
	ctx := t.Context()
	f := newControlFixture(t, newRunProvider(), nil, func(tool.ToolInfo, json.RawMessage) bool { return true })
	_, err := f.session.Switch(ctx, SwitchCommand{
		Operation: "ui-switch-refused",
		Target:    fileversion.VersionRef{LineID: f.line, NodeID: f.target},
	}, func(SwitchPreview) (string, error) { return "", nil })
	if !errors.Is(err, ErrGrantMissing) {
		t.Fatalf("the refused switch returned %v, want ErrGrantMissing", err)
	}
	f.copyIsAt(t, f.head, 1)
	f.siteIs(t, "two")
	// The duty of the refused operation closed: the session is idle and
	// admits the next operation.
	if _, err := f.session.Switch(ctx, SwitchCommand{
		Operation: "ui-switch-after-refusal",
		Target:    fileversion.VersionRef{LineID: f.line, NodeID: f.target},
	}, func(SwitchPreview) (string, error) { return "decision-2", nil }); err != nil {
		t.Fatalf("the switch after a refusal was refused: %v", err)
	}
	f.copyIsAt(t, f.target, 2)
}

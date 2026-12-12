package host

// The tests of the request machine of the managed run.
//
// The machine holds the environment the round works on and the guard that
// closes the workspace to a reply which switched lines. The environment
// is four short codes and no name, the binding of the round is the last
// attempt the kernel asked for, and the guard refuses every call of a
// switched reply until a new logical round builds a new environment.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/tool"
)

// shortAlphabet is the alphabet the environment line is written in.
const shortAlphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"

// TestFinalAttemptAndAllOrErrorShortEnvironment checks the environment of
// a direct decision request.
//
// The line is exactly 27 bytes of four checked segments, it names no
// copy and no path, and the binding of the round is the last attempt the
// kernel asked for: a retry of the same round replaces the binding and
// keeps the environment. A request that cannot name the copy fails, and
// it never publishes half a line.
func TestFinalAttemptAndAllOrErrorShortEnvironment(t *testing.T) {
	t.Run("the line is four checked segments and no name", func(t *testing.T) {
		f := newRunFixture(t)
		run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-env-1"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		request := agent.RoundContextRequest{Round: 0, ThreadID: "th-1", Attempt: 1}
		run.noteRound(request)
		line, err := run.RoundContext(t.Context(), request)
		if err != nil {
			t.Fatalf("RoundContext: %v", err)
		}
		if len(line) != 27 {
			t.Fatalf("the environment line is %d bytes, want 27: %q", len(line), line)
		}
		segments := strings.Split(line, "/")
		if len(segments) != 4 {
			t.Fatalf("the environment line holds %d segments, want 4: %q", len(segments), line)
		}
		for i, segment := range segments {
			if len(segment) != 6 {
				t.Fatalf("the segment %d is %d characters, want 6: %q", i, len(segment), segment)
			}
			for _, character := range segment {
				if !strings.ContainsRune(shortAlphabet, character) {
					t.Fatalf("the segment %d holds %q, which is outside the short alphabet: %q",
						i, character, segment)
				}
			}
		}
		if strings.Contains(line, "copy-1") {
			t.Fatalf("the environment line names the copy: %q", line)
		}
		if strings.Contains(line, "main") {
			t.Fatalf("the environment line names the line: %q", line)
		}
	})

	t.Run("the retry of a round replaces the binding and keeps the environment", func(t *testing.T) {
		f := newRunFixture(t)
		run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-env-2"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		first := agent.RoundContextRequest{Round: 0, ThreadID: "th-1", Attempt: 1}
		run.noteRound(first)
		line, err := run.RoundContext(t.Context(), first)
		if err != nil {
			t.Fatalf("RoundContext: %v", err)
		}
		if binding := run.approvals.binding(); binding.Attempt != 1 {
			t.Fatalf("the binding carries the attempt %d, want 1", binding.Attempt)
		}
		second := agent.RoundContextRequest{Round: 0, ThreadID: "th-1", Attempt: 2}
		run.noteRound(second)
		if binding := run.approvals.binding(); binding.Attempt != 2 {
			t.Fatalf("the binding carries the attempt %d, want 2", binding.Attempt)
		}
		again, err := run.RoundContext(t.Context(), second)
		if err != nil {
			t.Fatalf("RoundContext: %v", err)
		}
		if again != line {
			t.Fatalf("the retry of the round rebuilt the environment: %q, want %q", again, line)
		}
	})

	t.Run("a request that cannot name the copy fails", func(t *testing.T) {
		f := newRunFixture(t)
		run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-env-3"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		f.session.copyID = "copy-missing"
		request := agent.RoundContextRequest{Round: 7, ThreadID: "th-1", Attempt: 1}
		run.noteRound(request)
		line, err := run.RoundContext(t.Context(), request)
		if err == nil {
			t.Fatalf("the request of an unknown copy published the environment %q", line)
		}
		if line != "" {
			t.Fatalf("the failed request published the environment %q", line)
		}
	})
}

// TestSwitchGuardStickyUntilNewLogicalRound checks that the guard of the
// round closes the workspace to a reply which switched lines.
//
// The read, the write and another switch of that reply are refused, and a
// retry of the same round does not reopen the round. Only a new logical
// round that built its own environment reopens the workspace, and a call
// that touches no path of it continues after the round-start gate.
func TestSwitchGuardStickyUntilNewLogicalRound(t *testing.T) {
	f := newHookFixture(t)
	run := f.startRun(t, t.Context())
	request := agent.RoundContextRequest{Round: 0, ThreadID: "th-1", Attempt: 1}
	run.noteRound(request)
	if _, err := run.RoundContext(t.Context(), request); err != nil {
		t.Fatalf("RoundContext: %v", err)
	}
	run.MarkSwitched(0)

	// A retry of the same round does not reopen the round.
	retry := agent.RoundContextRequest{Round: 0, ThreadID: "th-1", Attempt: 2}
	run.noteRound(retry)
	if _, err := run.RoundContext(t.Context(), retry); err != nil {
		t.Fatalf("RoundContext: %v", err)
	}
	if state := run.rounds.stateNow(); state != RoundSwitched {
		t.Fatalf("the retry of the round reopened the workspace: %s", state)
	}

	// A read of the switched reply is refused.
	if _, err := run.ReadPath(t.Context(), "a.txt"); !errors.Is(err, ErrReplan) {
		t.Fatalf("the read of the switched reply returned %v, want ErrReplan", err)
	}

	// A write of the switched reply is refused.
	refusal, err := run.ToolHook(t.Context(), agent.ToolHookCall{
		Phase: agent.ToolHookPre, ThreadID: "th-1", Round: 0, CallID: "call-1", Name: "writer",
	})
	if err != nil {
		t.Fatalf("the Pre returned an error: %v", err)
	}
	if !strings.Contains(refusal, "已换线，请重新规划") {
		t.Fatalf("the write of the switched reply returned %q", refusal)
	}

	// Another switch of the switched reply is refused, and it never
	// reaches the version layer.
	committed := false
	_, err = run.SwitchLine(t.Context(), 0, "again", func(context.Context) (uint64, error) {
		committed = true
		return 2, nil
	})
	if !errors.Is(err, ErrReplan) {
		t.Fatalf("the second switch returned %v, want ErrReplan", err)
	}
	if committed {
		t.Fatal("the refused switch reached the version layer")
	}

	// A new logical round builds its own environment and reopens the
	// workspace.
	next := agent.RoundContextRequest{Round: 1, ThreadID: "th-1", Attempt: 1}
	run.noteRound(next)
	if _, err := run.RoundContext(t.Context(), next); err != nil {
		t.Fatalf("RoundContext: %v", err)
	}
	if state := run.rounds.stateNow(); state != RoundCurrent {
		t.Fatalf("the new round did not reopen the workspace: %s", state)
	}
	if run.rounds.builtRound != 1 {
		t.Fatalf("the new round built the environment of the round %d, want 1", run.rounds.builtRound)
	}

	// A call that touches no path of the workspace is pure conversation
	// and it continues after the round-start gate.
	pure := newApprovalFixture(t, noWorkspacePolicy(), false)
	pureRun, err := pure.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-guard-2"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	pureRequest := agent.RoundContextRequest{Round: 0, ThreadID: "th-1", Attempt: 1}
	pureRun.noteRound(pureRequest)
	if _, err := pureRun.RoundContext(t.Context(), pureRequest); err != nil {
		t.Fatalf("RoundContext: %v", err)
	}
	pureRun.MarkSwitched(0)
	if err := pureRun.guardRound(t.Context(), agent.ToolHookCall{
		Phase: agent.ToolHookPre, ThreadID: "th-1", Round: 0, CallID: "call-1", Name: "writer",
	}); err != nil {
		t.Fatalf("the pure conversation call of the switched reply was refused: %v", err)
	}
}

// TestSwitchedReplyCannotAskTheOwnerForAnApproval checks the prompt arm
// of the guard.
//
// A reply that switched lines asks the owner for nothing: the approval
// closure refuses the request before the preview reaches the owner, and
// the owner is never asked.
func TestSwitchedReplyCannotAskTheOwnerForAnApproval(t *testing.T) {
	f := newApprovalFixture(t, noWorkspacePolicy(), true)
	run := f.startRun(t)
	run.MarkSwitched(0)
	if run.Approval(tool.ToolInfo{Name: "writer", RequiresApproval: true}, json.RawMessage(`{"path":"a.txt"}`)) {
		t.Fatal("the switched reply reached the owner")
	}
	if asked := f.approvalCount(); asked != 0 {
		t.Fatalf("the owner was asked %d times, want none", asked)
	}
	if previews := f.previewCount(); previews != 0 {
		t.Fatalf("the owner saw %d previews, want none", previews)
	}
}

// TestApprovalRefusesWhenTheCommittedGenerationMoved checks that the
// approval of a call is refused when the copy moved on.
//
// The round-start result belongs to the generation the round started on.
// A copy that moved to another line in the meantime carries another
// generation, and the approval of a call against the older generation is
// refused: the owner would be asked about a source the copy does not
// show.
func TestApprovalRefusesWhenTheCommittedGenerationMoved(t *testing.T) {
	f := newApprovalFixture(t, knownTargetsPolicy("a.txt"), true)
	run := f.startRun(t)
	f.moveGeneration(t)
	if run.Approval(tool.ToolInfo{Name: "writer", RequiresApproval: true}, json.RawMessage(`{"path":"a.txt"}`)) {
		t.Fatal("the approval of a stale generation was granted")
	}
	if asked := f.approvalCount(); asked != 0 {
		t.Fatalf("the owner was asked %d times, want none", asked)
	}
}

// TestGuardRefusesAnotherThreadAnotherRoundAndNoRequest checks the
// refusals of the guard.
//
// A call of another thread, of another round or of a round without a
// request never reaches the workspace: the guard refuses it with the
// reason of the mismatch.
func TestGuardRefusesAnotherThreadAnotherRoundAndNoRequest(t *testing.T) {
	t.Run("the call of another thread", func(t *testing.T) {
		f := newHookFixture(t)
		run := f.startRun(t, t.Context())
		refusal, err := run.ToolHook(t.Context(), agent.ToolHookCall{
			Phase: agent.ToolHookPre, ThreadID: "th-2", Round: 0, CallID: "call-1", Name: "writer",
		})
		if err != nil {
			t.Fatalf("the Pre returned an error: %v", err)
		}
		if !strings.Contains(refusal, "belongs to the thread") {
			t.Fatalf("the call of another thread returned %q", refusal)
		}
	})

	t.Run("the call of another round", func(t *testing.T) {
		f := newHookFixture(t)
		run := f.startRun(t, t.Context())
		request := agent.RoundContextRequest{Round: 0, ThreadID: "th-1", Attempt: 1}
		run.noteRound(request)
		if _, err := run.RoundContext(t.Context(), request); err != nil {
			t.Fatalf("RoundContext: %v", err)
		}
		refusal, err := run.ToolHook(t.Context(), agent.ToolHookCall{
			Phase: agent.ToolHookPre, ThreadID: "th-1", Round: 3, CallID: "call-1", Name: "writer",
		})
		if err != nil {
			t.Fatalf("the Pre returned an error: %v", err)
		}
		if !strings.Contains(refusal, "belongs to the round") {
			t.Fatalf("the call of another round returned %q", refusal)
		}
	})

	t.Run("the call of a round without a request", func(t *testing.T) {
		f := newHookFixture(t)
		run := f.startRun(t, t.Context())
		refusal, err := run.ToolHook(t.Context(), agent.ToolHookCall{
			Phase: agent.ToolHookPre, ThreadID: "th-1", Round: 0, CallID: "call-1", Name: "writer",
		})
		if err != nil {
			t.Fatalf("the Pre returned an error: %v", err)
		}
		if !strings.Contains(refusal, "without a request") {
			t.Fatalf("the call of a round without a request returned %q", refusal)
		}
	})
}

// TestPostHardFailureAfterASwitchLeavesTheRecordOwed checks that a Post
// that fails hard after a committed switch leaves the prepared record
// with the run.
//
// The switch of the reply in flight arms the guard of the round, and the
// Post that follows still has to settle the record of the call. A Post
// that fails hard ends the call, and the record stays with the run: the
// finishing work of the run rebuilds the round from the ledger and
// settles the record there.
func TestPostHardFailureAfterASwitchLeavesTheRecordOwed(t *testing.T) {
	f := newOwedFixture(t, &owedTool{}, &owedStopper{noSeal: true})
	run := f.startRun(t, t.Context())
	restore := hookStep
	hookStep = func(step string) {
		if step != "pre" {
			return
		}
		// The reply in flight switches the line before the Post of the
		// call settles its record.
		if _, err := run.SwitchLine(t.Context(), 0, "the reply switched lines",
			func(context.Context) (uint64, error) { return 2, nil }); err != nil {
			t.Errorf("SwitchLine: %v", err)
		}
	}
	t.Cleanup(func() { hookStep = restore })
	_, err := run.Run(t.Context())
	if err == nil {
		t.Fatal("the run succeeded although the Post failed hard")
	}
	if !strings.Contains(err.Error(), "did not settle") {
		t.Fatalf("the run failed with %v, want the failure of the Post", err)
	}
	// The record is still there: the run owns it and the session owes
	// it.
	handle, exposed := run.PendingCapture()
	if !exposed {
		t.Fatal("the prepared record of the terminated call was dropped")
	}
	if handle.Operation == "" {
		t.Fatal("the pending record carries no operation")
	}
	count, mentioned := owedRecordsOf(f.session.Close(t.Context()))
	if !mentioned {
		t.Fatal("the close of the session names no prepared record, want the record it owes")
	}
	if count != 1 {
		t.Fatalf("the close of the session names %d prepared records, want exactly one", count)
	}
}

// TestSwitchLineAsksTheOwnerAndArmsTheGuard checks the switch of the
// reply in flight.
//
// The owner is asked first and the switch only runs when the owner
// agrees. The guard is armed only after the switch committed: a refused
// owner never reaches the version layer and never arms the guard.
func TestSwitchLineAsksTheOwnerAndArmsTheGuard(t *testing.T) {
	t.Run("the owner agrees and the committed switch arms the guard", func(t *testing.T) {
		f := newHookFixture(t)
		run := f.startRun(t, t.Context())
		if _, err := run.Run(t.Context()); err != nil {
			t.Fatalf("Run: %v", err)
		}
		committed := false
		generation, err := run.SwitchLine(t.Context(), 0, "the switch of the reply",
			func(context.Context) (uint64, error) {
				committed = true
				return 2, nil
			})
		if err != nil {
			t.Fatalf("SwitchLine: %v", err)
		}
		if !committed {
			t.Fatal("the agreed switch never reached the version layer")
		}
		if generation != 2 {
			t.Fatalf("the switch reported the generation %d, want 2", generation)
		}
		if !run.Switched() {
			t.Fatal("the committed switch did not arm the guard")
		}
	})

	t.Run("the owner refuses and nothing is switched", func(t *testing.T) {
		f := newHookFixture(t)
		f.session.approval = func(tool.ToolInfo, json.RawMessage) bool { return false }
		run := f.startRun(t, t.Context())
		if _, err := run.Run(t.Context()); err != nil {
			t.Fatalf("Run: %v", err)
		}
		committed := false
		_, err := run.SwitchLine(t.Context(), 0, "the switch of the reply",
			func(context.Context) (uint64, error) {
				committed = true
				return 2, nil
			})
		if !errors.Is(err, ErrGrantMissing) {
			t.Fatalf("the refused switch returned %v, want ErrGrantMissing", err)
		}
		if committed {
			t.Fatal("the refused switch reached the version layer")
		}
		if run.Switched() {
			t.Fatal("the refused switch armed the guard")
		}
	})
}

// TestSwitchedFlagVisibleBeforeNextDispatch checks that the flag of a
// switch is visible to the callback that follows it.
//
// The switched reply no longer describes the workspace, so the next read
// and the next write of that reply have to see the flag at once.
func TestSwitchedFlagVisibleBeforeNextDispatch(t *testing.T) {
	f := newHookFixture(t)
	run := f.startRun(t, t.Context())
	request := agent.RoundContextRequest{Round: 0, ThreadID: "th-1", Attempt: 1}
	run.noteRound(request)
	if _, err := run.RoundContext(t.Context(), request); err != nil {
		t.Fatalf("RoundContext: %v", err)
	}
	run.MarkSwitched(0)
	if !run.Switched() {
		t.Fatal("the flag of the switch is not visible right after the switch")
	}
	refusal, err := run.ToolHook(t.Context(), agent.ToolHookCall{
		Phase: agent.ToolHookPre, ThreadID: "th-1", Round: 0, CallID: "call-1", Name: "writer",
	})
	if err != nil {
		t.Fatalf("the Pre returned an error: %v", err)
	}
	if !strings.Contains(refusal, "已换线，请重新规划") {
		t.Fatalf("the write after the switch returned %q", refusal)
	}
	if _, err := run.ReadPath(t.Context(), "a.txt"); !errors.Is(err, ErrReplan) {
		t.Fatalf("the read after the switch returned %v, want ErrReplan", err)
	}
}

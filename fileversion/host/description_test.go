package host

// The tests of the description of a managed round.
//
// The description names the input the user gave and the first sentence
// the model produced. The final sentence is never invented, the automatic
// text never overwrites the text of the user, and the change of the tools
// is never the edit the user made by hand.

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/llm"
)

// TestDescriptionsUseVerifiedNetAndUserWins checks the three rules of the
// description of a round.
//
// The automatic text never overwrites the revision the user wrote, no
// final sentence is invented for an exit that never produced one, and
// the change of the tools is the net change of the tools and not the edit
// the user made by hand.
func TestDescriptionsUseVerifiedNetAndUserWins(t *testing.T) {
	t.Run("the automatic text never overwrites the text of the user", func(t *testing.T) {
		f := newRunFixture(t)
		handle, err := fileversion.Open(t.Context(), f.repo)
		if err != nil {
			t.Fatalf("fileversion.Open: %v", err)
		}
		defer handle.Close()
		if err := handle.Describe(t.Context(), "test:user-description", f.node,
			fileversion.ByUser, "the text of the user"); err != nil {
			t.Fatalf("Describe: %v", err)
		}
		run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-desc-1"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		if err := run.describeNode(t.Context(), f.node, "the text of the host"); err != nil {
			t.Fatalf("describeNode: %v", err)
		}
		info, err := handle.Node(t.Context(), f.node)
		if err != nil {
			t.Fatalf("Node: %v", err)
		}
		if info.Desc.By != fileversion.ByUser {
			t.Fatalf("the automatic text replaced the revision of the user: %+v", info.Desc)
		}
		if info.Desc.Text != "the text of the user" {
			t.Fatalf("the description of the node is %q, want the text of the user", info.Desc.Text)
		}
	})

	t.Run("no final sentence is invented for an exit that produced none", func(t *testing.T) {
		for _, class := range []string{ExitCompleted, ExitFailed, ExitCancelled, ExitInterrupted, ExitCancelledReadOnly} {
			description := DescribeRound(DescriptionInput{
				Input: "the input",
				Class: class,
				Reply: &agent.DoneEvent{Message: llm.AssistantMessage("The first sentence. The second one.")},
			})
			if class == ExitCompleted {
				if description.FinalSentence != "The first sentence." {
					t.Fatalf("the complete reply contributed %q", description.FinalSentence)
				}
				continue
			}
			if description.FinalSentence != "" {
				t.Fatalf("the exit %q invented the sentence %q", class, description.FinalSentence)
			}
			if strings.Contains(description.Text, "The first sentence.") {
				t.Fatalf("the exit %q carries the invented sentence: %q", class, description.Text)
			}
		}
	})

	t.Run("the observed edit is not the change of the tools", func(t *testing.T) {
		f := newHookFixture(t)
		// The user edited a path by hand before the round started.
		writeRunFile(t, f.work, "b.txt", "by hand")
		run := f.startRun(t, t.Context())
		if _, err := run.Run(t.Context()); err != nil {
			t.Fatalf("Run: %v", err)
		}
		description := run.describeRound(t.Context(), ExitCompleted)
		if !slices.Contains(description.ToolFacts, "a.txt") {
			t.Fatalf("the description names no change of the tools: %v", description.ToolFacts)
		}
		if slices.Contains(description.ToolFacts, "b.txt") {
			t.Fatalf("the description reports the observed edit as the change of the tools: %v",
				description.ToolFacts)
		}
		if !slices.Contains(description.Observed, "b.txt") {
			t.Fatalf("the description names no observed edit: %v", description.Observed)
		}
	})

	t.Run("the round leaves its description on the node it installed", func(t *testing.T) {
		f := newHookFixture(t)
		run := f.startRun(t, t.Context())
		if _, err := run.Run(t.Context()); err != nil {
			t.Fatalf("Run: %v", err)
		}
		savepoint, err := run.WaitSaved(t.Context())
		if err != nil {
			t.Fatalf("WaitSaved: %v", err)
		}
		handle, err := fileversion.Open(t.Context(), f.repo)
		if err != nil {
			t.Fatalf("fileversion.Open: %v", err)
		}
		defer handle.Close()
		info, err := handle.Node(t.Context(), savepoint.Node)
		if err != nil {
			t.Fatalf("Node: %v", err)
		}
		if info.Desc.By != fileversion.ByAuto {
			t.Fatalf("the description of the node is %+v, want an automatic revision", info.Desc)
		}
		if !strings.Contains(info.Desc.Text, "done") {
			t.Fatalf("the description of the node is %q, want the first sentence of the reply", info.Desc.Text)
		}
	})
}

// TestRoundDescriptionLandsOnEveryNodeTheRoundInstalls checks that the
// description of a round is readable on every node the round created.
//
// The round-start scan, the capture of a tool call and the round-end scan
// each install a node of their own, and the description of the round goes
// on all of them. A node the round inherited keeps the description it
// has.
func TestRoundDescriptionLandsOnEveryNodeTheRoundInstalls(t *testing.T) {
	t.Run("the opening node of the round", func(t *testing.T) {
		f := newRunFixture(t)
		// The user edited a path by hand before the round started: the
		// round-start scan installs a node of its own.
		writeRunFile(t, f.work, "b.txt", "by hand")
		run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-desc-open"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		if _, err := run.Run(t.Context()); err != nil {
			t.Fatalf("Run: %v", err)
		}
		savepoint, err := run.WaitSaved(t.Context())
		if err != nil {
			t.Fatalf("WaitSaved: %v", err)
		}
		if savepoint.Opening == 0 || savepoint.Opening == f.node {
			t.Fatalf("the round installed no opening node of its own: %v", savepoint.Opening)
		}
		assertRoundDescription(t, f.repo, savepoint.Opening)
	})

	t.Run("the node the capture of the tool call installed", func(t *testing.T) {
		f := newHookFixture(t)
		run := f.startRun(t, t.Context())
		if _, err := run.Run(t.Context()); err != nil {
			t.Fatalf("Run: %v", err)
		}
		savepoint, err := run.WaitSaved(t.Context())
		if err != nil {
			t.Fatalf("WaitSaved: %v", err)
		}
		if savepoint.Node == 0 {
			t.Fatal("the savepoint names no node")
		}
		assertRoundDescription(t, f.repo, savepoint.Node)
	})

	t.Run("the node the round-end scan installed", func(t *testing.T) {
		f := newHookFixture(t)
		// The user edited a path by hand before the round started: the
		// round-start scan installs a node of its own.
		writeRunFile(t, f.work, "b.txt", "by hand")
		restore := scanEndWorkspace
		scanEndWorkspace = func(ctx context.Context, w *fileversion.Workspace, seat *fileversion.Seat, req fileversion.ScanRequest) (fileversion.ScanResult, error) {
			// The user edited a path by hand while the round ran: the
			// end-of-round scan installs a node of its own.
			writeRunFile(t, f.work, "c.txt", "later")
			return restore(ctx, w, seat, req)
		}
		t.Cleanup(func() { scanEndWorkspace = restore })
		run := f.startRun(t, t.Context())
		if _, err := run.Run(t.Context()); err != nil {
			t.Fatalf("Run: %v", err)
		}
		savepoint, err := run.WaitSaved(t.Context())
		if err != nil {
			t.Fatalf("WaitSaved: %v", err)
		}
		if savepoint.Node == 0 {
			t.Fatal("the savepoint names no node")
		}
		if savepoint.Opening == 0 || savepoint.Opening == savepoint.Node {
			t.Fatalf("the round installed one node of its own: opening %v, round end %v",
				savepoint.Opening, savepoint.Node)
		}
		assertRoundDescription(t, f.repo, savepoint.Opening)
		assertRoundDescription(t, f.repo, savepoint.Node)
	})

	t.Run("the node the round inherited keeps its description", func(t *testing.T) {
		f := newRunFixture(t)
		run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-desc-inherited"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		if _, err := run.Run(t.Context()); err != nil {
			t.Fatalf("Run: %v", err)
		}
		handle, err := fileversion.Open(t.Context(), f.repo)
		if err != nil {
			t.Fatalf("fileversion.Open: %v", err)
		}
		defer handle.Close()
		info, err := handle.Node(t.Context(), f.node)
		if err != nil {
			t.Fatalf("Node: %v", err)
		}
		if info.Desc.Text != "" {
			t.Fatalf("the description of the inherited node is %q, want none", info.Desc.Text)
		}
	})
}

// assertRoundDescription checks that the node carries the description of
// the round.
//
// The description of a round is an automatic revision: a revision the
// user wrote keeps the node over it.
func assertRoundDescription(t *testing.T, repo string, node fileversion.NodeID) {
	t.Helper()
	handle, err := fileversion.Open(t.Context(), repo)
	if err != nil {
		t.Fatalf("fileversion.Open: %v", err)
	}
	defer handle.Close()
	info, err := handle.Node(t.Context(), node)
	if err != nil {
		t.Fatalf("Node %v: %v", node, err)
	}
	if info.Desc.By != fileversion.ByAuto {
		t.Fatalf("the description of the node %v is %+v, want an automatic revision", node, info.Desc)
	}
	if !strings.Contains(info.Desc.Text, "done") {
		t.Fatalf("the description of the node %v is %q, want the first sentence of the reply", node, info.Desc.Text)
	}
}

// TestDescriptionFromTruncatedInputPlusFirstSentence checks the input of
// the description.
//
// The input of the round is bounded to its first 256 code points, and the
// reply contributes its first sentence only: the description never takes
// the whole input and never takes the whole reply.
func TestDescriptionFromTruncatedInputPlusFirstSentence(t *testing.T) {
	input := strings.Repeat("i", 300) + "THE-TAIL"
	description := DescribeRound(DescriptionInput{
		Input: input,
		Class: ExitCompleted,
		Reply: &agent.DoneEvent{Message: llm.AssistantMessage("The first sentence. The second one.")},
	})
	if description.FinalSentence != "The first sentence." {
		t.Fatalf("the description took the sentence %q, want the first one", description.FinalSentence)
	}
	if count := len([]rune(description.InputPrefix)); count != 256 {
		t.Fatalf("the description took %d code points of the input, want 256", count)
	}
	if !description.InputTruncated {
		t.Fatal("the description does not report that the input was truncated")
	}
	if strings.Contains(description.InputPrefix, "THE-TAIL") {
		t.Fatalf("the description took the untruncated input: %q", description.InputPrefix)
	}
	if strings.Contains(description.Text, "The second one.") {
		t.Fatalf("the description took the whole reply: %q", description.Text)
	}
}

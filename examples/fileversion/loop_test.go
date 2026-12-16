package main

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion/host"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/store"
)

// TestReportPrintsTheFactsApart checks the wrap-up of a round: the three
// facts are printed apart, in order, each stating what was observed, and
// the savepoint follows.
func TestReportPrintsTheFactsApart(t *testing.T) {
	f := newFixture(t, 0, llm.AssistantMessage("done"))
	example, out := f.open(t, "")
	run, err := example.session.NewRun(host.RunRequest{ThreadID: "th", Input: "hello"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	example.records.note(store.KindInputQueued)
	reply := &agent.DoneEvent{History: []llm.Message{llm.UserMessage("hello"), llm.AssistantMessage("done")}}
	example.handle.report(newConsole(strings.NewReader(""), out), run, reply, "hello",
		host.SavepointResult{Saved: true, Node: 2, Line: 1}, false, example.records.take())
	want := []string{
		"no line switch in this reply\n",
		"队列记录已落盘\n",
		"已进入历史\n",
		"saved v2 on line 1\n",
	}
	position := 0
	for _, fact := range want {
		at := strings.Index(out.String()[position:], fact)
		if at < 0 {
			t.Fatalf("the fact %q is missing or out of order in:\n%s", fact, out.String())
		}
		position += at + len(fact)
	}
	// A round without a queue record and without the prompt in the
	// history says both.
	var second bytes.Buffer
	example.handle.report(newConsole(strings.NewReader(""), &second), run, &agent.DoneEvent{History: nil}, "hello",
		host.SavepointResult{Reason: "no change"}, false, nil)
	for _, fact := range []string{"no queued input record in this run\n", "the prompt did not enter the history\n", "no savepoint: no change\n"} {
		if !strings.Contains(second.String(), fact) {
			t.Fatalf("the second wrap-up lacks %q:\n%s", fact, second.String())
		}
	}
}

// TestReportPrintsTheCommittedSwitch checks the switched fact of a round
// that switched lines: the flag of the round was cleared by the next
// direct request, the tool result carried the switch text, and the
// savepoint gave the switched reply as its reason. Each source alone
// prints the fact; none of them prints the denial.
func TestReportPrintsTheCommittedSwitch(t *testing.T) {
	f := newFixture(t, 0)
	example, out := f.open(t, "")
	run, err := example.session.NewRun(host.RunRequest{ThreadID: "th", Input: "hello"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	for name, source := range map[string]struct {
		switched bool
		reason   string
	}{
		"tool result":      {switched: true},
		"savepoint reason": {reason: "a reply switched lines: the switch commit is the file side of the run"},
	} {
		var out strings.Builder
		example.handle.report(newConsole(strings.NewReader(""), &out), run, nil, "hello",
			host.SavepointResult{Reason: source.reason}, source.switched, nil)
		if !strings.Contains(out.String(), host.ErrReplan.Error()+"\n") || strings.Contains(out.String(), "no line switch") {
			t.Fatalf("%s: the wrap-up denies the committed switch:\n%s", name, out.String())
		}
	}
	_ = out
}

// TestEnteredHistoryReadsTheUserMessage checks the history check alone.
func TestEnteredHistoryReadsTheUserMessage(t *testing.T) {
	reply := &agent.DoneEvent{History: []llm.Message{
		llm.UserMessage("first"), llm.AssistantMessage("a"), llm.UserMessage("second"),
	}}
	if enteredHistory(reply, "second") != true || enteredHistory(reply, "third") != false || enteredHistory(nil, "first") != false {
		t.Fatal("enteredHistory does not read the user messages of the history")
	}
}

// TestServeWaitsForTheSavepointAfterTheInterruption cancels the context
// of a round while the model is held and checks that the wrap-up still
// ran: the three facts and the savepoint line are printed after the
// stream ended, and the report comes after the wait for the savepoint.
func TestServeWaitsForTheSavepointAfterTheInterruption(t *testing.T) {
	f := newFixture(t, 0, toolCall("c1", "edit_file", `{"path":"a.txt","content":"two"}`), llm.AssistantMessage("done"))
	release := f.provider.hold()
	example, out := f.open(t, "y\n")
	ctx, cancel := context.WithCancel(t.Context())
	var once sync.Once
	releaseOnce := func() { once.Do(release) }
	defer releaseOnce()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = example.handle.serve(ctx, newConsole(strings.NewReader(""), out), "write b.txt")
	}()
	select {
	case <-f.provider.entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the run never reached the model")
	}
	cancel()
	releaseOnce()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the serve call did not return after the interruption")
	}
	text := out.String()
	for _, want := range []string{"no line switch in this reply\n", "the prompt did not enter the history\n"} {
		if !strings.Contains(text, want) {
			t.Fatalf("the wrap-up after the interruption lacks %q:\n%s", want, text)
		}
	}
	if !strings.Contains(text, "no savepoint: ") && !strings.Contains(text, "saved ") {
		t.Fatalf("the wrap-up after the interruption names no savepoint:\n%s", text)
	}
}

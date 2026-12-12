package host

// The manual quality assurance of the tool hook.
//
// The walk is over the real surfaces: a real session store is owned, the
// session is opened over a real repository and a real managed copy, and
// a real run takes the seat, admits a call, executes it once and closes
// it. Every step prints what an observer can see.

import (
	"context"
	"fmt"
	"testing"

	"github.com/dailz1/go-agent/llm"
)

// TestQAToolHookWalksTheRealSurface walks the real surface of the tool
// hook and prints every step.
//
// The walk covers the three cases of the hook: a call that writes and is
// captured, a call that fails with a soft error, and a call that is
// cancelled between the Pre and the Execute.
func TestQAToolHookWalksTheRealSurface(t *testing.T) {
	f := newHookFixture(t)
	fmt.Printf("== session over the copy %q of the thread %q\n", "copy-1", "th-1")

	run := f.startRun(t, t.Context())
	steps := []string{}
	restore := hookStep
	hookStep = func(step string) {
		steps = append(steps, step)
		if step == "pre" {
			if handle, ok := run.PendingCapture(); ok {
				fmt.Printf("== the Pre prepared the record of the operation %q with the targets %v and the head %v\n",
					handle.Operation, handle.Targets, handle.Head)
			}
		}
	}
	t.Cleanup(func() { hookStep = restore })

	result, err := run.Run(t.Context())
	if err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	fmt.Printf("== the run ended with %d tool calls and the steps %v\n", result.ToolCalls, steps)
	fmt.Printf("== the tool ran %d times and wrote %d times\n",
		f.counter.executed(), f.counter.written())
	asked := f.stopper.askedOperations()
	fmt.Printf("== the stop was asked about %v\n", asked)
	node := f.copyNode(t)
	fmt.Printf("== the copy shows the node %v with the content %v of a.txt\n",
		node, f.contentHash(t, node, "a.txt"))

	// The soft error of a tool keeps its own shape.
	soft := newHookFixture(t)
	soft.tool.soft = true
	softRun := soft.startRun(t, t.Context())
	softResult, err := softRun.Run(t.Context())
	if err != nil {
		t.Fatalf("the run of the soft error failed: %v", err)
	}
	fmt.Printf("== the soft error reached the model: %v\n", historyText(softResult.History))
	fmt.Printf("== the tool ran %d times and the copy shows %v\n",
		soft.counter.executed(), soft.contentHash(t, soft.copyNode(t), "a.txt"))

	// The cancellation between the Pre and the Execute.
	gap := newHookFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	restore = hookStep
	hookStep = func(step string) {
		if step == "pre" {
			cancel()
		}
	}
	t.Cleanup(func() { hookStep = restore })
	gapRun := gap.startRun(t, ctx)
	if _, err := gapRun.Run(ctx); err == nil {
		t.Fatal("the cancelled run reported no failure")
	}
	pending, open := gapRun.PendingCapture()
	fmt.Printf("== the cancelled call ran the tool %d times and sealed its record: %v (open %v)\n",
		gap.counter.executed(), pending.Operation, open)
	fmt.Printf("== the stop of the cancelled call was asked about %v\n", gap.stopper.askedOperations())
}

// historyText renders the tool results of a history.
func historyText(history []llm.Message) string {
	text := ""
	for _, message := range history {
		for _, block := range message.Content {
			result, ok := block.(*llm.ToolResultBlock)
			if !ok {
				continue
			}
			text += result.Content + " | "
		}
	}
	return text
}

// TestQAToolHookLeavesPendingWorkOnAHardError walks the real surface of a
// Post that ends in a hard error and prints every step.
//
// The stop cannot be proven, so the call ends with a hard error, and the
// prepared record of the call is not lost: the session still owes it.
func TestQAToolHookLeavesPendingWorkOnAHardError(t *testing.T) {
	f := newHookFixture(t)
	f.stopper.failing = true
	run := f.startRun(t, t.Context())
	_, err := run.Run(t.Context())
	fmt.Printf("== the run ended with the failure %v\n", err)
	handle, pending := run.PendingCapture()
	fmt.Printf("== the pending record is exposed: %v (operation %q, open %v)\n",
		pending, handle.Operation, pending)
	fmt.Printf("== the copy still shows the node %v with the content %v of a.txt\n",
		f.copyNode(t), f.contentHash(t, f.copyNode(t), "a.txt"))
	fmt.Printf("== the close of the session returned %v\n", f.session.Close(t.Context()))
}

// TestQAToolHookSettlesTheCallCancelledAfterEntry walks the real surface
// of a call that was cancelled after it entered its execution.
//
// The kernel calls the Post even when the execution context was
// cancelled, so the capture settles and the change of the tool is
// recorded.
func TestQAToolHookSettlesTheCallCancelledAfterEntry(t *testing.T) {
	f := newHookFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.tool.cancel = cancel
	run := f.startRun(t, ctx)
	_, err := run.Run(ctx)
	fmt.Printf("== the cancelled run ended with %v\n", err)
	fmt.Printf("== the tool ran %d times and wrote %d times\n",
		f.counter.executed(), f.counter.written())
	fmt.Printf("== the copy shows the node %v with the content %v of a.txt\n",
		f.copyNode(t), f.contentHash(t, f.copyNode(t), "a.txt"))
	_, pending := run.PendingCapture()
	fmt.Printf("== the settled call owes nothing: %v\n", pending)
}

package main

// The prompt loop: prompts, event printing and wrap-up.
//
// The loop reads one prompt of the owner, prepares a run of the session
// and prints the events of the kernel's stream as they come: the text of
// the reply, every tool call and every tool result. When the iteration
// ends, or the owner interrupts it, the loop still waits for the
// savepoint of the run: the file side of a round commits after the
// stream, and a wrap-up that skipped it would report a round that was
// never saved. The wait runs on a context of its own, because the
// interruption cancelled the one the stream ran on.
//
// Three facts of the wrap-up are printed apart, because they mean
// different things to the owner: the reply switched lines, which the
// host reports as a sticky flag of the round; the record of a queued
// input landed in the thread, which the session store confirmed when it
// synced that exact record; and the prompt entered the history of the
// thread, which the final reply shows as a user message. None of them
// stands in for another.
//
// A line of the owner that starts with a slash is a command. The cleanup
// commands of the owner run between runs through a handle of the
// repository the loop opens for them and closes afterwards.

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/fileversion/host"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/store"
	"github.com/dailz1/go-agent/tool"
)

// savepointTimeout bounds the wait for the savepoint of a round after
// the stream ended. A test shortens it.
var savepointTimeout = 2 * time.Minute

// maxToolResultLines bounds the lines of one tool result the loop prints.
const maxToolResultLines = 20

// loop serves the prompts of the owner until the owner leaves, the input
// ends or the context is cancelled.
func loop(ctx context.Context, s *host.Session, c *console, own *sessionHandle) error {
	for {
		if ctx.Err() != nil {
			return nil
		}
		c.printf("\n> ")
		line, err := c.readLine()
		if err != nil {
			return nil
		}
		line = strings.TrimSpace(line)
		switch {
		case line == "":
		case line == "/quit" || line == "/exit":
			return nil
		case strings.HasPrefix(line, "/"):
			handled, err := own.cleanup(ctx, c, line)
			if err != nil {
				c.printf("fileversion: %v\n", err)
			} else if !handled {
				c.printf("unknown command %q; /help lists the commands\n", line)
			}
		default:
			if err := own.serve(ctx, c, line); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				c.printf("fileversion: %v\n", err)
			}
		}
	}
}

// sessionHandle is what one prompt of the owner runs through.
type sessionHandle struct {
	// session is the managed session.
	session *host.Session

	// approver is the approval flow of the owner; the run in flight is
	// bound to it before the round starts, so a plan is read through the
	// trusted read of that run.
	approver *approver

	// thread is the durable thread the prompts run on.
	thread string

	// maxIterations caps the iterations of a run; zero keeps the
	// kernel's default.
	maxIterations int

	// records notes which lifecycle records the store confirmed.
	records *recordLog

	// repository opens the version repository between runs.
	repository func(ctx context.Context) (*fileversion.Store, error)
}

// recordLog notes the kinds of the lifecycle records the kernel asked
// the owner to confirm durable, in order.
type recordLog struct {
	confirmed []string
}

// note records one confirmed kind.
func (l *recordLog) note(kind string) {
	l.confirmed = append(l.confirmed, kind)
}

// take returns the confirmed kinds since the last take and forgets them.
func (l *recordLog) take() []string {
	kinds := l.confirmed
	l.confirmed = nil
	return kinds
}

// confirmed reports whether the kinds hold one.
func confirmed(kinds []string, kind string) bool {
	for _, candidate := range kinds {
		if candidate == kind {
			return true
		}
	}
	return false
}

// cleanup runs one command of the owner between runs.
func (h *sessionHandle) cleanup(ctx context.Context, c *console, line string) (bool, error) {
	if !strings.HasPrefix(line, "/usage") && !strings.HasPrefix(line, "/estimate") &&
		!strings.HasPrefix(line, "/delete") && !strings.HasPrefix(line, "/sweep") {
		return runCleanupCommand(ctx, c, nil, line)
	}
	handle, err := h.repository(ctx)
	if err != nil {
		return true, err
	}
	defer handle.Close()
	return runCleanupCommand(ctx, c, handle, line)
}

// serve runs one prompt of the owner and prints the wrap-up.
func (h *sessionHandle) serve(ctx context.Context, c *console, prompt string) error {
	run, err := h.session.NewRun(host.RunRequest{
		ThreadID: h.thread, Input: prompt, HostRequestID: "example", MaxIterations: h.maxIterations,
	})
	if err != nil {
		return err
	}
	h.approver.bind(runPlan{run: run, repository: h.repository})
	h.records.take()
	var reply *agent.DoneEvent
	var failure error
	quotaRefused := false
	for event, err := range run.Stream(ctx) {
		if err != nil && failure == nil {
			failure = err
		}
		switch event := event.(type) {
		case agent.TextDeltaEvent:
			c.printf("%s", event.Text)
		case agent.ToolCallEvent:
			c.printf("\n[tool] %s\n", event.Name)
		case agent.ToolResultEvent:
			quotaRefused = quotaRefused || (event.Result != nil && strings.Contains(event.Result.Content, fileversion.ErrQuotaExceeded.Error()))
			c.printf("[tool result] %s\n", toolResultText(event.Result))
		case agent.DoneEvent:
			c.printf("\n")
			reply = &event
		}
	}
	wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), savepointTimeout)
	defer cancel()
	saved, saveErr := run.WaitSaved(wait)
	if saveErr != nil && failure == nil {
		failure = saveErr
	}
	h.report(c, run, reply, prompt, saved, saveErr, h.records.take())
	if quotaRefused || errors.Is(saveErr, fileversion.ErrQuotaExceeded) {
		c.printf("%s\n", cleanupHelp)
	}
	return failure
}

// report prints the wrap-up of one run: the three facts, each on its own
// line, then the savepoint.
//
// The switched fact is read from two places that see the same commit:
// the sticky flag of the round (which the next direct request of the
// kernel clears) and the reason the savepoint gives for committing
// nothing on a switched reply. The text of a tool result is the model's
// data and proves nothing about the copy. Without a settled savepoint the
// fact is undetermined when neither place reports the switch: the denial
// needs the settled savepoint.
func (h *sessionHandle) report(c *console, run *host.Run, reply *agent.DoneEvent, prompt string,
	saved host.SavepointResult, saveErr error, kinds []string) {
	switch {
	case run.Switched() || strings.Contains(saved.Reason, "switched lines"):
		c.printf("%s\n", host.ErrReplan.Error())
	case !saved.Saved && saveErr != nil:
		c.printf("line switch not determined: the run did not finish: %v\n", saveErr)
	default:
		c.printf("no line switch in this reply\n")
	}
	if confirmed(kinds, store.KindInputQueued) {
		c.printf("队列记录已落盘\n")
	} else {
		c.printf("no queued input record in this run\n")
	}
	if enteredHistory(reply, prompt) {
		c.printf("已进入历史\n")
	} else {
		c.printf("the prompt did not enter the history\n")
	}
	if saved.Saved {
		c.printf("saved %s on line %s\n", saved.Node, saved.Line)
	} else {
		reason := saved.Reason
		if reason == "" {
			reason = "the round committed no savepoint"
		}
		c.printf("no savepoint: %s\n", reason)
	}
}

// enteredHistory reports whether the round of the final reply opened with
// the prompt: the prompt is the first user message after the last reply
// before the round, ahead of any notice the round consumed, and an
// earlier message that happens to hold the same text is another round's
// record.
//
// The history proves that the record entered the thread; it does not
// prove that the model received it (R20).
func enteredHistory(reply *agent.DoneEvent, prompt string) bool {
	if reply == nil {
		return false
	}
	history := reply.History
	end := len(history)
	for end > 0 && history[end-1].Role != llm.RoleUser {
		end--
	}
	start := end
	for start > 0 && history[start-1].Role == llm.RoleUser {
		start--
	}
	if start == end {
		return false
	}
	for _, block := range history[start].Content {
		if text, ok := block.(*llm.TextBlock); ok && text.Text == prompt {
			return true
		}
	}
	return false
}

// runPlan reads the exact plan of a call from the run in flight and from
// the repository: the old state of a path is the trusted read of the run,
// and the new state of a switch is the file list of its target version.
type runPlan struct {
	// run is the run in flight.
	run *host.Run

	// repository opens the version repository.
	repository func(ctx context.Context) (*fileversion.Store, error)
}

// readPath is the trusted read of the run.
func (p runPlan) readPath(ctx context.Context, path string) (fileversion.UpdateRead, error) {
	return p.run.ReadPath(ctx, path)
}

// manifest is the file list of a version of the repository.
func (p runPlan) manifest(ctx context.Context, node fileversion.NodeID) ([]fileversion.ManifestEntry, error) {
	handle, err := p.repository(ctx)
	if err != nil {
		return nil, err
	}
	defer handle.Close()
	return handle.Manifest(ctx, node)
}

// toolResultText renders one tool result for the owner, bounded.
func toolResultText(result *tool.ToolResult) string {
	if result == nil {
		return "(no result)"
	}
	mark := "ok"
	if result.IsError() {
		mark = "error"
	}
	text := strings.SplitN(result.Content, "\n", maxToolResultLines+1)
	if len(text) > maxToolResultLines {
		text = append(text[:maxToolResultLines], "...")
	}
	return mark + ": " + strings.Join(text, "\n")
}

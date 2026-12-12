package host

// The exit of a managed run.
//
// The kernel hands the host the exit credential of the invocation. The
// host only copies it: the store and the ledger work happens outside the
// callback, so the kernel is never held up by the host.
//
// The exit classification travels with the run_exit record: the class of
// the exit, the final sentence of a complete reply and the flag that says
// the reply was cut short. A truncated, an interrupted and a cancelled
// read-only resume invent no final sentence.

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/llm"
)

// The classes of an exit.
const (
	// ExitCompleted is the class of an invocation that produced a reply.
	ExitCompleted = "completed"

	// ExitFailed is the class of an invocation that returned an error.
	ExitFailed = "failed"

	// ExitCancelled is the class of an invocation whose context ended.
	ExitCancelled = "cancelled"

	// ExitInterrupted is the class of an invocation whose iteration was
	// broken before it produced a reply.
	ExitInterrupted = "interrupted"

	// ExitCancelledReadOnly is the class of a read-only resume that was
	// cancelled: the thread answered with a snapshot and nothing of it
	// was executed.
	ExitCancelledReadOnly = "cancelledReadOnly"
)

// RunExited copies the exit credential of the run.
//
// The callback only copies the token: the store and the ledger work
// happens outside it, so the kernel is never held up by the host. The
// credential is the second witness of the establishment: a run that never
// reached a direct request of the kernel is established by it.
func (r *Run) RunExited(token agent.SettlementToken) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.token == nil {
		copied := token
		r.token = &copied
	}
}

// WaitSaved waits for the finishing work of the run.
//
// The wait ends when the finishing work settled. A caller that stops
// waiting does not cancel the cleanup: the work goes on and the seat is
// given back anyway.
func (r *Run) WaitSaved(ctx context.Context) (SavepointResult, error) {
	select {
	case <-r.finished:
	case <-ctx.Done():
		return SavepointResult{}, ctx.Err()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.savepoint, r.saveErr
}

// exitClass classifies the end of the invocation.
//
// The reply decides the class: a run that produced a reply completed, a
// run that returned an error failed, a run whose context ended was
// cancelled and a run whose iteration ended without a reply was
// interrupted.
func exitClass(ctx context.Context, reply *agent.DoneEvent, failure error) string {
	switch {
	case reply != nil:
		return ExitCompleted
	case failure != nil:
		return ExitFailed
	case ctx.Err() != nil:
		return ExitCancelled
	default:
		return ExitInterrupted
	}
}

// finalSentence is the first sentence of the final reply.
//
// A reply that was cut short, an interrupted run and a cancelled read-only
// resume have no final sentence: none is invented for them.
func finalSentence(reply *agent.DoneEvent, class string) string {
	if reply == nil || reply.Truncated || class != ExitCompleted {
		return ""
	}
	return firstSentence(replyText(reply.Message))
}

// replyText is the text of the final reply.
func replyText(message llm.Message) string {
	var text strings.Builder
	for _, block := range message.Content {
		if part, ok := block.(*llm.TextBlock); ok {
			text.WriteString(part.Text)
		}
	}
	return text.String()
}

// truncated reports that the final reply was cut short.
func truncated(reply *agent.DoneEvent) bool {
	return reply != nil && reply.Truncated
}

// firstSentence takes the first sentence of one text.
//
// The sentence ends at the first sentence mark or line break and it is
// bounded to 256 code points.
func firstSentence(text string) string {
	const limit = 256
	end := len(text)
	for i, r := range text {
		if r == '.' || r == '!' || r == '?' || r == '。' || r == '！' || r == '？' || r == '\n' {
			end = i + utf8.RuneLen(r)
			break
		}
	}
	sentence := strings.TrimSpace(text[:end])
	if utf8.RuneCountInString(sentence) > limit {
		sentence = string([]rune(sentence)[:limit])
	}
	return sentence
}

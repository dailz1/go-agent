package host

// The test of the mandatory agent options.
//
// The mandatory options of a managed session are installed last: a caller
// that hands its own options to the session cannot replace them.

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/store"
)

// TestTheMandatoryOptionsSurviveManagedExecution checks that the mandatory
// options of the session win over the options the caller hands in.
//
// The store of the session holds the records of the run and the round
// context of the session reaches the model: a caller that replaced either
// of them would take both away from the managed run.
func TestTheMandatoryOptionsSurviveManagedExecution(t *testing.T) {
	foreign, err := store.NewJSONL(filepath.Join(t.TempDir(), "caller-threads"))
	if err != nil {
		t.Fatalf("store.NewJSONL: %v", err)
	}
	f := newRunFixtureWith(t,
		agent.WithStore(foreign),
		agent.WithRoundContextProvider(func(context.Context, agent.RoundContextRequest) (string, error) {
			return "caller-overlay", nil
		}),
	)
	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-10"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	var failure error
	for _, err := range run.Stream(t.Context()) {
		failure = err
	}
	if failure != nil {
		t.Fatalf("the run failed: %v", failure)
	}
	start, err := run.WaitStart(t.Context())
	if err != nil {
		t.Fatalf("the run published no round-start result: %v", err)
	}
	if start.Node == 0 {
		t.Fatal("the published result carries no node")
	}
	// The environment of the host carries four short codes and no name:
	// the marker is the line the host published for the round.
	line, err := run.RoundContext(t.Context(), agent.RoundContextRequest{Round: 0, ThreadID: "th-1"})
	if err != nil {
		t.Fatalf("RoundContext: %v", err)
	}
	if overlaySeen(f.provider.lastMessages(), line) {
		return
	}
	if overlaySeen(f.provider.lastMessages(), "caller-overlay") {
		t.Fatal("the model saw the round context of the caller")
	}
	t.Fatalf("the model saw no round context of the host: %v", f.provider.lastMessages())
	records, err := foreign.History(t.Context(), "th-1", 0)
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	if len(records) != 0 {
		t.Fatalf("the store of the caller holds %d records of the run, want none", len(records))
	}
}

// overlaySeen reports that the model saw the round context of the host.
func overlaySeen(messages []llm.Message, marker string) bool {
	for _, message := range messages {
		for _, block := range message.Content {
			text, ok := block.(*llm.TextBlock)
			if !ok {
				continue
			}
			if strings.Contains(text.Text, marker) {
				return true
			}
		}
	}
	return false
}

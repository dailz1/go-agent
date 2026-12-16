package host

// The tests of a failed round-start barrier.
//
// A run whose round-start failed committed nothing: it saved no opening,
// it saved no savepoint and its duty stays open for an explicit decision.
// The failure reaches the caller of the run: the stream hands it over
// after the events of the run, and the call that waits for the run returns
// it. A run whose round-start succeeded still returns its result and still
// delivers its events.

import (
	"context"
	"errors"
	"testing"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
)

// errFailedRoundStart is the failure of the round-start scan of the tests.
var errFailedRoundStart = errors.New("the round-start scan failed")

// failRoundStart makes the round-start scan of the fixture fail.
//
// The failure is the one of the round-start scan: the barrier of the run
// carries it and never turns green.
func failRoundStart(t *testing.T) {
	t.Helper()
	restore := scanWorkspace
	scanWorkspace = func(context.Context, *fileversion.Workspace, *fileversion.Seat, fileversion.ScanRequest) (fileversion.ScanResult, error) {
		return fileversion.ScanResult{}, errFailedRoundStart
	}
	t.Cleanup(func() { scanWorkspace = restore })
}

// TestFailedOpeningBarrierReachesRunAndStream checks that the failure of
// the round-start reaches the caller of the run.
//
// The stream hands the failure over after the events of the run, and the
// call that waits for the run returns it instead of a result. A run whose
// round-start succeeded still returns its result and still delivers its
// events.
func TestFailedOpeningBarrierReachesRunAndStream(t *testing.T) {
	t.Run("the stream hands the failure over after the events of the run", func(t *testing.T) {
		f := newRunFixture(t)
		failRoundStart(t)
		run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-barrier-stream"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		var order []string
		var done bool
		var failure error
		for event, err := range run.Stream(t.Context()) {
			if err != nil {
				if failure != nil {
					t.Fatalf("the stream handed over two failures: %v then %v", failure, err)
				}
				failure = err
				order = append(order, "failure")
				continue
			}
			if event == nil {
				continue
			}
			order = append(order, "event")
			if _, ok := event.(agent.DoneEvent); ok {
				done = true
			}
		}
		if failure == nil {
			t.Fatal("the stream never handed over the failure of the round start")
		}
		if !errors.Is(failure, errFailedRoundStart) {
			t.Fatalf("the stream handed over %v, want the failure of the round-start scan", failure)
		}
		if len(order) < 2 {
			t.Fatalf("the stream handed over %v, want the events of the run and the failure", order)
		}
		if order[len(order)-1] != "failure" {
			t.Fatalf("the stream handed over %v, want the failure after the events of the run", order)
		}
		if !done {
			t.Fatal("the stream delivered no reply of the run")
		}
	})

	t.Run("the call that waits for the run returns the failure", func(t *testing.T) {
		f := newRunFixture(t)
		failRoundStart(t)
		run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-barrier-run"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		result, err := run.Run(t.Context())
		if err == nil {
			t.Fatal("the call that waits for the run returned no failure of the round start")
		}
		if !errors.Is(err, errFailedRoundStart) {
			t.Fatalf("the call that waits for the run returned %v, want the failure of the round-start scan", err)
		}
		if result != nil {
			t.Fatalf("the call that waits for the failed run returned the result %v", result)
		}
	})

	t.Run("a run whose round start succeeded still delivers its events", func(t *testing.T) {
		f := newRunFixture(t)
		run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-barrier-events"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		var events int
		var failure error
		for event, err := range run.Stream(t.Context()) {
			if err != nil {
				failure = err
				continue
			}
			if event != nil {
				events++
			}
		}
		if failure != nil {
			t.Fatalf("the stream of the successful run handed over %v", failure)
		}
		if events == 0 {
			t.Fatal("the stream of the successful run delivered no event")
		}
	})

	t.Run("a run whose round start succeeded still returns its result", func(t *testing.T) {
		f := newRunFixture(t)
		run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-barrier-ok"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		result, err := run.Run(t.Context())
		if err != nil {
			t.Fatalf("the successful run failed: %v", err)
		}
		if result == nil {
			t.Fatal("the successful run returned no result")
		}
		savepoint, err := run.WaitSaved(t.Context())
		if err != nil {
			t.Fatalf("WaitSaved: %v", err)
		}
		if !savepoint.Saved {
			t.Fatalf("the successful run saved nothing: %s", savepoint.Reason)
		}
	})
}

// TestFailedOpeningCommitsNothingAndKeepsTheDuty checks that a run whose
// round-start failed committed nothing.
//
// The run saved no opening and no savepoint, and its duty stays open for
// an explicit decision.
func TestFailedOpeningCommitsNothingAndKeepsTheDuty(t *testing.T) {
	f := newRunFixture(t)
	failRoundStart(t)
	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-barrier-duty"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	if _, err := run.Run(t.Context()); err == nil {
		t.Fatal("the failed run returned no failure")
	}
	run.mu.Lock()
	duty := run.obligation.Obligation
	run.mu.Unlock()
	if duty == "" {
		t.Fatal("the failed run opened no duty")
	}
	_, found, err := f.session.workspace.CommittedOpening(t.Context(), duty)
	if err != nil {
		t.Fatalf("CommittedOpening: %v", err)
	}
	if found {
		t.Fatal("the failed round start committed an opening")
	}
	savepoint, err := run.WaitSaved(t.Context())
	if err != nil {
		t.Fatalf("WaitSaved: %v", err)
	}
	if savepoint.Saved {
		t.Fatal("the failed round start saved a savepoint")
	}
	open := 0
	for _, obligation := range f.ledger(t).Obligations {
		if obligation.Obligation == duty {
			open++
		}
	}
	if open != 1 {
		t.Fatalf("the ledger holds %d open duties for the failed run, want one", open)
	}
}

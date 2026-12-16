package host

// The tests of the managed run.
//
// The run is exercised on the real surface: the seat, the binding check,
// the duty, the round-start scan and the savepoint are all observed.

import (
	"context"
	"errors"
	"testing"

	"github.com/dailz1/go-agent/fileversion"
)

// TestLazyAndUnestablishedHaveNoSavePoints checks that a lazy run takes
// nothing and that an unestablished run leaves no save point.
func TestLazyAndUnestablishedHaveNoSavePoints(t *testing.T) {
	t.Run("a stream takes no seat before the iteration", func(t *testing.T) {
		f := newRunFixture(t)
		run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-1"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		_ = run.Stream(t.Context())
		if duties := f.ledger(t).Obligations; len(duties) != 0 {
			t.Fatalf("the lazy stream opened %d duties, want none", len(duties))
		}
		seat, err := f.session.workspace.Acquire(t.Context(), fileversion.AdmissionRequest{
			CopyID: "copy-1", Thread: f.session.threadRef(), Mode: "write",
		})
		if err != nil {
			t.Fatalf("the lazy stream holds the seat of the copy: %v", err)
		}
		if err := seat.Release(t.Context()); err != nil {
			t.Fatalf("Release: %v", err)
		}
		if head := f.head(t); head != f.node {
			t.Fatalf("the lazy stream moved the head to %v, want %v", head, f.node)
		}
	})

	t.Run("a failed setup publishes no scan", func(t *testing.T) {
		f := newRunFixture(t)
		f.moveCopy(t)
		run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-2"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		var failure error
		for _, err := range run.Stream(t.Context()) {
			failure = err
		}
		if failure == nil {
			t.Fatal("the run with a stale expectation succeeded")
		}
		if head := f.head(t); head != f.node {
			t.Fatalf("the failed setup moved the head to %v, want %v", head, f.node)
		}
		if duties := f.ledger(t).Obligations; len(duties) != 0 {
			t.Fatalf("the failed setup left %d duties open, want none", len(duties))
		}
		if _, err := run.WaitStart(t.Context()); err == nil {
			t.Fatal("the failed setup published a round-start result")
		}
	})

	t.Run("a read-only cancelled resume saves nothing", func(t *testing.T) {
		f := newRunFixture(t)
		f.settleThread(t)
		result, err := f.session.ResumeThread(t.Context(), "th-1")
		if err != nil {
			t.Fatalf("ResumeThread: %v", err)
		}
		if !result.Cancelled {
			t.Fatal("the resume of a settled thread is not a cancelled snapshot")
		}
		if head := f.head(t); head != f.node {
			t.Fatalf("the cancelled resume moved the head to %v, want %v", head, f.node)
		}
		if duties := f.ledger(t).Obligations; len(duties) != 0 {
			t.Fatalf("the cancelled resume left %d duties open, want none", len(duties))
		}
	})
}

// TestEstablishmentWithoutRunStartHook checks that a run without a direct
// request and without an exit credential is never established.
func TestEstablishmentWithoutRunStartHook(t *testing.T) {
	f := newRunFixture(t)
	// The thread is busy: the kernel never opens the session of the run,
	// so neither the round context nor the exit callback arrives.
	f.holdThread(t)
	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-3"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	var failure error
	for _, err := range run.Stream(t.Context()) {
		failure = err
	}
	if failure == nil {
		t.Fatal("the run on a busy thread succeeded")
	}
	if run.establishedNow() {
		t.Fatal("the run without a witness was established")
	}
	if _, err := run.WaitStart(t.Context()); err == nil {
		t.Fatal("the run without a witness published a round-start result")
	} else if !errors.Is(err, ErrStartScanFailed) {
		t.Fatalf("the run without a witness failed with %v, want ErrStartScanFailed", err)
	}
	savepoint, err := run.WaitSaved(t.Context())
	if err != nil {
		t.Fatalf("WaitSaved: %v", err)
	}
	if savepoint.Saved {
		t.Fatalf("the run without a witness committed the savepoint %v", savepoint.Node)
	}
	if head := f.head(t); head != f.node {
		t.Fatalf("the run without a witness moved the head to %v, want %v", head, f.node)
	}
	if duties := f.ledger(t).Obligations; len(duties) != 0 {
		t.Fatalf("the run without a witness left %d duties open, want none", len(duties))
	}
}

// TestRunWaitsForTheFileSavePoint checks that the run waits for the
// finishing work and that a stopped waiter does not cancel it.
//
// The savepoint of a run is the pair of the round: the opening the run
// published and the round-end node the independent end-of-round scan
// committed. The two are the same node only when the round changed
// nothing.
func TestRunWaitsForTheFileSavePoint(t *testing.T) {
	f := newRunFixture(t)
	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-4"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	result, err := run.Run(t.Context())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.ThreadID != "th-1" {
		t.Fatalf("the run reported the thread %q, want th-1", result.ThreadID)
	}
	savepoint, err := run.WaitSaved(t.Context())
	if err != nil {
		t.Fatalf("WaitSaved: %v", err)
	}
	if !savepoint.Saved {
		t.Fatalf("the run committed no savepoint: %s", savepoint.Reason)
	}
	start, err := run.WaitStart(t.Context())
	if err != nil {
		t.Fatalf("WaitStart: %v", err)
	}
	if savepoint.Opening != start.Node {
		t.Fatalf("the savepoint is paired with the node %v, the round start published %v",
			savepoint.Opening, start.Node)
	}
	if savepoint.Node == 0 {
		t.Fatal("the savepoint names no node")
	}
	if savepoint.Line != start.Line {
		t.Fatalf("the savepoint is on the line %v, the round start on the line %v",
			savepoint.Line, start.Line)
	}
}

// TestACancelledRunStillFinishesItsDuty checks that a caller that stops
// waiting does not cancel the finishing work of the run.
//
// The cancelled run finishes its duty like every other run: the round is
// saved, the duty is closed and the seat is given back.
func TestACancelledRunStillFinishesItsDuty(t *testing.T) {
	f := newRunFixture(t)
	f.provider.gate = make(chan struct{})
	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-6"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range run.Stream(ctx) {
		}
	}()
	<-f.provider.entered
	cancel()
	<-done
	if duties := f.ledger(t).Obligations; len(duties) != 0 {
		t.Fatalf("the ledger holds %d open duties, want none", len(duties))
	}
	savepoint, err := run.WaitSaved(t.Context())
	if err != nil {
		t.Fatalf("WaitSaved: %v", err)
	}
	if !savepoint.Saved {
		t.Fatalf("the cancelled run committed no savepoint: %s", savepoint.Reason)
	}
	seat, err := f.session.workspace.Acquire(t.Context(), fileversion.AdmissionRequest{
		CopyID: "copy-1", Thread: f.session.threadRef(), Mode: "write",
	})
	if err != nil {
		t.Fatalf("the cancelled run still holds the seat of the copy: %v", err)
	}
	if err := seat.Release(t.Context()); err != nil {
		t.Fatalf("Release: %v", err)
	}
}

// TestTheRunIsOneShot checks that a run is executed once.
func TestTheRunIsOneShot(t *testing.T) {
	f := newRunFixture(t)
	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-5"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	for range run.Stream(t.Context()) {
	}
	var failure error
	for _, err := range run.Stream(t.Context()) {
		failure = err
	}
	if !errors.Is(failure, ErrRunAlreadyStarted) {
		t.Fatalf("the second execution returned %v, want ErrRunAlreadyStarted", failure)
	}
}

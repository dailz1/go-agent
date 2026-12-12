package host

// The manual quality assurance of the managed run.
//
// The walk is over the real surfaces: a real session store is owned, the
// session is opened over a real repository and a real managed copy, and a
// real run takes the seat, checks the binding, syncs the duty, scans the
// managed root beside the model call and publishes the round-start result.

import (
	"context"
	"testing"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
)

// TestQAManagedRunWalksTheRealSurface walks the real surface of the
// managed run and prints every step.
func TestQAManagedRunWalksTheRealSurface(t *testing.T) {
	f := newRunFixture(t)
	t.Logf("QA: the session store %q is owned and the copy %q is registered and bound",
		f.owned.Namespace, f.session.copyID)

	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "qa-1"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	t.Log("QA: the run is prepared: no seat is held and nothing is written")

	stream := run.Stream(t.Context())
	t.Log("QA: the iterator is built, the iteration has not started yet")

	var events int
	for event, err := range stream {
		if err != nil {
			t.Fatalf("the run failed: %v", err)
		}
		if _, ok := event.(agent.DoneEvent); ok {
			events++
		}
	}
	t.Logf("QA: the iteration ended after %d done events", events)

	start, err := run.WaitStart(t.Context())
	if err != nil {
		t.Fatalf("WaitStart: %v", err)
	}
	t.Logf("QA: the shared round-start result is the node %v on the line %v, the window %v, the edits %v",
		start.Node, start.Line, start.Window, start.Manual)

	savepoint, err := run.WaitSaved(t.Context())
	if err != nil {
		t.Fatalf("WaitSaved: %v", err)
	}
	t.Logf("QA: the file savepoint is the node %v on the line %v", savepoint.Node, savepoint.Line)

	ledger := f.ledger(t)
	t.Logf("QA: the ledger holds %d duties, %d conflicts and %d pending operations",
		len(ledger.Obligations), len(ledger.Conflicts), len(ledger.Pending))
	for _, duty := range ledger.Obligations {
		t.Logf("QA: the duty %q is held by %q at the epoch %d", duty.Obligation, duty.Owner.HolderID, duty.Owner.ClaimEpoch)
	}
	t.Logf("QA: the model was called %d times and the head of the line is %v", f.provider.callCount(), f.head(t))
}

// TestQATakeoverReusesTheCommittedOpening walks the real surface of the
// takeover and prints every step.
//
// The dead holder committed the opening of its duty; the successor takes
// the duty over, publishes that opening and scans the managed root no
// second time.
func TestQATakeoverReusesTheCommittedOpening(t *testing.T) {
	f := newRunFixture(t)
	writeRunFile(t, f.work, "b.txt", "manual")
	committed := deadOpening(t, f)
	t.Logf("QA: the dead holder committed the opening node %v on the line %v",
		committed.Node, committed.Line)

	scans := 0
	restore := scanWorkspace
	scanWorkspace = func(ctx context.Context, w *fileversion.Workspace, seat *fileversion.Seat, req fileversion.ScanRequest) (fileversion.ScanResult, error) {
		scans++
		return restore(ctx, w, seat, req)
	}
	t.Cleanup(func() { scanWorkspace = restore })

	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "qa-2"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	t.Log("QA: the successor is prepared: no seat is held and nothing is written")
	for range run.Stream(t.Context()) {
	}
	t.Logf("QA: the successor scanned the managed root %d times", scans)

	start, err := run.WaitStart(t.Context())
	if err != nil {
		t.Fatalf("WaitStart: %v", err)
	}
	t.Logf("QA: the shared round-start result is the node %v on the line %v, the window %v, the edits %v",
		start.Node, start.Line, start.Window, start.Manual)
	savepoint, err := run.WaitSaved(t.Context())
	if err != nil {
		t.Fatalf("WaitSaved: %v", err)
	}
	t.Logf("QA: the file savepoint is the node %v on the line %v", savepoint.Node, savepoint.Line)
	for _, duty := range f.ledger(t).Obligations {
		t.Logf("QA: the duty %q is held by %q at the epoch %d", duty.Obligation, duty.Owner.HolderID, duty.Owner.ClaimEpoch)
	}
	t.Logf("QA: the model was called %d times and the head of the line is %v", f.provider.callCount(), f.head(t))
}

package host

// The tests of the reuse of a committed opening.
//
// A host that takes a duty over continues it: the opening the dead holder
// committed is the opening of the duty. The successor publishes that
// opening, scans the managed root no second time and reaches its save
// point.

import (
	"context"
	"slices"
	"testing"

	"github.com/dailz1/go-agent/fileversion"
)

// TestAdoptedDutyReusesCommittedOpening checks that a successor of a duty
// whose opening the dead holder committed publishes that opening.
func TestAdoptedDutyReusesCommittedOpening(t *testing.T) {
	f := newRunFixture(t)
	// A manual edit outside the agent: the opening of the dead holder
	// finds it.
	writeRunFile(t, f.work, "b.txt", "manual")
	committed := deadOpening(t, f)

	scans := 0
	restore := scanWorkspace
	scanWorkspace = func(ctx context.Context, w *fileversion.Workspace, s *fileversion.Seat, req fileversion.ScanRequest) (fileversion.ScanResult, error) {
		scans++
		return restore(ctx, w, s, req)
	}
	t.Cleanup(func() { scanWorkspace = restore })

	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-9"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	var failure error
	for _, err := range run.Stream(t.Context()) {
		failure = err
	}
	if failure != nil {
		t.Fatalf("the successor run failed: %v", failure)
	}
	if scans != 0 {
		t.Fatalf("the successor scanned the managed root %d times, want none", scans)
	}
	start, err := run.WaitStart(t.Context())
	if err != nil {
		t.Fatalf("the successor published no round-start result: %v", err)
	}
	if start.Node != committed.Node {
		t.Fatalf("the successor published the node %v, want the committed %v", start.Node, committed.Node)
	}
	if !slices.Contains(start.Manual, "b.txt") {
		t.Fatalf("the reused opening lost the edits of the scan: %v", start.Manual)
	}
	savepoint, err := run.WaitSaved(t.Context())
	if err != nil {
		t.Fatalf("WaitSaved: %v", err)
	}
	if !savepoint.Saved {
		t.Fatalf("the successor committed no savepoint: %s", savepoint.Reason)
	}
	if savepoint.Node != committed.Node {
		t.Fatalf("the savepoint of the successor is the node %v, want the committed %v",
			savepoint.Node, committed.Node)
	}
}

// TestATakeoverWithoutAnEstablishedInvocationPublishesNothing checks that
// a successor that never enters the session publishes no round-start
// result, even when the duty it takes over committed its opening already.
func TestATakeoverWithoutAnEstablishedInvocationPublishesNothing(t *testing.T) {
	f := newRunFixture(t)
	// The thread is busy: the kernel never opens the session of the run,
	// so neither the round context nor the exit callback arrives.
	f.holdThread(t)
	deadOpening(t, f)

	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-11"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	var failure error
	for _, err := range run.Stream(t.Context()) {
		failure = err
	}
	if failure == nil {
		t.Fatal("the successor on a busy thread succeeded")
	}
	if _, err := run.WaitStart(t.Context()); err == nil {
		t.Fatal("the successor published a round-start result without entering the session")
	}
	savepoint, err := run.WaitSaved(t.Context())
	if err != nil {
		t.Fatalf("WaitSaved: %v", err)
	}
	if savepoint.Saved {
		t.Fatalf("the successor committed the savepoint %v", savepoint.Node)
	}
}

// deadOpening commits the opening of a duty whose holder is gone.
//
// The duty is opened, established and its opening is committed on the line.
// The holder gives the seat back and records no end of the duty, so the
// next host takes the duty over.
func deadOpening(t *testing.T, f *runFixture) fileversion.ScanResultOut {
	t.Helper()
	seat, err := f.session.workspace.Acquire(t.Context(), fileversion.AdmissionRequest{
		CopyID: "copy-1", Thread: f.session.threadRef(), Mode: "write",
	})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	state, err := f.session.copyState(t.Context())
	if err != nil {
		t.Fatalf("copyState: %v", err)
	}
	base, err := f.session.admittedVersion(t.Context())
	if err != nil {
		t.Fatalf("admittedVersion: %v", err)
	}
	owner := fileversion.Owner{HolderID: "holder-dead", ClaimEpoch: 1}
	duty, err := f.session.workspace.BeginRun(t.Context(), fileversion.RunObligationRequest{
		Operation: "ob:committed", Seat: seat, Obligation: "ob:committed",
		Thread: f.session.threadRef(), Copy: state, Version: base,
		Owner: owner, Mode: "managed", ThreadHead: base,
		PrepareOp: "ob:committed:opening", SaveOp: "ob:committed:save",
	})
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if _, err := f.session.workspace.RecordExecution(t.Context(), fileversion.ExecutionRecord{
		Operation: "ob:committed:established", Obligation: duty.Obligation,
		Kind: "established", Owner: owner, Start: duty.Start,
		Witness: "directRequest", KernelRunID: "run-dead",
	}); err != nil {
		t.Fatalf("RecordExecution: %v", err)
	}
	scanned, err := f.session.workspace.FullScan(t.Context(), seat, fileversion.ScanRequest{
		Occasion: fileversion.ScanOpening, Base: base, Never: f.session.neverPaths(),
	})
	if err != nil {
		t.Fatalf("FullScan: %v", err)
	}
	out, err := f.session.workspace.CommitScan(t.Context(), fileversion.ScanCommitRequest{
		Seat: seat, Occasion: fileversion.ScanOpening,
		ScanOp: fileversion.OpeningOperation(duty.Obligation),
		NodeOp: "ob:committed:node", Obligation: &duty.Obligation, Phase: "opening",
		Copy: state, Base: base, ExpectedHead: base.NodeID, Generation: state.Generation,
		Scope: scanned.Scope, Result: scanned,
	})
	if err != nil {
		t.Fatalf("CommitScan: %v", err)
	}
	if err := seat.Release(t.Context()); err != nil {
		t.Fatalf("Release: %v", err)
	}
	return out
}

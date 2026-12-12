package host

// The tests of the finishing work of a managed run.
//
// The finishing work joins the invocation, the round-start worker and the
// real writers, commits the opening, runs the independent end-of-round
// scan and writes the savepoint. Nothing is released before that.

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/dailz1/go-agent/fileversion"
)

// awaitSignal waits for a signal of the test with a bound.
//
// The wait ends when the signal arrives: a signal that never arrives is a
// failure of the run, not a hang of the test.
func awaitSignal(t *testing.T, signal <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(30 * time.Second):
		t.Fatalf("the %s never arrived", what)
	}
}

// TestTextOnlyCancelAndBreakCommitOpeningThenEnd checks the order of the
// finishing work of a text-only round.
//
// The opening of the round is committed even when the caller cancels the
// round start, the seat is not given back at Done or at the break, and
// the end-of-round scan never stands in for the round-start scan.
func TestTextOnlyCancelAndBreakCommitOpeningThenEnd(t *testing.T) {
	t.Run("a cancelled round start still commits the opening", func(t *testing.T) {
		f := newRunFixture(t)
		entered := make(chan struct{})
		release := make(chan struct{})
		restore := scanWorkspace
		scanWorkspace = func(ctx context.Context, w *fileversion.Workspace, seat *fileversion.Seat, req fileversion.ScanRequest) (fileversion.ScanResult, error) {
			result, err := restore(ctx, w, seat, req)
			close(entered)
			<-release
			return result, err
		}
		t.Cleanup(func() { scanWorkspace = restore })
		ctx, cancel := context.WithCancel(t.Context())
		run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-cancel"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			for range run.Stream(ctx) {
			}
		}()
		<-entered
		cancel()
		close(release)
		awaitSignal(t, done, "the cancelled run")
		savepoint, err := run.WaitSaved(context.WithoutCancel(t.Context()))
		if err != nil {
			t.Fatalf("WaitSaved: %v", err)
		}
		if !savepoint.Saved {
			t.Fatalf("the cancelled round start committed no savepoint: %s", savepoint.Reason)
		}
		run.mu.Lock()
		duty := run.obligation.Obligation
		run.mu.Unlock()
		opening, found, err := f.session.workspace.CommittedOpening(t.Context(), duty)
		if err != nil {
			t.Fatalf("CommittedOpening: %v", err)
		}
		if !found {
			t.Fatal("the cancelled round start committed no opening")
		}
		if opening.Node != savepoint.Opening {
			t.Fatalf("the committed opening is the node %v, the savepoint is paired with %v",
				opening.Node, savepoint.Opening)
		}
	})

	t.Run("the seat is not given back at the break", func(t *testing.T) {
		f := newRunFixture(t)
		entered := make(chan struct{})
		release := make(chan struct{})
		restore := scanWorkspace
		scanWorkspace = func(ctx context.Context, w *fileversion.Workspace, seat *fileversion.Seat, req fileversion.ScanRequest) (fileversion.ScanResult, error) {
			close(entered)
			<-release
			return restore(ctx, w, seat, req)
		}
		t.Cleanup(func() { scanWorkspace = restore })
		run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-break"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			for range run.Stream(t.Context()) {
				break
			}
		}()
		awaitSignal(t, entered, "the round-start scan")
		awaitSignal(t, run.establishedCh, "the establishment of the run")
		awaitSignal(t, run.over, "the finishing work of the run")
		// The round is not saved yet, so the seat of the run is still
		// held: the seat is given back only after the round is saved.
		seat, err := f.session.workspace.Acquire(t.Context(), fileversion.AdmissionRequest{
			CopyID: "copy-1", Thread: f.session.threadRef(), Mode: "write",
		})
		if err == nil {
			_ = seat.Release(t.Context())
			close(release)
			t.Fatal("the seat was given back at the break")
		}
		close(release)
		awaitSignal(t, done, "the run")
		if _, err := run.WaitSaved(t.Context()); err != nil {
			t.Fatalf("WaitSaved: %v", err)
		}
		seat, err = f.session.workspace.Acquire(t.Context(), fileversion.AdmissionRequest{
			CopyID: "copy-1", Thread: f.session.threadRef(), Mode: "write",
		})
		if err != nil {
			t.Fatalf("the seat was not given back: %v", err)
		}
		if err := seat.Release(t.Context()); err != nil {
			t.Fatalf("Release: %v", err)
		}
	})

	t.Run("the end scan does not stand in for the round start", func(t *testing.T) {
		f := newRunFixture(t)
		// The round start sees the file the user left behind.
		writeRunFile(t, f.work, "b.txt", "manual")
		entered := make(chan struct{})
		release := make(chan struct{})
		restore := scanEndWorkspace
		scanEndWorkspace = func(ctx context.Context, w *fileversion.Workspace, seat *fileversion.Seat, req fileversion.ScanRequest) (fileversion.ScanResult, error) {
			close(entered)
			<-release
			return restore(ctx, w, seat, req)
		}
		t.Cleanup(func() { scanEndWorkspace = restore })
		run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-pair"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			for range run.Stream(t.Context()) {
			}
		}()
		awaitSignal(t, entered, "the end-of-round scan")
		// The managed root changes while the end scan waits.
		writeRunFile(t, f.work, "c.txt", "later")
		close(release)
		awaitSignal(t, done, "the run")
		start, err := run.WaitStart(t.Context())
		if err != nil {
			t.Fatalf("WaitStart: %v", err)
		}
		savepoint, err := run.WaitSaved(t.Context())
		if err != nil {
			t.Fatalf("WaitSaved: %v", err)
		}
		if !savepoint.Saved {
			t.Fatalf("the run committed no savepoint: %s", savepoint.Reason)
		}
		if savepoint.Opening != start.Node {
			t.Fatalf("the savepoint is paired with the node %v, the round start published %v",
				savepoint.Opening, start.Node)
		}
		if savepoint.Node == start.Node {
			t.Fatal("the end-of-round scan stood in for the round-start scan")
		}
	})
}

// TestReleaseOnlyAfterWritersJoined checks that the seat is given back
// only after the real writers of the run are joined.
//
// A call that was admitted and then cancelled leaves its prepared record
// behind. The finishing work settles that record before the round is
// saved and before the seat is given back.
func TestReleaseOnlyAfterWritersJoined(t *testing.T) {
	f := newHookFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	restore := hookStep
	hookStep = func(step string) {
		if step == "pre" {
			cancel()
		}
	}
	t.Cleanup(func() { hookStep = restore })
	entered := make(chan struct{})
	release := make(chan struct{})
	restoreEnd := scanEndWorkspace
	scanEndWorkspace = func(ctx context.Context, w *fileversion.Workspace, seat *fileversion.Seat, req fileversion.ScanRequest) (fileversion.ScanResult, error) {
		close(entered)
		<-release
		return restoreEnd(ctx, w, seat, req)
	}
	t.Cleanup(func() { scanEndWorkspace = restoreEnd })
	run := f.startRun(t, ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range run.Stream(ctx) {
		}
	}()
	awaitSignal(t, entered, "the end-of-round scan")
	// The prepared record of the cancelled call is settled: the run owes
	// nothing while it finishes its round.
	if _, pending := run.PendingCapture(); pending {
		t.Fatal("the run still owes the prepared record of the cancelled call")
	}
	// The seat is still held: the round is not saved yet.
	seat, err := f.session.workspace.Acquire(t.Context(), fileversion.AdmissionRequest{
		CopyID: "copy-1", Thread: f.session.threadRef(), Mode: "write",
	})
	if err == nil {
		_ = seat.Release(t.Context())
		t.Fatal("the seat was given back before the round was saved")
	}
	close(release)
	awaitSignal(t, done, "the run")
	if _, err := run.WaitSaved(t.Context()); err != nil {
		t.Fatalf("WaitSaved: %v", err)
	}
	if _, pending := run.PendingCapture(); pending {
		t.Fatal("the finished run still owes the prepared record of the cancelled call")
	}
	seat, err = f.session.workspace.Acquire(t.Context(), fileversion.AdmissionRequest{
		CopyID: "copy-1", Thread: f.session.threadRef(), Mode: "write",
	})
	if err != nil {
		t.Fatalf("the seat was not given back: %v", err)
	}
	if err := seat.Release(t.Context()); err != nil {
		t.Fatalf("Release: %v", err)
	}
}

// TestEndScanIsDistinctFromOpening checks that the end-of-round scan is a
// scan of its own.
//
// The round-start scan opens the round and the end-of-round scan closes
// it. A round with no tool and no dirty program still scans the end.
func TestEndScanIsDistinctFromOpening(t *testing.T) {
	f := newRunFixture(t)
	var mu sync.Mutex
	var openings, ends []fileversion.ScanOccasion
	restore := scanWorkspace
	scanWorkspace = func(ctx context.Context, w *fileversion.Workspace, seat *fileversion.Seat, req fileversion.ScanRequest) (fileversion.ScanResult, error) {
		result, err := restore(ctx, w, seat, req)
		mu.Lock()
		openings = append(openings, req.Occasion)
		mu.Unlock()
		return result, err
	}
	t.Cleanup(func() { scanWorkspace = restore })
	restoreEnd := scanEndWorkspace
	scanEndWorkspace = func(ctx context.Context, w *fileversion.Workspace, seat *fileversion.Seat, req fileversion.ScanRequest) (fileversion.ScanResult, error) {
		result, err := restoreEnd(ctx, w, seat, req)
		mu.Lock()
		ends = append(ends, req.Occasion)
		mu.Unlock()
		return result, err
	}
	t.Cleanup(func() { scanEndWorkspace = restoreEnd })
	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-scans"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	for range run.Stream(t.Context()) {
	}
	mu.Lock()
	defer mu.Unlock()
	if len(openings) != 1 || openings[0] != fileversion.ScanOpening {
		t.Fatalf("the round-start scans ran %v, want one opening scan", openings)
	}
	if len(ends) != 1 || ends[0] != fileversion.ScanRoundEnd {
		t.Fatalf("the end-of-round scans ran %v, want one end-of-round scan", ends)
	}
}

// TestThePublishedAndCommittedEditsAgree checks that the two definitions
// of the edits of an opening agree.
//
// The published result carries the edits the scan found, and the committed
// opening is read from the version layer. A takeover publishes the
// committed one, so the two must name the same paths.
func TestThePublishedAndCommittedEditsAgree(t *testing.T) {
	f := newRunFixture(t)
	// A manual edit outside the agent: the scan finds it.
	writeRunFile(t, f.work, "b.txt", "manual")
	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-edits"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	for range run.Stream(t.Context()) {
	}
	start, err := run.WaitStart(t.Context())
	if err != nil {
		t.Fatalf("WaitStart: %v", err)
	}
	run.mu.Lock()
	duty := run.obligation.Obligation
	run.mu.Unlock()
	committed, found, err := f.session.workspace.CommittedOpening(t.Context(), duty)
	if err != nil {
		t.Fatalf("CommittedOpening: %v", err)
	}
	if !found {
		t.Fatal("the run committed no opening")
	}
	if !slices.Equal(start.Manual, committed.Manual) {
		t.Fatalf("the published edits are %v, the committed opening holds %v",
			start.Manual, committed.Manual)
	}
}

// TestASecondSequentialRunOnTheSameSessionWorks checks that a second
// managed run on the same session works.
//
// The duty of the first run is closed by its savepoint, so the second run
// opens a duty of its own. A concurrent run is still refused at the seat.
func TestASecondSequentialRunOnTheSameSessionWorks(t *testing.T) {
	t.Run("the second run of the session works", func(t *testing.T) {
		f := newRunFixture(t)
		first, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "probe-1"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		if _, err := first.Run(t.Context()); err != nil {
			t.Fatalf("the first run failed: %v", err)
		}
		if duties := f.ledger(t).Obligations; len(duties) != 0 {
			t.Fatalf("the ledger holds %d open duties, want none", len(duties))
		}
		second, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello again", HostRequestID: "probe-1"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		if _, err := second.Run(t.Context()); err != nil {
			t.Fatalf("the second run failed: %v", err)
		}
		savepoint, err := second.WaitSaved(t.Context())
		if err != nil {
			t.Fatalf("WaitSaved: %v", err)
		}
		if !savepoint.Saved {
			t.Fatalf("the second run committed no savepoint: %s", savepoint.Reason)
		}
		if duties := f.ledger(t).Obligations; len(duties) != 0 {
			t.Fatalf("the ledger holds %d open duties, want none", len(duties))
		}
	})

	t.Run("a successor of a holder that recorded its exit works", func(t *testing.T) {
		f := newRunFixture(t)
		committed := deadOpening(t, f)
		state, err := f.session.copyState(t.Context())
		if err != nil {
			t.Fatalf("copyState: %v", err)
		}
		if _, err := f.session.workspace.RecordExecution(t.Context(), fileversion.ExecutionRecord{
			Operation: "ob:committed:exit", Obligation: "ob:committed",
			Kind: "exit", Owner: fileversion.Owner{HolderID: "holder-dead", ClaimEpoch: 1},
			ExitClass: "completed", LastC: state,
		}); err != nil {
			t.Fatalf("RecordExecution: %v", err)
		}
		run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "probe-3"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		if _, err := run.Run(t.Context()); err != nil {
			t.Fatalf("the successor run failed: %v", err)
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
	})

	t.Run("a concurrent run is refused at the seat", func(t *testing.T) {
		f := newRunFixture(t)
		f.provider.gate = make(chan struct{})
		first, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "probe-2"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			for range first.Stream(t.Context()) {
			}
		}()
		<-f.provider.entered
		second, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "probe-2"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		var failure error
		for _, err := range second.Stream(t.Context()) {
			failure = err
		}
		if failure == nil {
			t.Fatal("the concurrent run was admitted")
		}
		close(f.provider.gate)
		<-done
	})
}

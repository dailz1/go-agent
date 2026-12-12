package host

// The tests of the admission of a managed run.
//
// The admission takes the seat, checks the binding of the thread and syncs
// the duty. A stale expectation is refused, an old holder cannot finish
// the duty of its successor, and a restarted host rescans under the same
// duty.

import (
	"context"
	"errors"
	"testing"

	"github.com/dailz1/go-agent/fileversion"
)

// TestThreadExpectationAndHolderFence checks that a stale thread
// expectation is refused and that the old holder of a duty cannot finish
// the duty of its successor.
func TestThreadExpectationAndHolderFence(t *testing.T) {
	t.Run("a stale expectation is refused", func(t *testing.T) {
		f := newRunFixture(t)
		f.moveCopy(t)
		run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-7"})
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
		if !errors.Is(failure, fileversion.ErrGenerationChanged) {
			t.Fatalf("the stale expectation returned %v, want ErrGenerationChanged", failure)
		}
		if head := f.head(t); head != f.node {
			t.Fatalf("the refused run moved the head to %v, want %v", head, f.node)
		}
	})

	t.Run("the old holder cannot finish the duty of its successor", func(t *testing.T) {
		f := newRunFixture(t)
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
		first := fileversion.Owner{HolderID: "holder-old", ClaimEpoch: 1}
		duty, err := f.session.workspace.BeginRun(t.Context(), fileversion.RunObligationRequest{
			Operation: "ob:holder-test", Seat: seat, Obligation: "ob:holder-test",
			Thread: f.session.threadRef(), Copy: state, Version: base,
			Owner: first, Mode: "managed", ThreadHead: base,
			PrepareOp: "ob:holder-test:opening", SaveOp: "ob:holder-test:save",
		})
		if err != nil {
			t.Fatalf("BeginRun: %v", err)
		}
		if _, err := f.session.workspace.RecordExecution(t.Context(), fileversion.ExecutionRecord{
			Operation: "ob:holder-test:established", Obligation: duty.Obligation,
			Kind: "established", Owner: first, Start: duty.Start,
			Witness: "directRequest", KernelRunID: "run-holder",
		}); err != nil {
			t.Fatalf("RecordExecution: %v", err)
		}
		if err := f.session.workspace.ClaimObligation(t.Context(), fileversion.ClaimObligationRequest{
			Operation: "ob:holder-test:claim", Obligation: duty.Obligation,
			Copy: state, PreviousOwner: first,
			NewOwner: fileversion.Owner{HolderID: "holder-new", ClaimEpoch: 2},
		}); err != nil {
			t.Fatalf("ClaimObligation: %v", err)
		}
		_, err = f.session.workspace.RecordExecution(t.Context(), fileversion.ExecutionRecord{
			Operation: "ob:holder-test:exit", Obligation: duty.Obligation,
			Kind: "exit", Owner: first, ExitClass: "completed", LastC: state,
		})
		if err == nil {
			t.Fatal("the old holder finished the duty of its successor")
		}
	})
}

// TestOpeningKillRescansSameDutyNewWindow checks that a restarted host
// takes the duty of the interrupted run over and scans it again.
func TestOpeningKillRescansSameDutyNewWindow(t *testing.T) {
	f := newRunFixture(t)
	// The interrupted host: it opened the duty and died before the
	// round-start scan was published.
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
	owner := fileversion.Owner{HolderID: "holder-killed", ClaimEpoch: 1}
	duty, err := f.session.workspace.BeginRun(t.Context(), fileversion.RunObligationRequest{
		Operation: "ob:killed", Seat: seat, Obligation: "ob:killed",
		Thread: f.session.threadRef(), Copy: state, Version: base,
		Owner: owner, Mode: "managed", ThreadHead: base,
		PrepareOp: "ob:killed:opening", SaveOp: "ob:killed:save",
	})
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := seat.Release(t.Context()); err != nil {
		t.Fatalf("Release: %v", err)
	}

	scans := 0
	restore := scanWorkspace
	scanWorkspace = func(ctx context.Context, w *fileversion.Workspace, s *fileversion.Seat, req fileversion.ScanRequest) (fileversion.ScanResult, error) {
		scans++
		return restore(ctx, w, s, req)
	}
	t.Cleanup(func() { scanWorkspace = restore })

	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-8"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	for range run.Stream(t.Context()) {
	}
	if scans == 0 {
		t.Fatal("the restarted host reused the interrupted scan instead of scanning again")
	}
	run.mu.Lock()
	adopted := run.obligation
	run.mu.Unlock()
	if adopted.Obligation != duty.Obligation {
		t.Fatalf("the restarted host opened the duty %q, want %q", adopted.Obligation, duty.Obligation)
	}
	if adopted.Owner.ClaimEpoch != 2 {
		t.Fatalf("the restarted host holds the epoch %d, want 2", adopted.Owner.ClaimEpoch)
	}
	if _, err := run.WaitStart(t.Context()); err != nil {
		t.Fatalf("the restarted host published no round-start result: %v", err)
	}
	// The round of the successor saves the duty it took over: the duty is
	// closed and the ledger holds no open duty.
	savepoint, err := run.WaitSaved(t.Context())
	if err != nil {
		t.Fatalf("WaitSaved: %v", err)
	}
	if !savepoint.Saved {
		t.Fatalf("the successor committed no savepoint: %s", savepoint.Reason)
	}
	if duties := f.ledger(t).Obligations; len(duties) != 0 {
		t.Fatalf("the ledger holds %d open duties, want none", len(duties))
	}
}

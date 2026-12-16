package fileversion

import (
	"errors"
	"testing"
)

// The tests of the known-target lane.
//
// The lane admits a call, pins its pre-image and the head it prepared
// from, and closes the call with the stop proof and the verified writes.
// The line head never moves during the preparation, and the pre-image is
// never published as the shared line head.

// TestCapturePreparedPinsPreImageAndHead admits one known-target call.
//
// The preparation pins the head, the pre-image and the spare line, the
// shared line head does not move, and the grant of another round is
// refused before anything is read.
func TestCapturePreparedPinsPreImageAndHead(t *testing.T) {
	f := newCaptureFixture(t)
	handle, err := f.workspace.Prepare(t.Context(), f.request())
	requireOK(t, err)
	if handle.Head != f.node {
		t.Fatalf("the preparation names the head %v, want %v", handle.Head, f.node)
	}
	if handle.SpareLine == 0 {
		t.Fatal("the preparation reserved no spare line")
	}
	if len(handle.Targets) != 1 || handle.Targets[0] != "a.txt" {
		t.Fatalf("the preparation covers %v, want the approved target", handle.Targets)
	}
	ask := f.preparedRecord(t)
	if ask == nil {
		t.Fatal("the preparation is not in the log")
	}
	if ask.Head != f.node {
		t.Fatalf("the preparation pins the head %v, want %v", ask.Head, f.node)
	}
	if ask.PreImage.Tree == "" {
		t.Fatal("the preparation pins no pre-image tree")
	}
	if ask.Range.Kind != "targets" || ask.Range.PlanSeal == nil {
		t.Fatalf("the preparation covers %+v, want the approved targets", ask.Range)
	}
	var head NodeID
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		head = idx.lines[f.line].Head
		return nil
	}))
	if head != f.node {
		t.Fatalf("the shared line head is %v, want %v: the pre-image was published", head, f.node)
	}
	// The grant of another round is refused before anything is read.
	other := f.request()
	other.Grant.Request.Round = 2
	other.Call.Request.Round = 2
	if _, err := f.workspace.Prepare(t.Context(), other); err == nil {
		t.Fatal("the capture of another round was admitted")
	}
}

// TestPreparedBeforeExecuteAndCancellationGap covers the gap between the
// preparation and the execution.
//
// A preparation that is appended after the seat was given back is
// refused, a second execution of the same operation is refused, and a
// call that never started is settled by the host cleanup instead of being
// executed.
func TestPreparedBeforeExecuteAndCancellationGap(t *testing.T) {
	f := newCaptureFixture(t)
	handle, err := f.workspace.Prepare(t.Context(), f.request())
	requireOK(t, err)
	if handle.Operation != captureOperation {
		t.Fatalf("the preparation belongs to %q", handle.Operation)
	}
	// A retry of the same call answers with the preparation that is
	// already there: an old receipt never grants a new execution.
	same, err := f.workspace.Prepare(t.Context(), f.request())
	requireOK(t, err)
	if same.SpareLine != handle.SpareLine {
		t.Fatalf("the retry reserved the line %v, want %v", same.SpareLine, handle.SpareLine)
	}
	// A second execution of the same operation with another call is a
	// mismatch: the operation is already in flight.
	other := f.request()
	other.Call.ArgsSHA256 = "args-2"
	other.Grant.ArgsSHA256 = "args-2"
	if _, err := f.workspace.Prepare(t.Context(), other); !errors.Is(err, ErrOperationMismatch) {
		t.Fatalf("the second execution of the operation answered %v, want a mismatch", err)
	}
	// The call was cancelled before the execution: the host cleanup
	// seals it and settles it without running anything.
	proof := StopProof{
		Stop: StopEvidence{
			Method: "cgroup", IssuerID: "host", InstanceID: "inst-1",
			ExecutionDomain: "domain-1", ArmID: "arm-1",
			OperationID: captureOperation, Copy: f.copyState(),
		},
		Disposition: DispositionNeverStarted,
		SealID:      "seal-never",
	}
	requireOK(t, f.workspace.SealNeverStarted(t.Context(), handle, proof))
	var stopped *StoppedAsk
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		r, ok := idx.receipts[receiptKey{string(captureNodeOp(captureOperation, "stopped")), "stopped"}]
		if !ok {
			return errMissingRecord
		}
		decoded := &StoppedAsk{}
		if err := decodeCanonicalShape(r.ask, decoded); err != nil {
			return err
		}
		stopped = decoded
		return nil
	}))
	if stopped == nil {
		t.Fatal("the stop evidence is not in the log")
	}
	if stopped.Proof.Disposition != DispositionNeverStarted {
		t.Fatalf("the stop evidence says %q, want a call that never started",
			stopped.Proof.Disposition)
	}
	// The seat was given back: a preparation that is appended now is
	// refused, because nobody owns the copy any more.
	requireOK(t, f.seat.Release(t.Context()))
	if _, err := f.workspace.Prepare(t.Context(), f.request()); err == nil {
		t.Fatal("a preparation was appended after the seat was given back")
	}
}

// TestCaptureRefusesTheHeadThatMoved admits a call whose line head moved.
//
// The preparation is refused: the caller has to branch explicitly or
// rebind, and the pre-image is never published as the shared line head.
func TestCaptureRefusesTheHeadThatMoved(t *testing.T) {
	f := newCaptureFixture(t)
	commitNode(t, f.store, "op:node-3", NodeRequest{
		Line: f.line, Parent: f.node, Changes: []Change{blobChange("a.txt", "three", 0o644)},
	})
	if _, err := f.workspace.Prepare(t.Context(), f.request()); !errors.Is(err, ErrStartConflict) {
		t.Fatalf("the capture of a moved head answered %v, want a start conflict", err)
	}
	var head NodeID
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		head = idx.lines[f.line].Head
		return nil
	}))
	if head == f.node {
		t.Fatal("the shared line head moved back")
	}
}

package fileversion

import (
	"context"
	"errors"
	"testing"
	"time"
)

// The two properties the gate review found missing: the intent phase runs
// under the project lock, and a replay is answered by the intent it
// compares with.

// TestWriteIntentPhaseHoldsTheProjectLock holds the intent phase. The
// write pauses after the resolution, another handle takes the project lock
// and the intent phase must wait for it: the candidate is not published
// and no frame reaches the log, because the publication, the frame and the
// sync of both are one transaction.
func TestWriteIntentPhaseHoldsTheProjectLock(t *testing.T) {
	f := newWriteFixture(t)
	f.put(t, "a.txt", "two", 0o644)
	read := f.readForUpdate(t, "a.txt")
	row := f.row("a.txt", []string{"replace"}, read.State, read.ReadID)
	req := f.request(1, row, read, "three", 0o644)

	// The candidate file is the barrier: the write pauses there, after
	// the resolution and before the intent.
	arrived := make(chan struct{})
	release := make(chan struct{})
	f.events.armBarrier("filesync:", arrived, release)

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := f.workspace.Replace(ctx, f.seat, req)
		done <- err
	}()

	select {
	case <-arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("the write did not reach the candidate file")
	}

	// Another handle takes the project lock of the same repository.
	unlock, err := f.store.lockExclusive(t.Context())
	requireOK(t, err)
	defer unlock()
	before := f.events.count("logwrite")
	events := f.events.watch()

	// The write continues into the intent phase, which waits for the
	// lock until the deadline of its context.
	close(release)
	deadline := time.After(30 * time.Second)
	for {
		select {
		case err = <-done:
			if err == nil {
				t.Fatal("the write finished while another handle held the project lock")
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("the write failed with %v, want the deadline of the lock", err)
			}
			if f.events.count("logwrite") != before {
				t.Fatal("a frame reached the log while another handle held the project lock")
			}
			return
		case name := <-events:
			if name == "logwrite" {
				t.Fatal("a frame reached the log while another handle held the project lock")
			}
		case <-deadline:
			t.Fatal("the write neither finished nor wrote a frame while the project lock was held")
		}
	}
}

// TestWriteReplayDifferentIntentIsMismatch holds the replay. The same
// ordinal with the same change returns the original receipt, and the same
// ordinal with another change is a mismatch that touches nothing.
func TestWriteReplayDifferentIntentIsMismatch(t *testing.T) {
	f := newWriteFixture(t)
	f.put(t, "a.txt", "two", 0o644)
	read := f.readForUpdate(t, "a.txt")
	row := f.row("a.txt", []string{"replace"}, read.State, read.ReadID)
	receipt, err := f.workspace.Replace(t.Context(), f.seat, f.request(1, row, read, "three", 0o644))
	requireOK(t, err)
	if !receipt.Verified() {
		t.Fatalf("the write was not verified: %+v", receipt)
	}
	// The same change under the same ordinal returns the original receipt.
	again, err := f.workspace.Replace(t.Context(), f.seat, f.request(1, row, read, "three", 0o644))
	requireOK(t, err)
	if !again.Verified() {
		t.Fatalf("the replay was not answered with the original receipt: %+v", again)
	}
	if again.New == nil || receipt.New == nil || *again.New.Blob != *receipt.New.Blob {
		t.Fatalf("the replay names %+v, want the object %v", again.New, receipt.New)
	}
	// Another change under the same ordinal is a mismatch.
	_, err = f.workspace.Replace(t.Context(), f.seat, f.request(1, row, read, "four", 0o644))
	if !errors.Is(err, ErrOperationMismatch) {
		t.Fatalf("the replay with other bytes was not a mismatch: %v", err)
	}
	if got := f.read(t, "a.txt"); got != "three" {
		t.Fatalf("the live file holds %q, want the bytes of the first write", got)
	}
}

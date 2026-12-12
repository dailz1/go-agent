package fileversion

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The tests of the final transaction of a capture and of the reads the
// capture lane is allowed to make.
//
// The applied record is the whole install: it creates the nodes of the
// chain, advances the shared line and moves the binding in one frame. A
// cut in the log before that frame leaves the old state, never a public
// head without the applied record.
//
// The lane reads the approved targets alone. The read set comes from the
// approved plan and from the window the preparation recorded, never from
// the path list a caller hands in.

// TestCaptureFinalTransactionIsAtomic pins that the last transaction of a
// capture lands whole.
//
// Every cut of the log before the applied frame leaves the old state: the
// shared head is the head the capture prepared from, the pre-image is not
// a public head, and the copy still shows the old version. The cut after
// the frame leaves the complete new state: the visible node is the shared
// head and the copy shows it.
func TestCaptureFinalTransactionIsAtomic(t *testing.T) {
	f := newCaptureFixture(t)
	handle, err := f.workspace.Prepare(t.Context(), f.request())
	requireOK(t, err)
	receipt := f.write(t, 1, "a.txt", "K")
	result, err := f.workspace.Post(t.Context(), CapturePostRequest{
		Seat: f.seat, Handle: handle, Proof: f.proof(1, receipt), Outcome: "completed",
	})
	requireOK(t, err)
	if result.Pending {
		t.Fatal("the capture went into the pending branch")
	}
	log := logBytes(t, f.store)
	cuts := frameCuts(t, log)
	if len(cuts) < 2 {
		t.Fatalf("the log holds %d frames", len(cuts))
	}
	// The log is cut and reopened once per frame. The store of the
	// fixture is closed first: the cut rewrites the log underneath it.
	requireOK(t, f.store.Close())
	for i, cut := range cuts {
		requireOK(t, os.WriteFile(filepath.Join(f.repo, logName), log[:cut], 0o600))
		reopened, err := Open(t.Context(), f.repo)
		requireOK(t, err)
		t.Cleanup(func() { _ = reopened.Close() })
		requireOK(t, reopened.withReadIndex(t.Context(), func(idx *index) error {
			_, applied := idx.ext.records[recordKey(string(captureNodeOp(f.operation, "applied")), "applied")]
			state, registered := idx.ext.copies[f.copyID]
			head := NodeID(0)
			if line, ok := idx.lines[f.line]; ok {
				head = line.Head
			}
			copyNode := NodeID(0)
			if registered {
				copyNode = state.Node
			}
			if applied {
				if head != result.Node || copyNode != result.Node {
					t.Fatalf("the applied record left the head at %v and the copy at %v, want %v",
						head, copyNode, result.Node)
				}
				return nil
			}
			if registered && (head != f.node || copyNode != f.node) {
				t.Fatalf("the cut at frame %d left the head at %v and the copy at %v, want %v",
					i, head, copyNode, f.node)
			}
			return nil
		}))
	}
}

// TestCaptureReadsOnlyApprovedTargets pins the reads of the capture lane.
//
// A request that names a path the approved plan does not cover is refused
// before anything is read, and a handle that names another path is
// refused by the Post: the read set is the window the preparation
// recorded.
func TestCaptureReadsOnlyApprovedTargets(t *testing.T) {
	t.Run("a path outside the approved plan is refused", func(t *testing.T) {
		f := newCaptureFixture(t)
		f.put(t, "b.txt", "sibling")
		request := f.request()
		request.Targets = []string{"a.txt", "b.txt"}
		_, err := f.workspace.Prepare(t.Context(), request)
		if !errors.Is(err, ErrApprovalStale) {
			t.Fatalf("the capture of an unapproved path answered %v, want an approval error", err)
		}
		requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
			if _, prepared := idx.ext.records[recordKey(string(f.operation), "prepared")]; prepared {
				return errMissingRecord
			}
			return nil
		}))
	})
	t.Run("a handle that names another path is refused", func(t *testing.T) {
		f := newCaptureFixture(t)
		f.put(t, "b.txt", "sibling")
		handle, err := f.workspace.Prepare(t.Context(), f.request())
		requireOK(t, err)
		tampered := handle
		tampered.Targets = []string{"a.txt", "b.txt"}
		receipt := f.write(t, 1, "a.txt", "K")
		_, err = f.workspace.Post(t.Context(), CapturePostRequest{
			Seat: f.seat, Handle: tampered, Proof: f.proof(1, receipt), Outcome: "completed",
		})
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("the post of a tampered handle answered %v, want an invalid handle", err)
		}
		requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
			if _, applied := idx.ext.records[recordKey(string(captureNodeOp(f.operation, "applied")), "applied")]; applied {
				return errMissingRecord
			}
			return nil
		}))
	})
}

// frameCuts returns the offsets of the frame ends of a log.
//
// A cut at such an offset leaves whole frames behind: the log opens and
// folds the frames before it.
func frameCuts(t *testing.T, data []byte) []int {
	t.Helper()
	cuts := []int{}
	for offset := 0; offset < len(data); {
		if len(data)-offset < frameHeader {
			t.Fatalf("the log holds a partial frame header at %d", offset)
		}
		size := int(binary.LittleEndian.Uint32(data[offset+4 : offset+8]))
		end := offset + frameHeader + size + 1
		if end > len(data) {
			t.Fatalf("the log holds a partial frame at %d", offset)
		}
		cuts = append(cuts, end)
		offset = end
	}
	return cuts
}

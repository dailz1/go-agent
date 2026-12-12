package fileversion

import (
	"testing"
)

// The tests of the three durable stop evidences.
//
// The arming says the command may have started, the producer seal says
// the tool and its writers stopped, and the whole-operation stop says the
// write-back side finished its last write ordinal. Only the producer seal
// permits extracting the net change, and only the whole-operation stop
// permits the live post-read, the release of the seat and the cleanup.

// TestThreeStopEvidencesGateSeparately covers the gate of the evidences.
//
// The producer is sealed and the net change may be extracted, but the
// write-back is not finished: the live post-read, the release of the seat
// and the cleanup stay at zero. The whole-operation stop opens them.
func TestThreeStopEvidencesGateSeparately(t *testing.T) {
	f := newCaptureFixture(t)
	scope, err := NewScanScope(f.root, Scope{RuleVersion: 1, MaxFileBytes: 1 << 20, MaxFiles: 64}, nil)
	requireOK(t, err)
	handle, err := f.workspace.Prepare(t.Context(), f.unknownRequest(t, scope))
	requireOK(t, err)
	candidate := f.publishBlob(t, []byte("K"))
	rows := []PlanRow{{
		Path: "a.txt", AllowedActions: []string{"replace"},
		ExpectedF:   FileState{Type: fileTypeRegular, Blob: blobPtr(contentHash([]byte("two")).String()), Size: 3, Mode: 0o644},
		DesiredF:    &FileState{Type: fileTypeRegular, Blob: &candidate, Size: 1, Mode: 0o644},
		MaxNewBytes: 1 << 20,
	}}
	stage := f.newStage(t, rows)
	receipts, err := f.workspace.ImportStaged(t.Context(), CaptureImportRequest{
		Seat: f.seat, Handle: handle, Stage: stage,
		Command: Command{Path: "/bin/true", Args: []string{"true"}},
		Grant:   f.copyBackGrant(t, stage.plan.Digest()),
		Limits:  CaptureLimits{MaxPaths: 8, MaxWrites: 8, MaxFileBytes: 1 << 20},
	})
	requireOK(t, err)
	if stage.extractions != 1 {
		t.Fatalf("the net change was extracted %d times, want once", stage.extractions)
	}
	reads := 0
	captureHook = func(step string) {
		if step == "postRead" {
			reads++
		}
	}
	t.Cleanup(func() { captureHook = nil })
	// The write-back is not finished: there is no whole-operation stop.
	if _, err := f.workspace.Post(t.Context(), CapturePostRequest{
		Seat: f.seat, Handle: handle, Outcome: "completed",
	}); err == nil {
		t.Fatal("the Post ran without the whole-operation stop")
	}
	if reads != 0 {
		t.Fatalf("the live tree was read %d times before the operation stopped", reads)
	}
	if stage.cleanups != 0 {
		t.Fatalf("the staging area was cleaned up %d times before the operation stopped",
			stage.cleanups)
	}
	if _, held := activeSeats.Load(seatKey{repo: f.store.info.id, copyID: f.copyID}); !held {
		t.Fatal("the seat was released before the operation stopped")
	}
	// The whole-operation stop opens the post-read.
	result, err := f.workspace.Post(t.Context(), CapturePostRequest{
		Seat: f.seat, Handle: handle, Proof: f.proof(1, receipts[0]), Outcome: "completed",
	})
	requireOK(t, err)
	if result.Node == 0 {
		t.Fatal("the capture stored no node")
	}
}

// TestSealedPlanRetainsCandidateAndBlockerRoots covers the retention of
// the sealed plan.
//
// The candidate objects and the blocked paths stay alive until the
// operation settles: a sweep may not take the candidate tree or the
// blocker list tree away between the seal and the first live write.
func TestSealedPlanRetainsCandidateAndBlockerRoots(t *testing.T) {
	f := newCaptureFixture(t)
	scope, err := NewScanScope(f.root, Scope{
		RuleVersion: 1, OrdinaryIncludes: []string{"a.txt"},
		MaxFileBytes: 1 << 20, MaxFiles: 64,
	}, nil)
	requireOK(t, err)
	handle, err := f.workspace.Prepare(t.Context(), f.unknownRequest(t, scope))
	requireOK(t, err)
	candidate := f.publishBlob(t, []byte("K"))
	rows := []PlanRow{
		{
			Path: "a.txt", AllowedActions: []string{"replace"},
			ExpectedF:   FileState{Type: fileTypeRegular, Blob: blobPtr(contentHash([]byte("two")).String()), Size: 3, Mode: 0o644},
			DesiredF:    &FileState{Type: fileTypeRegular, Blob: &candidate, Size: 1, Mode: 0o644},
			MaxNewBytes: 1 << 20,
		},
		{
			Path: "b.txt", AllowedActions: []string{"create"},
			ExpectedF:   FileState{Type: fileTypeAbsent},
			DesiredF:    &FileState{Type: fileTypeRegular, Blob: &candidate, Size: 1, Mode: 0o644},
			MaxNewBytes: 1 << 20,
		},
	}
	stage := f.newStage(t, rows)
	if _, err := f.workspace.ImportStaged(t.Context(), CaptureImportRequest{
		Seat: f.seat, Handle: handle, Stage: stage,
		Command: Command{Path: "/bin/true", Args: []string{"true"}},
		Grant:   f.copyBackGrant(t, stage.plan.Digest()),
		Limits:  CaptureLimits{MaxPaths: 8, MaxWrites: 8, MaxFileBytes: 1 << 20},
	}); err != nil {
		t.Fatalf("the import answered %v", err)
	}
	var ask *WritePlanAsk
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		r, ok := idx.receipts[receiptKey{string(captureNodeOp(captureOperation, "writeplan")), "write_plan"}]
		if !ok {
			return errMissingRecord
		}
		decoded := &WritePlanAsk{}
		if err := decodeCanonicalShape(r.ask, decoded); err != nil {
			return err
		}
		ask = decoded
		return nil
	}))
	if ask == nil {
		t.Fatal("the write plan is not in the log")
	}
	if ask.CandidateTree == "" {
		t.Fatal("the write plan names no candidate tree")
	}
	if ask.BlockerTree == "" {
		t.Fatal("the write plan names no blocker tree")
	}
	_, err = f.store.Sweep(t.Context())
	requireOK(t, err)
	if !f.objectExists(t, ask.CandidateTree) {
		t.Fatal("the sweep took the tree of the candidate objects")
	}
	if !f.objectExists(t, ask.BlockerTree) {
		t.Fatal("the sweep took the tree of the blocked paths")
	}
	if !f.objectExists(t, candidate) {
		t.Fatal("the sweep took a candidate object")
	}
}

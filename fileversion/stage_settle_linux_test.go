//go:build linux && amd64

package fileversion

import (
	"os"
	"path/filepath"
	"testing"
)

// The settlement of a staged import.
//
// A plan that creates a directory holds a control step next to its file
// writes. The control step creates the approved ancestor and it never
// belongs to the file difference of a tool: the tool wrote no file there.
// The operation still settles: the Post accepts the proof of the plan, the
// live scope is scanned again, the verified file writes are attributed to
// the tool and the control step is not, the seat is released and the
// stage is cleaned up.

// stageSettleFixture is one admitted call with a staged plan.
type stageSettleFixture struct {
	f      *captureFixture
	handle CaptureHandle
	scope  ScanScope
}

// newStageSettle admits an unknown write set over the whole scope.
func newStageSettle(t *testing.T) *stageSettleFixture {
	t.Helper()
	f := newCaptureFixture(t)
	scope, err := NewScanScope(f.root, Scope{
		RuleVersion: 1, MaxFileBytes: 1 << 20, MaxFiles: 64,
	}, nil)
	requireOK(t, err)
	handle, err := f.workspace.Prepare(t.Context(), f.unknownRequest(t, scope))
	requireOK(t, err)
	return &stageSettleFixture{f: f, handle: handle, scope: scope}
}

// importRows imports the rows of the plan and returns the outcome.
func (s *stageSettleFixture) importRows(t *testing.T, rows []PlanRow) (*captureStage, ImportOutcome) {
	t.Helper()
	stage := s.f.newStage(t, rows)
	outcome, err := s.f.workspace.ImportStaged(t.Context(), CaptureImportRequest{
		Seat: s.f.seat, Handle: s.handle, Stage: stage,
		Command: Command{Path: "/bin/true", Args: []string{"true"}},
		Grant:   s.f.copyBackGrant(t, stage.plan.Digest()),
		Limits:  CaptureLimits{MaxPaths: 8, MaxWrites: 8, MaxFileBytes: 1 << 20},
	})
	requireOK(t, err)
	return stage, outcome
}

// settle posts the outcome, releases the seat and cleans the stage up.
//
// It returns the applied record and the tool facts of the operation.
func (s *stageSettleFixture) settle(t *testing.T, stage *captureStage, outcome ImportOutcome) (string, []string) {
	t.Helper()
	f := s.f
	result, err := f.workspace.Post(t.Context(), CapturePostRequest{
		Seat: f.seat, Handle: s.handle, Proof: outcome.Proof, Outcome: "completed",
	})
	requireOK(t, err)
	if result.Node == 0 {
		t.Fatal("the capture stored no node")
	}
	stop, err := NewOperationStop(f.scopeOf(), outcome.Proof)
	requireOK(t, err)
	disposition, err := NewDisposition(f.scopeOf(), DispositionJoined,
		outcome.Proof.SealID, outcome.Proof.LastWriteOrdinal)
	requireOK(t, err)
	requireOK(t, stage.Cleanup(t.Context(), stop, disposition))
	if stage.cleanups != 1 {
		t.Fatalf("the stage was cleaned up %d times, want once", stage.cleanups)
	}
	requireOK(t, f.seat.Release(t.Context()))
	if _, held := activeSeats.Load(seatKey{repo: f.store.info.id, copyID: f.copyID}); held {
		t.Fatal("the seat is still held after the operation settled")
	}
	applied := f.appliedAsk(t)
	return applied.ToolFactsTree, captureTreePaths(t, f.store, applied.ToolFactsTree)
}

// TestVerifiedWriteDirectoryPlanSettlesThroughPost covers a plan that
// creates a directory and a file inside it.
//
// The import writes the parent as a control step and the file as a write
// of its own, the Post accepts the proof, the live scope is scanned again
// and the file write is attributed to the tool while the control step is
// not.
func TestVerifiedWriteDirectoryPlanSettlesThroughPost(t *testing.T) {
	scans := []ScanOccasion{}
	scanObserver = func(occasion ScanOccasion) { scans = append(scans, occasion) }
	t.Cleanup(func() { scanObserver = nil })
	fixture := newStageSettle(t)
	f := fixture.f
	candidate := f.publishBlob(t, []byte("K"))
	rows := []PlanRow{{
		Path: "newdir/x.txt", AllowedActions: []string{"create"},
		ExpectedF:         FileState{Type: fileTypeAbsent},
		DesiredF:          &FileState{Type: fileTypeRegular, Blob: &candidate, Size: 1, Mode: 0o644},
		MaxNewBytes:       1 << 20,
		AllowedNewParents: []string{"newdir"},
	}}
	stage, outcome := fixture.importRows(t, rows)
	if len(outcome.Receipts) != 2 {
		t.Fatalf("the import wrote %d rows, want the parent and the file: %+v",
			len(outcome.Receipts), outcome.Receipts)
	}
	if !outcome.Receipts[0].IsControlStep() {
		t.Fatalf("the first write is %q, want the control step of the parent",
			outcome.Receipts[0].Action)
	}
	if outcome.Proof.LastWriteOrdinal != 2 {
		t.Fatalf("the proof names the ordinal %d, want 2", outcome.Proof.LastWriteOrdinal)
	}
	// The receipt of the control step stays durable and verifiable.
	stored, found, err := f.workspace.WriteReceiptAt(t.Context(),
		captureNodeOp(f.scopeOf().Operation, "writeplan"), 1)
	requireOK(t, err)
	if !found || !stored.Verified() || !stored.IsControlStep() {
		t.Fatalf("the receipt of the control step is missing: %+v", stored)
	}
	facts, paths := fixture.settle(t, stage, outcome)
	if len(scans) != 2 || scans[1] != ScanUnknownPost {
		t.Fatalf("the scans are %v, want the admission scan and the post scan", scans)
	}
	if len(paths) != 1 || paths[0] != "newdir/x.txt" {
		t.Fatalf("the tool facts hold %v, want only the file write", paths)
	}
	if facts == "" {
		t.Fatal("the tool facts tree is missing")
	}
	// The tool node holds the verified file and not the directory.
	manifest := f.manifest(t, mustToolNode(t, f))
	if got := manifest["newdir/x.txt"]; got != "K" {
		t.Fatalf("the tool node holds %q, want the verified bytes", got)
	}
	if _, held := manifest["newdir"]; held {
		t.Fatal("the tool node holds the directory of the control step")
	}
}

// TestVerifiedWriteStageOnlyDirectorySettlesThroughPost covers a plan
// that creates a directory and nothing else.
//
// The control step is the only write, and the operation settles with an
// empty file difference: the tool wrote no file, and the live scope is
// scanned again all the same.
func TestVerifiedWriteStageOnlyDirectorySettlesThroughPost(t *testing.T) {
	scans := []ScanOccasion{}
	scanObserver = func(occasion ScanOccasion) { scans = append(scans, occasion) }
	t.Cleanup(func() { scanObserver = nil })
	fixture := newStageSettle(t)
	f := fixture.f
	rows := []PlanRow{{
		Path: "fresh", AllowedActions: []string{"ensureParent"},
		ExpectedF:         FileState{Type: fileTypeAbsent},
		DesiredF:          &FileState{Type: fileTypeDirectory, Mode: 0o755},
		MaxNewBytes:       1 << 20,
		AllowedNewParents: []string{"fresh"},
	}}
	stage, outcome := fixture.importRows(t, rows)
	if len(outcome.Receipts) != 1 || !outcome.Receipts[0].IsControlStep() {
		t.Fatalf("the import wrote %+v, want the control step of the directory", outcome.Receipts)
	}
	if outcome.Proof.LastWriteOrdinal != 1 {
		t.Fatalf("the proof names the ordinal %d, want 1", outcome.Proof.LastWriteOrdinal)
	}
	_, paths := fixture.settle(t, stage, outcome)
	if len(scans) != 2 || scans[1] != ScanUnknownPost {
		t.Fatalf("the scans are %v, want the admission scan and the post scan", scans)
	}
	if len(paths) != 0 {
		t.Fatalf("the tool facts hold %v, want no file difference", paths)
	}
	if _, err := os.Stat(filepath.Join(f.root, "fresh")); err != nil {
		t.Fatalf("the directory was not created: %v", err)
	}
}

// TestVerifiedWriteDirectoryPlanKeepsLaterHandEdit covers a hand edit
// made after the verified write.
//
// The later bytes stay in the live tree and they are not attributed to
// the tool: the tool's own write keeps the verified bytes.
func TestVerifiedWriteDirectoryPlanKeepsLaterHandEdit(t *testing.T) {
	fixture := newStageSettle(t)
	f := fixture.f
	candidate := f.publishBlob(t, []byte("K"))
	rows := []PlanRow{{
		Path: "newdir/x.txt", AllowedActions: []string{"create"},
		ExpectedF:         FileState{Type: fileTypeAbsent},
		DesiredF:          &FileState{Type: fileTypeRegular, Blob: &candidate, Size: 1, Mode: 0o644},
		MaxNewBytes:       1 << 20,
		AllowedNewParents: []string{"newdir"},
	}}
	stage, outcome := fixture.importRows(t, rows)
	requireOK(t, os.WriteFile(filepath.Join(f.root, "newdir", "x.txt"), []byte("later"), 0o644))
	_, paths := fixture.settle(t, stage, outcome)
	if len(paths) != 1 || paths[0] != "newdir/x.txt" {
		t.Fatalf("the tool facts hold %v, want only the file write", paths)
	}
	if got := f.read(t, "newdir/x.txt"); got != "later" {
		t.Fatalf("the live file holds %q, want the later hand edit", got)
	}
	manifest := f.manifest(t, mustToolNode(t, f))
	if got := manifest["newdir/x.txt"]; got != "K" {
		t.Fatalf("the tool node holds %q, want the verified bytes", got)
	}
}

// mustToolNode returns the tool node K of the settled capture.
func mustToolNode(t *testing.T, f *captureFixture) NodeID {
	t.Helper()
	applied := f.appliedAsk(t)
	if applied.K == 0 {
		t.Fatal("the capture stored no tool node")
	}
	return applied.K
}

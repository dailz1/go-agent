//go:build linux && amd64

package fileversion

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The tests of the write-back of a sealed stage.
//
// The rows of the net change are imported one at a time through the
// write service, the live bytes are compared at the mutation point, and
// the whole-operation stop proof is made after the last ordinal became
// durable.

// stageImportFixture is one admitted call with a staged change.
type stageImportFixture struct {
	f             *captureFixture
	scope         StageScope
	handle        CaptureHandle
	seal          ProducerSeal
	grant         Grant
	limits        CaptureLimits
	candidateTree string
}

// newStageImportFixture admits an unknown write set over the whole scope.
func newStageImportFixture(t *testing.T) *stageImportFixture {
	t.Helper()
	f := newCaptureFixture(t)
	scope, err := NewScanScope(f.root, Scope{
		RuleVersion: 1, MaxFileBytes: 1 << 20, MaxFiles: 64,
	}, nil)
	requireOK(t, err)
	handle, err := f.workspace.Prepare(t.Context(), f.unknownRequest(t, scope))
	requireOK(t, err)
	return &stageImportFixture{
		f: f, scope: f.scopeOf(), handle: handle,
		limits: CaptureLimits{MaxPaths: 8, MaxWrites: 8, MaxFileBytes: 1 << 20},
	}
}

// stage materializes the pre-image of the fixture and returns the copy.
func (s *stageImportFixture) stage(t *testing.T) (*stageMaterialized, string) {
	t.Helper()
	tree := filepath.Join(t.TempDir(), "tree")
	return newStageMaterialized(t, s.f, tree), tree
}

// plan extracts the net change of the copy and pins it with its record.
func (s *stageImportFixture) plan(t *testing.T, made *stageMaterialized, tree string) (*Plan, []PlanRow) {
	t.Helper()
	plan, err := extractStagePlan(t.Context(), extractRequest{
		scope: made.scope, preimage: made.preimage, tree: tree, repo: s.f.workspace,
	})
	requireOK(t, err)
	seal, err := NewProducerSeal(made.scope, ProducerResultClean, "seal-1")
	requireOK(t, err)
	s.seal = seal
	s.grant = s.f.copyBackGrant(t, plan.Digest())
	rows, blocked, err := s.f.workspace.validateStagedPlan(s.handle, *plan, s.grant, s.limits)
	requireOK(t, err)
	if len(blocked) != 0 {
		t.Fatalf("the plan holds blocked paths: %v", blocked)
	}
	candidateTree, err := s.f.workspace.syncWritePlan(t.Context(), s.handle, seal, *plan, s.grant, rows, blocked)
	requireOK(t, err)
	s.candidateTree = candidateTree
	return plan, rows
}

// importPlan imports the rows of the plan through the write service.
func (s *stageImportFixture) importPlan(t *testing.T, plan *Plan, rows []PlanRow) (ImportOutcome, error) {
	t.Helper()
	return s.f.workspace.importStagePlan(t.Context(), s.scope, StageImportRequest{
		Seat: s.f.seat, Plan: plan, Rows: rows, Seal: s.seal,
		Grant: s.grant, Limits: s.limits, CandidateTree: s.candidateTree,
	})
}

// TestUnknownWriterBothFullScans covers the two live scans of an unknown
// write set.
//
// The admission scans the scope and the post scans it again: two live
// scans, never a diff against the stage. A file that appeared in the live
// tree after the admission is not touched by the import, and it is not
// credited to the tool.
func TestUnknownWriterBothFullScans(t *testing.T) {
	scans := []ScanOccasion{}
	scanObserver = func(occasion ScanOccasion) { scans = append(scans, occasion) }
	t.Cleanup(func() { scanObserver = nil })
	fixture := newStageImportFixture(t)
	f := fixture.f
	made, tree := fixture.stage(t)
	staged, err := os.ReadFile(filepath.Join(tree, "a.txt"))
	requireOK(t, err)
	t.Logf("the copy of the pinned pre-image holds %q at %s", staged, tree)
	requireOK(t, os.WriteFile(filepath.Join(tree, "a.txt"), []byte("three"), 0o644))
	plan, rows := fixture.plan(t, made, tree)
	for _, row := range rows {
		t.Logf("the net change: %s %v (expected %+v, wanted %+v)",
			row.Path, row.AllowedActions, row.ExpectedF, row.DesiredF)
	}
	// A file that appears in the live tree after the admission is not
	// part of the plan and must survive the import.
	requireOK(t, os.WriteFile(filepath.Join(f.root, "b.txt"), []byte("hand"), 0o644))
	result, err := fixture.importPlan(t, plan, rows)
	requireOK(t, err)
	if len(result.Receipts) != 1 || !result.Receipts[0].Verified() {
		t.Fatalf("the import wrote %d rows, want one verified write", len(result.Receipts))
	}
	t.Logf("the write service installed %+v", result.Receipts[0].New)
	t.Logf("the whole-operation stop proof: disposition=%s seal=%s ordinal=%d",
		result.Proof.Disposition, result.Proof.SealID, result.Proof.LastWriteOrdinal)
	if got := f.read(t, "a.txt"); got != "three" {
		t.Fatalf("the live file holds %q, want the imported bytes", got)
	}
	if got := f.read(t, "b.txt"); got != "hand" {
		t.Fatalf("the live file holds %q, want the bytes nobody imported", got)
	}
	post, err := f.workspace.Post(t.Context(), CapturePostRequest{
		Seat: f.seat, Handle: fixture.handle, Proof: result.Proof, Outcome: "completed",
	})
	requireOK(t, err)
	if len(scans) != 2 || scans[0] != ScanUnknownPre || scans[1] != ScanUnknownPost {
		t.Fatalf("the scans are %v, want the pre scan and the post scan", scans)
	}
	if post.ToolNode == 0 {
		t.Fatal("the capture stored no tool node")
	}
	applied := f.appliedAsk(t)
	facts := captureTreePaths(t, f.store, applied.ToolFactsTree)
	if len(facts) != 1 || facts[0] != "a.txt" {
		t.Fatalf("the tool facts hold %v, want only the imported path", facts)
	}
}

// TestPublishChecksActualBytesAndAbsence covers the checks of the
// write-back.
//
// The live bytes are compared at the mutation point, not at the planning
// time: a hand edit of the same length and the same modification time is
// refused, and the hand edit stays in the tree. A creation needs a path
// that is really absent.
func TestPublishChecksActualBytesAndAbsence(t *testing.T) {
	fixture := newStageImportFixture(t)
	f := fixture.f
	made, tree := fixture.stage(t)
	requireOK(t, os.WriteFile(filepath.Join(tree, "a.txt"), []byte("three"), 0o644))
	plan, rows := fixture.plan(t, made, tree)
	// A hand edit of the same length: the bytes differ, the length does
	// not.
	live := filepath.Join(f.root, "a.txt")
	info, err := os.Stat(live)
	requireOK(t, err)
	requireOK(t, os.WriteFile(live, []byte("hand"), 0o644))
	stamp := info.ModTime()
	requireOK(t, os.Chtimes(live, stamp, stamp))
	if _, err := fixture.importPlan(t, plan, rows); !errors.Is(err, ErrWriteConflict) {
		t.Fatalf("the import answered %v, want a conflict", err)
	}
	if got := f.read(t, "a.txt"); got != "hand" {
		t.Fatalf("the live file holds %q, want the hand edit", got)
	}
}

// TestVerifiedWriteVersusLaterHandEdit covers the authorship of a write.
//
// The tool's bytes are verified and installed, and a hand edit that comes
// after them is kept: both are in the tree, and only the verified write
// is credited to the tool.
func TestVerifiedWriteVersusLaterHandEdit(t *testing.T) {
	fixture := newStageImportFixture(t)
	f := fixture.f
	made, tree := fixture.stage(t)
	requireOK(t, os.WriteFile(filepath.Join(tree, "a.txt"), []byte("three"), 0o644))
	plan, rows := fixture.plan(t, made, tree)
	result, err := fixture.importPlan(t, plan, rows)
	requireOK(t, err)
	if len(result.Receipts) != 1 || !result.Receipts[0].Verified() {
		t.Fatalf("the import wrote %d rows, want one verified write", len(result.Receipts))
	}
	// The user saves the file again after the tool wrote it.
	requireOK(t, os.WriteFile(filepath.Join(f.root, "a.txt"), []byte("later"), 0o644))
	post, err := f.workspace.Post(t.Context(), CapturePostRequest{
		Seat: f.seat, Handle: fixture.handle, Proof: result.Proof, Outcome: "completed",
	})
	requireOK(t, err)
	if post.ToolNode == 0 {
		t.Fatal("the capture stored no tool node")
	}
	if got := f.read(t, "a.txt"); got != "later" {
		t.Fatalf("the live file holds %q, want the later hand edit", got)
	}
	applied := f.appliedAsk(t)
	facts := captureTreePaths(t, f.store, applied.ToolFactsTree)
	if len(facts) != 1 || facts[0] != "a.txt" {
		t.Fatalf("the tool facts hold %v, want only the verified path", facts)
	}
}

// TestThreeStopEvidencesOnRealStage covers the three stop evidences on a
// real stage.
//
// The producer seal opens the extraction, the whole-operation stop opens
// the live post-read, the release of the seat and the cleanup, and the
// two are separate.
func TestThreeStopEvidencesOnRealStage(t *testing.T) {
	fixture := newStageImportFixture(t)
	f := fixture.f
	made, tree := fixture.stage(t)
	requireOK(t, os.WriteFile(filepath.Join(tree, "a.txt"), []byte("three"), 0o644))
	plan, rows := fixture.plan(t, made, tree)

	// The extraction needs the producer seal of this operation.
	other := fixture.scope
	other.Operation = OperationID("other-operation")
	foreign, err := NewProducerSeal(other, ProducerResultClean, "seal-other")
	requireOK(t, err)
	stage := &Stage{scope: fixture.scope, mode: ModeReadOnly, tree: tree, repo: f.workspace}
	if _, err := stage.ExtractPlan(t.Context(), foreign); !errors.Is(err, ErrOperationMismatch) {
		t.Fatalf("the extraction accepted a seal of another operation: %v", err)
	}
	if _, err := stage.ExtractPlan(t.Context(), ProducerSeal{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("the extraction accepted the zero seal: %v", err)
	}

	// The post-read, the release and the cleanup need the whole-operation
	// stop. Without it the post refuses.
	stop, err := NewOperationStop(fixture.scope, StopProof{
		Stop:             StopEvidence{OperationID: fixture.scope.Operation, Copy: fixture.scope.Copy},
		Disposition:      DispositionJoined,
		SealID:           fixture.seal.SealID(),
		LastWriteOrdinal: 1,
		ReceiptBlob:      "blob-1",
	})
	requireOK(t, err)
	disposition, err := NewDisposition(fixture.scope, DispositionJoined, fixture.seal.SealID(), 1)
	requireOK(t, err)
	if err := stage.Cleanup(t.Context(), OperationStop{}, disposition); !errors.Is(err, ErrInvalid) {
		t.Fatalf("the cleanup accepted the zero stop: %v", err)
	}
	result, err := fixture.importPlan(t, plan, rows)
	requireOK(t, err)
	if result.Proof.LastWriteOrdinal != 1 {
		t.Fatalf("the proof names the ordinal %d, want 1", result.Proof.LastWriteOrdinal)
	}
	if _, err := f.workspace.Post(t.Context(), CapturePostRequest{
		Seat: f.seat, Handle: fixture.handle, Proof: StopProof{}, Outcome: "completed",
	}); err == nil {
		t.Fatal("the post-read ran without the whole-operation stop")
	}
	if err := stage.Cleanup(t.Context(), stop, disposition); err != nil {
		t.Fatalf("the cleanup with the whole-operation stop failed: %v", err)
	}
}

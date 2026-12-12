//go:build linux && amd64

package fileversion

import (
	"path/filepath"
	"testing"
)

// The production lane of the staged import.
//
// The lane a real call takes goes through the import of the stage: every
// row is checked against the live tree before the first file is touched,
// the missing parents of a new path are created as writes of their own,
// and the outcome carries the whole-operation stop proof.

// TestProductionLaneImportsThePlanAndProves covers the lane of a real
// call.
//
// A row that creates a file in a directory the live tree does not hold is
// imported: the parent is a write of its own and the file is the next
// one. The outcome carries the proof that opens the post-read.
func TestProductionLaneImportsThePlanAndProves(t *testing.T) {
	f := newCaptureFixture(t)
	scope, err := NewScanScope(f.root, Scope{
		RuleVersion: 1, MaxFileBytes: 1 << 20, MaxFiles: 64,
	}, nil)
	requireOK(t, err)
	handle, err := f.workspace.Prepare(t.Context(), f.unknownRequest(t, scope))
	requireOK(t, err)
	candidate := f.publishBlob(t, []byte("K"))
	rows := []PlanRow{{
		Path: "newdir/x.txt", AllowedActions: []string{"create"},
		ExpectedF:         FileState{Type: fileTypeAbsent},
		DesiredF:          &FileState{Type: fileTypeRegular, Blob: &candidate, Size: 1, Mode: 0o644},
		MaxNewBytes:       1 << 20,
		AllowedNewParents: []string{"newdir"},
	}}
	stage := f.newStage(t, rows)
	t.Logf("the lane imports the plan %s with the rows %+v", stage.plan.Digest(), rows)
	outcome, err := f.workspace.ImportStaged(t.Context(), CaptureImportRequest{
		Seat: f.seat, Handle: handle, Stage: stage,
		Command: Command{Path: "/bin/true", Args: []string{"true"}},
		Grant:   f.copyBackGrant(t, stage.plan.Digest()),
		Limits:  CaptureLimits{MaxPaths: 8, MaxWrites: 8, MaxFileBytes: 1 << 20},
	})
	requireOK(t, err)
	if len(outcome.Receipts) != 2 {
		t.Fatalf("the lane wrote %d rows, want the parent and the file: %+v",
			len(outcome.Receipts), outcome.Receipts)
	}
	if !outcome.Receipts[0].IsControlStep() {
		t.Fatalf("the first write is %q, want the control step of the parent", outcome.Receipts[0].Action)
	}
	for _, receipt := range outcome.Receipts {
		t.Logf("the write service installed %+v with the action %q", receipt.New, receipt.Action)
	}
	t.Logf("the whole-operation stop proof: disposition=%s seal=%s ordinal=%d",
		outcome.Proof.Disposition, outcome.Proof.SealID, outcome.Proof.LastWriteOrdinal)
	if got := f.read(t, "newdir/x.txt"); got != "K" {
		t.Fatalf("the live file holds %q, want the imported bytes", got)
	}
	t.Logf("the live tree holds the file at %s", filepath.Join(f.root, "newdir", "x.txt"))
	if outcome.Proof.LastWriteOrdinal != 2 {
		t.Fatalf("the proof names the ordinal %d, want 2", outcome.Proof.LastWriteOrdinal)
	}
	if outcome.Proof.SealID == "" || outcome.Proof.ReceiptBlob == "" {
		t.Fatalf("the outcome carries no whole-operation stop proof: %+v", outcome.Proof)
	}
}

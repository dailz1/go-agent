package fileversion

// The reproduction of the row 48 gate case "extraction error": the three
// durable facts of an automatic import held, the staged plan itself could
// not be read back, and the startup dereferenced the missing plan.

import (
	"errors"
	"testing"
)

// TestFix48ExtractionErrorKeepsTheCandidate: a staged call with a proven
// stop, a clean result and an importable seal whose stage returns no plan
// on extraction is kept for an explicit decision; the recovery returns
// the decision error and never the nil plan.
func TestFix48ExtractionErrorKeepsTheCandidate(t *testing.T) {
	ctx := t.Context()
	f := newCaptureFixture(t)
	scope, e := NewScanScope(f.root, Scope{RuleVersion: 1, OrdinaryIncludes: []string{"a.txt"}, MaxFileBytes: 1 << 20, MaxFiles: 64}, nil)
	requireOK(t, e)
	h, e := f.workspace.Prepare(ctx, f.unknownRequest(t, scope))
	requireOK(t, e)
	c := f.publishBlob(t, []byte("K"))
	desired := FileState{Type: fileTypeRegular, Blob: &c, Size: 1, Mode: 0644}
	a := f.rows[0]
	a.DesiredF = &desired
	st := f.newStage(t, []PlanRow{a})
	st.seal, e = NewProducerSeal(f.scopeOf(), ProducerResultClean, "seal-1")
	requireOK(t, e)
	x, e := f.workspace.ImportStaged(ctx, CaptureImportRequest{Seat: f.seat, Handle: h, Stage: st, Command: Command{Path: "/bin/true"}, Grant: f.copyBackGrant(t, st.plan.Digest())})
	requireOK(t, e)
	requireOK(t, f.workspace.recordStop(ctx, h, x.Proof))
	requireOK(t, f.seat.Release(ctx))
	// The same sealed stage, but its plan cannot be read back.
	st.plan = nil
	r, err := f.workspace.Recover(ctx, RecoveryOptions{Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Stage: func(slot string) (StageRunner, bool) { return st, true }})
	t.Logf("err=%v advanced=%v decisions=%d extractions=%d", err, r.Advanced, len(r.Decisions), st.extractions)
	if !errors.Is(err, ErrRecoveryDecisionRequired) && len(r.Decisions) == 0 {
		t.Fatalf("an unreadable staged plan advanced or passed silently: err=%v advanced=%v decisions=%d", err, r.Advanced, len(r.Decisions))
	}
	if len(r.Advanced) != 0 {
		t.Errorf("an unreadable staged plan advanced %d steps", len(r.Advanced))
	}
}

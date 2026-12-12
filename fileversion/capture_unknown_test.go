package fileversion

import (
	"context"
	"errors"
	"os"
	"testing"
)

// The tests of the unknown write set.
//
// The work runs once in the staging area, the producer is sealed before
// its output is read, the whole net plan is validated against the
// pre-image and the bounds, and the rows are imported one at a time
// through the write service. A refused call, a cancelled call and a
// failed producer import nothing.

// captureStage is a stand-in for the confined staging area. It counts the
// calls the capture lane makes, so a test can see what the lane did and
// what it did not do.
type captureStage struct {
	scope       StageScope
	plan        *Plan
	seal        ProducerSeal
	sealErr     error
	runErr      error
	runs        int
	extractions int
	cleanups    int
}

// Run admits the command once.
func (s *captureStage) Run(ctx context.Context, cmd Command) (Outcome, error) {
	s.runs++
	if s.runErr != nil {
		return Outcome{}, s.runErr
	}
	return Outcome{ExitCode: 0}, nil
}

// ProveStopped seals the producer.
func (s *captureStage) ProveStopped(ctx context.Context) (ProducerSeal, error) {
	if s.sealErr != nil {
		return ProducerSeal{}, s.sealErr
	}
	return s.seal, nil
}

// ExtractPlan returns the net change of the sealed stage.
func (s *captureStage) ExtractPlan(ctx context.Context, seal ProducerSeal) (*Plan, error) {
	s.extractions++
	if s.plan == nil {
		return nil, errMissingRecord
	}
	return s.plan, nil
}

// Cleanup releases the stage.
func (s *captureStage) Cleanup(ctx context.Context, stop OperationStop, end Disposition) error {
	s.cleanups++
	return nil
}

// scopeOf returns the staging scope of the fixture.
func (f *captureFixture) scopeOf() StageScope {
	return StageScope{
		Operation: captureOperation, Copy: f.copyState(), Root: f.root,
	}
}

// unknownRequest builds the Pre request of an unknown write set.
func (f *captureFixture) unknownRequest(t *testing.T, scope ScanScope) CaptureRequest {
	t.Helper()
	request := f.request()
	request.UnknownSet = true
	request.Targets = nil
	request.Scope = scope
	request.Grant.PlanOrScopeDigest = scope.Hash
	return request
}

// newStage builds the staging area double with one net plan.
func (f *captureFixture) newStage(t *testing.T, rows []PlanRow) *captureStage {
	t.Helper()
	scope := f.scopeOf()
	plan, err := NewPlan(scope, rows)
	requireOK(t, err)
	seal, err := NewProducerSeal(scope, ProducerResultClean, "seal-1")
	requireOK(t, err)
	return &captureStage{scope: scope, plan: &plan, seal: seal}
}

// copyBackGrant builds the host grant of the copy-back.
func (f *captureFixture) copyBackGrant(t *testing.T, digest string) Grant {
	t.Helper()
	return Grant{
		GrantID: "grant-copyback", Request: f.call.Request, RegistrationID: "reg-1",
		ArgsByteLength: f.call.ArgsByteLength, ArgsSHA256: f.call.ArgsSHA256,
		SourceC: f.copyState(), SourceV: VersionRef{LineID: f.line, NodeID: f.node},
		PlanOrScopeDigest: digest, ExpiryUTCns: f.grant.ExpiryUTCns,
	}
}

// publishBlob publishes a content object, the way a staging area does when
// it seals the candidate objects of its plan.
func (f *captureFixture) publishBlob(t *testing.T, data []byte) string {
	t.Helper()
	hash, _, _, tmp, err := f.store.stageObject(blobKind, Source{Data: data})
	requireOK(t, err)
	requireOK(t, f.workspace.withProject(t.Context(), func(idx *index) error {
		if err := f.store.publishObject(tmp, hash); err != nil {
			return err
		}
		info, err := os.Stat(f.store.objectPath(hash))
		if err != nil {
			return err
		}
		f.store.total += info.Size() - f.store.known[hash]
		f.store.known[hash] = info.Size()
		return nil
	}))
	return hash.String()
}

// objectExists reports whether a published object is still there.
func (f *captureFixture) objectExists(t *testing.T, name string) bool {
	t.Helper()
	hash, err := parseHash(name)
	requireOK(t, err)
	_, err = os.Stat(f.store.objectPath(hash))
	return err == nil
}

// TestUnknownSetTwoLiveScansAndUnknownProvenance covers an unknown write
// set.
//
// The Pre scans the scope and the Post scans it again: two live scans,
// never a diff against the staging area. The tool is credited with the
// imported path only, and an increment nobody proved is not credited to
// anybody.
func TestUnknownSetTwoLiveScansAndUnknownProvenance(t *testing.T) {
	f := newCaptureFixture(t)
	scope, err := NewScanScope(f.root, Scope{RuleVersion: 1, MaxFileBytes: 1 << 20, MaxFiles: 64}, nil)
	requireOK(t, err)
	scans := []ScanOccasion{}
	scanObserver = func(occasion ScanOccasion) { scans = append(scans, occasion) }
	t.Cleanup(func() { scanObserver = nil })
	handle, err := f.workspace.Prepare(t.Context(), f.unknownRequest(t, scope))
	requireOK(t, err)
	if len(scans) != 1 || scans[0] != ScanUnknownPre {
		t.Fatalf("the scans are %v, want the pre scan", scans)
	}
	candidate := f.publishBlob(t, []byte("K"))
	rows := []PlanRow{{
		Path: "a.txt", AllowedActions: []string{"replace"},
		ExpectedF:   FileState{Type: fileTypeRegular, Blob: blobPtr(contentHash([]byte("two")).String()), Size: 3, Mode: 0o644},
		DesiredF:    &FileState{Type: fileTypeRegular, Blob: &candidate, Size: 1, Mode: 0o644},
		MaxNewBytes: 1 << 20,
	}}
	stage := f.newStage(t, rows)
	outcome, err := f.workspace.ImportStaged(t.Context(), CaptureImportRequest{
		Seat: f.seat, Handle: handle, Stage: stage,
		Command: Command{Path: "/bin/true", Args: []string{"true"}},
		Grant:   f.copyBackGrant(t, stage.plan.Digest()),
		Limits:  CaptureLimits{MaxPaths: 8, MaxWrites: 8, MaxFileBytes: 1 << 20},
	})
	requireOK(t, err)
	if len(outcome.Receipts) != 1 || !outcome.Receipts[0].Verified() {
		t.Fatalf("the import wrote %d rows, want one verified write", len(outcome.Receipts))
	}
	if outcome.Proof.LastWriteOrdinal == 0 || outcome.Proof.SealID == "" {
		t.Fatalf("the import carried no whole-operation stop proof: %+v", outcome.Proof)
	}
	if got := f.read(t, "a.txt"); got != "K" {
		t.Fatalf("the live file holds %q, want the imported bytes", got)
	}
	result, err := f.workspace.Post(t.Context(), CapturePostRequest{
		Seat: f.seat, Handle: handle, Proof: outcome.Proof, Outcome: "completed",
	})
	requireOK(t, err)
	if len(scans) != 2 || scans[1] != ScanUnknownPost {
		t.Fatalf("the scans are %v, want the pre scan and the post scan", scans)
	}
	if result.ToolNode == 0 {
		t.Fatal("the capture stored no tool node")
	}
	applied := f.appliedAsk(t)
	facts := captureTreePaths(t, f.store, applied.ToolFactsTree)
	if len(facts) != 1 || facts[0] != "a.txt" {
		t.Fatalf("the tool facts hold %v, want only the imported path", facts)
	}
}

// TestUnknownWriterConfinedBoundedAndApproved covers the refusals of the
// import.
//
// A producer that cannot be sealed imports nothing, a grant that does not
// cover the digest of the plan is refused, a row outside the scope is
// blocked instead of imported, and a plan that is past the bounds is
// refused whole.
func TestUnknownWriterConfinedBoundedAndApproved(t *testing.T) {
	f := newCaptureFixture(t)
	scope, err := NewScanScope(f.root, Scope{
		RuleVersion: 1, OrdinaryIncludes: []string{"a.txt"},
		MaxFileBytes: 1 << 20, MaxFiles: 64,
	}, nil)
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
	// The producer cannot be sealed: nothing is imported.
	stage.sealErr = errors.New("the producer is still running")
	if _, err := f.workspace.ImportStaged(t.Context(), CaptureImportRequest{
		Seat: f.seat, Handle: handle, Stage: stage,
		Command: Command{Path: "/bin/true", Args: []string{"true"}},
		Grant:   f.copyBackGrant(t, stage.plan.Digest()),
		Limits:  CaptureLimits{MaxPaths: 8, MaxWrites: 8, MaxFileBytes: 1 << 20},
	}); err == nil {
		t.Fatal("the import ran without a producer seal")
	}
	if got := f.read(t, "a.txt"); got != "two" {
		t.Fatalf("the live file holds %q, want the untouched bytes", got)
	}
	stage.sealErr = nil
	// The grant does not cover the digest of the plan.
	if _, err := f.workspace.ImportStaged(t.Context(), CaptureImportRequest{
		Seat: f.seat, Handle: handle, Stage: stage,
		Command: Command{Path: "/bin/true", Args: []string{"true"}},
		Grant:   f.copyBackGrant(t, "other-digest"),
		Limits:  CaptureLimits{MaxPaths: 8, MaxWrites: 8, MaxFileBytes: 1 << 20},
	}); !errors.Is(err, ErrApprovalStale) {
		t.Fatalf("the import answered %v, want a stale approval", err)
	}
	if got := f.read(t, "a.txt"); got != "two" {
		t.Fatalf("the live file holds %q, want the untouched bytes", got)
	}
	// A row outside the scope is blocked instead of imported.
	outside := []PlanRow{
		rows[0],
		{
			Path: "b.txt", AllowedActions: []string{"create"},
			ExpectedF:   FileState{Type: fileTypeAbsent},
			DesiredF:    &FileState{Type: fileTypeRegular, Blob: &candidate, Size: 1, Mode: 0o644},
			MaxNewBytes: 1 << 20,
		},
	}
	// A plan that is past the bounds is refused whole.
	wide := f.newStage(t, outside)
	if _, err := f.workspace.ImportStaged(t.Context(), CaptureImportRequest{
		Seat: f.seat, Handle: handle, Stage: wide,
		Command: Command{Path: "/bin/true", Args: []string{"true"}},
		Grant:   f.copyBackGrant(t, wide.plan.Digest()),
		Limits:  CaptureLimits{MaxPaths: 8, MaxWrites: 1, MaxFileBytes: 1 << 20},
	}); err == nil {
		t.Fatal("the import ran with a plan that is past the bounds")
	}
	if got := f.read(t, "a.txt"); got != "two" {
		t.Fatalf("the live file holds %q, want the untouched bytes", got)
	}
	blocked := f.newStage(t, outside)
	outcome, err := f.workspace.ImportStaged(t.Context(), CaptureImportRequest{
		Seat: f.seat, Handle: handle, Stage: blocked,
		Command: Command{Path: "/bin/true", Args: []string{"true"}},
		Grant:   f.copyBackGrant(t, blocked.plan.Digest()),
		Limits:  CaptureLimits{MaxPaths: 8, MaxWrites: 8, MaxFileBytes: 1 << 20},
	})
	requireOK(t, err)
	if len(outcome.Receipts) != 1 {
		t.Fatalf("the import wrote %d rows, want the row inside the scope", len(outcome.Receipts))
	}
	if got := f.read(t, "a.txt"); got != "K" {
		t.Fatalf("the live file holds %q, want the imported bytes", got)
	}
	if f.exists(t, "b.txt") {
		t.Fatal("the row outside the scope was imported")
	}
}

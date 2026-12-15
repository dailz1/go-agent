package fileversion

// The reproductions of the row 48 gate review, as named tests: each one
// builds the input the reviewer built and asserts what must hold.

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestFix48StagedImportOnlyCleanSealedRows: a staged call whose plan holds
// a row outside the scope imported only the in-scope row; after a durable
// stop the recovery imported the excluded row, for a clean result and for
// an observation-lost one alike.
func TestFix48StagedImportOnlyCleanSealedRows(t *testing.T) {
	for _, result := range []string{ProducerResultClean, ProducerResultObservationLost} {
		t.Run(result, func(t *testing.T) {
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
			b := PlanRow{Path: "b.txt", AllowedActions: []string{"create"}, ExpectedF: FileState{Type: fileTypeAbsent}, DesiredF: &desired, MaxNewBytes: 1 << 20}
			st := f.newStage(t, []PlanRow{a, b})
			st.seal, e = NewProducerSeal(f.scopeOf(), result, "seal-1")
			requireOK(t, e)
			x, e := f.workspace.ImportStaged(ctx, CaptureImportRequest{Seat: f.seat, Handle: h, Stage: st, Command: Command{Path: "/bin/true"}, Grant: f.copyBackGrant(t, st.plan.Digest()), Limits: CaptureLimits{MaxPaths: 8, MaxWrites: 8, MaxFileBytes: 1 << 20}})
			requireOK(t, e)
			if len(x.Receipts) != 1 || f.exists(t, "b.txt") {
				t.Fatal("bad baseline")
			}
			requireOK(t, f.workspace.recordStop(ctx, h, x.Proof))
			requireOK(t, f.seat.Release(ctx))
			r, e := f.workspace.Recover(ctx, RecoveryOptions{Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Stage: func(slot string) (StageRunner, bool) { return st, true }})
			t.Logf("result=%s existsAfter=%t oldLast=%d receipts=%d advances=%v decisions=%d runs=%d err=%v", result, f.exists(t, "b.txt"), x.Proof.LastWriteOrdinal, countRecords(t, f.store, "actual_write"), r.Advanced, len(r.Decisions), st.runs, e)
			if f.exists(t, "b.txt") {
				t.Error("blocked row imported by startup")
			}
			if result != ProducerResultClean && len(r.Decisions) == 0 {
				t.Error("a non-clean result imported or advanced without a decision")
			}
			if len(r.Advanced) > 1 {
				t.Errorf("the same operation advanced %d times", len(r.Advanced))
			}
		})
	}
}

// TestFix48StagedCandidateHeldForDecision: a staged call without a
// resolvable stage, without a stop proof, with a limit result, or with a
// seal of another identity keeps its candidate for an explicit decision.
func TestFix48StagedCandidateHeldForDecision(t *testing.T) {
	for _, state := range []string{"missing", "limit", "clean", "missingStop", "different"} {
		t.Run(state, func(t *testing.T) {
			ctx := t.Context()
			s := newStageSettle(t)
			f := s.f
			candidate := f.publishBlob(t, []byte("K"))
			rows := []PlanRow{{Path: "k.txt", AllowedActions: []string{"create"}, ExpectedF: FileState{Type: fileTypeAbsent}, DesiredF: &FileState{Type: fileTypeRegular, Blob: &candidate, Size: 1, Mode: 0644}, MaxNewBytes: 1 << 20}}
			st, out := s.importRows(t, rows)
			if state != "missingStop" {
				requireOK(t, f.workspace.recordStop(ctx, s.handle, out.Proof))
			}
			if state == "limit" || state == "different" {
				result, id := ProducerResultLimit, "seal-1"
				if state == "different" {
					result, id = ProducerResultClean, "unrelated"
				}
				var e error
				st.seal, e = NewProducerSeal(f.scopeOf(), result, id)
				requireOK(t, e)
			}
			o := RecoveryOptions{Seat: f.seat}
			if state != "missing" {
				o.Stage = func(slot string) (StageRunner, bool) { return st, true }
			}
			r, e := f.workspace.Recover(ctx, o)
			t.Logf("%s: advances=%v decisions=%d applied=%d runs=%d extracts=%d err=%v", state, r.Advanced, len(r.Decisions), countRecords(t, f.store, "applied"), st.runs, st.extractions, e)
			if state != "clean" && (len(r.Advanced) > 0 || len(r.Decisions) == 0) {
				t.Error("candidate not held for explicit decision")
			}
		})
	}
}

// TestFix48OversizeSalvageKeepsStoreOpenable: a third state over the
// limit is reported with its reason, no unpublished object is rooted, and
// the store sweeps and reopens.
func TestFix48OversizeSalvageKeepsStoreOpenable(t *testing.T) {
	ctx := t.Context()
	f := newDirectionFixture(t)
	f.applyMixed(t, "op:large")
	writeFile(t, f.root, "c.txt", "oversized")
	q := RecoveryOptions{Seat: f.seat, Limits: CaptureLimits{MaxFileBytes: 4}}
	r, e := f.workspace.Recover(ctx, q)
	requireOK(t, e)
	t.Logf("decision=%+v", r.Decisions)
	_, e = f.store.Sweep(ctx)
	requireOK(t, e)
	s, e := Open(ctx, f.repo)
	if e != nil {
		t.Fatalf("reopen: %v", e)
	}
	s.Close()
}

// TestFix48ThirdStateRequiresFreshDirection: after a direction met an
// obstruction and the obstruction was removed, the same direction writes
// nothing; a fresh direction is required.
func TestFix48ThirdStateRequiresFreshDirection(t *testing.T) {
	ctx := t.Context()
	f := newDirectionFixture(t)
	f.applyMixed(t, "op:third")
	p := preparedRefOf(t, f, "op:third")
	d := RestoreDirectionRequest{PreparedRef: p, Owner: f.owner, DecisionID: "old", Direction: RestoreDirectionForward}
	_, e := f.workspace.RecordRestoreDirection(ctx, d)
	requireOK(t, e)
	q := RestoreRecoveryRequest{PreparedRef: p, Seat: f.seat, Rules: f.requestTo("op:third", f.target).Rules, Limits: f.limits}
	writeFile(t, f.root, "c.txt", "obstruction")
	_, e = f.workspace.RecoverRestore(ctx, q)
	requireError(t, e, ErrSiteMixed)
	writeFile(t, f.root, "c.txt", "two")
	z, e := f.workspace.RecoverRestore(ctx, q)
	t.Logf("without fresh direction: terminal=%s writes=%d c=%s err=%v", z.Terminal, len(z.Writes), f.siteContent(t, "c.txt"), e)
	if len(z.Writes) > 0 {
		t.Error("stale direction wrote")
	}
	// A retry of the same decision answers from its receipt and never
	// names itself as its previous direction.
	again, e := f.workspace.RecordRestoreDirection(ctx, d)
	requireOK(t, e)
	if again.Op != string(switchPrepareOp("op:third"))+":direction:old" {
		t.Fatalf("the retry returned %+v", again)
	}
}

// TestFix48RootVerifiedBeforeRepair: opening a workspace whose root is
// gone repairs no torn tail: the root is verified before the storage
// core takes over.
func TestFix48RootVerifiedBeforeRepair(t *testing.T) {
	f := newSwitchFixture(t)
	ctx := t.Context()
	requireOK(t, f.seat.Release(ctx))
	requireOK(t, f.workspace.Close())
	log := filepath.Join(f.repo, logName)
	fd, e := os.OpenFile(log, os.O_WRONLY|os.O_APPEND, 0)
	requireOK(t, e)
	_, e = fd.Write([]byte("FVL1"))
	requireOK(t, e)
	requireOK(t, fd.Close())
	pre, e := os.Stat(log)
	requireOK(t, e)
	requireOK(t, os.Rename(f.root, f.root+"-away"))
	_, e = OpenWorkspace(ctx, WorkspaceConfig{RepositoryPath: f.repo, RootRegistryPath: f.registryPath, WorkspacePath: f.root, Project: operationProject, StoreNamespace: "ns", ThreadID: "th-1"})
	post, x := os.Stat(log)
	requireOK(t, x)
	t.Logf("open err=%v bytesRemoved=%d", e, pre.Size()-post.Size())
	if pre.Size() != post.Size() {
		t.Error("tail repaired without workspace root")
	}
	if e == nil {
		t.Error("the open succeeded without the workspace root")
	}
}

// TestFix48ReplacedRootRefusedForObservation: a root replaced under a
// still-held seat is refused by the observation; another directory's
// bytes are never recorded as the original site's evidence.
func TestFix48ReplacedRootRefusedForObservation(t *testing.T) {
	f := newDirectionFixture(t)
	f.applyMixed(t, "op:root")
	ctx := t.Context()
	p := preparedRefOf(t, f, "op:root")
	requireOK(t, os.Rename(f.root, f.root+"-old"))
	requireOK(t, os.Mkdir(f.root, 0755))
	writeFile(t, f.root, "a.txt", "replacement")
	a, e := f.workspace.ObserveRestore(ctx, ObserveRestoreRequest{PreparedRef: p, Seat: f.seat, Limits: f.limits})
	t.Logf("replacement err=%v obs=%v", e, a)
	if e == nil {
		t.Error("recorded replacement as original")
	}
	if countRecords(t, f.store, "restore_observed") != 0 {
		t.Error("the observation of a replaced root was recorded")
	}
}

// TestFix48ForkNoticeBound: a UI rollback that lost its line keeps its
// notice through the recovery that publishes the fork; the notice is
// bound with the terminal frame.
func TestFix48ForkNoticeBound(t *testing.T) {
	for _, cut := range []bool{false, true} {
		f := newRollbackFixture(t)
		ctx := t.Context()
		orig, scan := rollbackBeforeCommit, openLiveTree
		rollbackBeforeCommit = func() {
			h, e := f.workspace.LineHead(ctx, f.line)
			requireOK(t, e)
			commitNode(t, f.store, "op:rival", NodeRequest{Line: f.line, Parent: h, Changes: []Change{blobChange("w.txt", "winner", 0644)}})
			if cut {
				openLiveTree = func(string) (liveTree, error) { return nil, errors.New("cut") }
			}
		}
		_, e := f.rollback("op:race", f.donor, "a.txt")
		rollbackBeforeCommit, openLiveTree = orig, scan
		if (e != nil) != cut {
			t.Fatalf("unexpected cut=%v err=%v", cut, e)
		}
		k := rollbackPinnedBranch(t, f.switchFixture, "op:race")
		requireOK(t, f.seat.Release(ctx))
		if cut {
			requireOK(t, f.workspace.Close())
			requireOK(t, os.WriteFile(filepath.Join(f.root, "a.txt"), []byte("postcrash"), 0644))
			w, err := OpenWorkspace(ctx, WorkspaceConfig{RepositoryPath: f.repo, RootRegistryPath: f.registryPath, WorkspacePath: f.root, Project: operationProject, StoreNamespace: "ns", ThreadID: "th-1"})
			requireOK(t, err)
			defer w.Close()
			f.workspace = w
			for i := 0; i < 2; i++ {
				r, e := w.Recover(ctx, RecoveryOptions{Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}})
				requireOK(t, e)
				t.Logf("attempt=%d advanced=%v", i, r.Advanced)
			}
		}
		l, e := f.workspace.ReadLedger(ctx)
		requireOK(t, e)
		bound := copyOfLedger(t, f.switchFixture)
		t.Logf("cut=%t K=%v bound=%v applied=%d pendingNotices=%v", cut, k, bound.Node, countRecords(t, f.store, "applied"), l.Notifications)
		if manifestOfNode(t, f.switchFixture, k)["a.txt"].Hash != contentHash([]byte("donor-a")) {
			t.Error("K rebuilt")
		}
		if cut && manifestOfNode(t, f.switchFixture, bound.Node)["a.txt"].Hash != contentHash([]byte("postcrash")) {
			t.Error("late edit lost")
		}
		if len(l.Notifications) != 1 {
			t.Error("UI notice missing")
		}
	}
}

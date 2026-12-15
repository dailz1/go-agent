package fileversion

// The next-level variants of the row 48 fix round: each finding pushed one
// step further than the reviewer's input.

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestFix48StagedRowBlockedAfterImport: a row the original import accepted
// is blocked at the recovery because its path now holds other bytes; the
// recovery writes neither that row nor anything else and the candidate
// stays for the decision.
func TestFix48StagedRowBlockedAfterImport(t *testing.T) {
	ctx := t.Context()
	f := newCaptureFixture(t)
	scope, e := NewScanScope(f.root, Scope{RuleVersion: 1, OrdinaryIncludes: []string{"a.txt", "c.txt"}, MaxFileBytes: 1 << 20, MaxFiles: 64}, nil)
	requireOK(t, e)
	h, e := f.workspace.Prepare(ctx, f.unknownRequest(t, scope))
	requireOK(t, e)
	c := f.publishBlob(t, []byte("K"))
	desired := FileState{Type: fileTypeRegular, Blob: &c, Size: 1, Mode: 0644}
	a := f.rows[0]
	a.DesiredF = &desired
	cc := PlanRow{Path: "c.txt", AllowedActions: []string{"create"}, ExpectedF: FileState{Type: fileTypeAbsent}, DesiredF: &desired, MaxNewBytes: 1 << 20}
	st := f.newStage(t, []PlanRow{a, cc})
	st.seal, e = NewProducerSeal(f.scopeOf(), ProducerResultClean, "seal-1")
	requireOK(t, e)
	x, e := f.workspace.ImportStaged(ctx, CaptureImportRequest{Seat: f.seat, Handle: h, Stage: st, Command: Command{Path: "/bin/true"}, Grant: f.copyBackGrant(t, st.plan.Digest()), Limits: CaptureLimits{MaxPaths: 8, MaxWrites: 8, MaxFileBytes: 1 << 20}})
	requireOK(t, e)
	requireOK(t, f.workspace.recordStop(ctx, h, x.Proof))
	requireOK(t, f.seat.Release(ctx))
	// The second accepted row's path now holds other bytes.
	writeFile(t, f.root, "c.txt", "occupant")
	r, e := f.workspace.Recover(ctx, RecoveryOptions{Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Stage: func(slot string) (StageRunner, bool) { return st, true }})
	t.Logf("receipts=%d c=%q advanced=%v decisions=%d err=%v", countRecords(t, f.store, "actual_write"), siteBytes(t, f.root, "c.txt"), r.Advanced, len(r.Decisions), e)
	if siteBytes(t, f.root, "c.txt") != "occupant" {
		t.Error("the blocked row was overwritten")
	}
	if len(r.Advanced) > 1 {
		t.Errorf("the same operation advanced %d times", len(r.Advanced))
	}
}

// TestFix48SalvageAtTheLimit: a third state exactly at the limit is
// salvaged and the store sweeps and reopens; an unset limit salvages too.
func TestFix48SalvageAtTheLimit(t *testing.T) {
	for _, limit := range []int64{10, 0} {
		ctx := t.Context()
		f := newDirectionFixture(t)
		f.applyMixed(t, "op:edge")
		writeFile(t, f.root, "c.txt", "exactly10!")
		_, e := f.workspace.Recover(ctx, RecoveryOptions{Seat: f.seat, Limits: CaptureLimits{MaxFileBytes: limit}})
		requireOK(t, e)
		salvaged := false
		requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
			for key, info := range idx.ext.records {
				if info.Kind != "restore_observed" {
					continue
				}
				var ask RestoreObservedAsk
				if idx.receiptInto(recordOp(key), "restore_observed", &ask, nil) == nil && ask.ObservedF != nil && ask.ObservedF.Blob != nil {
					if hash, err := parseHash(*ask.ObservedF.Blob); err == nil {
						if _, known := f.store.known[hash]; known {
							salvaged = true
						}
					}
				}
			}
			return nil
		}))
		_, e = f.store.Sweep(ctx)
		requireOK(t, e)
		s, e := Open(ctx, f.repo)
		if e != nil {
			t.Fatalf("limit %d: reopen: %v", limit, e)
		}
		s.Close()
		t.Logf("limit=%d salvaged=%t", limit, salvaged)
		if !salvaged {
			t.Errorf("limit %d: the third state at the limit was not salvaged", limit)
		}
	}
}

// TestFix48FreshDirectionAfterObstruction: after the obstruction is
// removed, a direction against the current observation digest proceeds
// and a direction against a stale digest records nothing.
func TestFix48FreshDirectionAfterObstruction(t *testing.T) {
	ctx := t.Context()
	f := newDirectionFixture(t)
	f.applyMixed(t, "op:fresh")
	p := preparedRefOf(t, f, "op:fresh")
	_, e := f.workspace.RecordRestoreDirection(ctx, RestoreDirectionRequest{PreparedRef: p, Owner: f.owner, DecisionID: "d1", Direction: RestoreDirectionForward})
	requireOK(t, e)
	writeFile(t, f.root, "c.txt", "obstruction")
	_, e = f.workspace.RecoverRestore(ctx, RestoreRecoveryRequest{PreparedRef: p, Seat: f.seat, Rules: f.requestTo("op:fresh", f.target).Rules, Limits: f.limits})
	requireError(t, e, ErrSiteMixed)
	writeFile(t, f.root, "c.txt", "two")
	_, e = f.workspace.RecoverRestore(ctx, RestoreRecoveryRequest{PreparedRef: p, Seat: f.seat, Rules: f.requestTo("op:fresh", f.target).Rules, Limits: f.limits})
	requireError(t, e, ErrDirectionSpent)
	// The report names the fresh decision with the current digest.
	r, e := f.workspace.Recover(ctx, RecoveryOptions{Seat: f.seat, Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Rules: f.requestTo("op:fresh", f.target).Rules, Limits: f.limits})
	requireOK(t, e)
	var digest string
	for _, d := range r.Decisions {
		if d.Kind == DecisionRestoreDirection {
			digest = observationDigestOf(d.Expected)
		}
	}
	_, e = f.workspace.RecordRestoreDirection(ctx, RestoreDirectionRequest{PreparedRef: p, Owner: f.owner, DecisionID: "d2", Direction: RestoreDirectionForward, ExpectedObservation: "stale"})
	requireError(t, e, ErrDirectionStale)
	ref, e := f.workspace.RecordRestoreDirection(ctx, RestoreDirectionRequest{PreparedRef: p, Owner: f.owner, DecisionID: "d2", Direction: RestoreDirectionForward, ExpectedObservation: digest})
	requireOK(t, e)
	if ref.Op != string(switchPrepareOp("op:fresh"))+":direction:d2" {
		t.Fatalf("the fresh direction returned %+v", ref)
	}
	z, e := f.workspace.RecoverRestore(ctx, RestoreRecoveryRequest{PreparedRef: p, Seat: f.seat, Rules: f.requestTo("op:fresh", f.target).Rules, Limits: f.limits})
	t.Logf("fresh direction: terminal=%s writes=%d err=%v", z.Terminal, len(z.Writes), e)
	requireOK(t, e)
	if z.Terminal != "committed" {
		t.Fatalf("the fresh direction ended %q, want committed", z.Terminal)
	}
}

// siteBytes returns the bytes a path of the root holds, "" when absent.
func siteBytes(t *testing.T, root, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, name))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	requireOK(t, err)
	return string(data)
}

// observationDigestOf pulls the observation digest out of a decision's
// expected state.
func observationDigestOf(expected string) string {
	start := len("\"observation\":\"") + indexOf(expected, "\"observation\":\"")
	if start < len("\"observation\":\"") {
		return ""
	}
	rest := expected[start:]
	end := indexOf(rest, "\"")
	return rest[:end]
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// TestFix48ReplacedRootAtOpen: a registered root replaced by another
// directory is refused at open, and the torn tail is repaired by nothing.
func TestFix48ReplacedRootAtOpen(t *testing.T) {
	f := newSwitchFixture(t)
	ctx := t.Context()
	requireOK(t, f.seat.Release(ctx))
	requireOK(t, f.workspace.Close())
	log := filepath.Join(f.repo, logName)
	pre, e := os.Stat(log)
	requireOK(t, e)
	fd, e := os.OpenFile(log, os.O_WRONLY|os.O_APPEND, 0)
	requireOK(t, e)
	_, e = fd.Write([]byte("FVL1"))
	requireOK(t, e)
	requireOK(t, fd.Close())
	requireOK(t, os.Rename(f.root, f.root+"-away"))
	requireOK(t, os.Mkdir(f.root, 0755))
	_, e = OpenWorkspace(ctx, WorkspaceConfig{RepositoryPath: f.repo, RootRegistryPath: f.registryPath, WorkspacePath: f.root, Project: operationProject, StoreNamespace: "ns", ThreadID: "th-1"})
	post, x := os.Stat(log)
	requireOK(t, x)
	t.Logf("replaced root: open err=%v bytesRemoved=%d", e, pre.Size()-post.Size())
	if e == nil {
		t.Error("the open succeeded on a replaced root")
	}
	if pre.Size() != post.Size() {
		t.Error("tail repaired on a replaced root")
	}
}

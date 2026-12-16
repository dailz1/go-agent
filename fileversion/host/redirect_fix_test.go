package host

// The fix-round tests of the redirect lane: the gate's inputs of row 47
// (attempt 2), each reproduced as a named test first, and the variants
// the fix constructed from them. The fixture and the helpers are those of
// redirect_test.go.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/store"
)

// alterDoneStore rewrites the payload of the kernel's Done record below
// the session wrapper, after the wrapper recorded the fingerprint of the
// bytes the kernel proposed: the row that lands is not the row that was
// proposed.
type alterDoneStore struct {
	DurableStore
	once sync.Once
}

func (s *alterDoneStore) Append(ctx context.Context, thread string, expected int64, records ...store.Record) (int64, error) {
	for i := range records {
		if records[i].Kind != store.KindAgentEvent || !strings.Contains(string(records[i].Payload), `"type":"done"`) {
			continue
		}
		s.once.Do(func() { records[i].Payload = []byte(`{"type":"not_done","version":1,"payload":{}}`) })
	}
	return s.DurableStore.Append(ctx, thread, expected, records...)
}

// countKindOf counts one kind in a list of kinds.
func countKindOf(list []string, kind string) int {
	n := 0
	for _, item := range list {
		if item == kind {
			n++
		}
	}
	return n
}

// loseLease replaces the ownership lease of the session store, as a
// second host taking the store over would leave it.
func loseLease(t *testing.T, f *redirectFixture) {
	t.Helper()
	lease := filepath.Join(f.store, ownershipLeaseName)
	replacement := filepath.Join(f.store, "replacement")
	if err := os.WriteFile(replacement, nil, 0o600); err != nil {
		t.Fatalf("write the replacement lease: %v", err)
	}
	if err := os.Rename(replacement, lease); err != nil {
		t.Fatalf("replace the ownership lease: %v", err)
	}
}

// cutAt cuts the lane at a durable stage and returns the status the cut
// left.
func cutAt(t *testing.T, f *redirectFixture, stage string) OperationStatus {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	previous := redirectSeam
	redirectSeam = func(at string) {
		previous(at)
		if at == stage {
			cancel()
		}
	}
	status, err := f.redirectIn(ctx, t)
	if err != nil {
		t.Fatalf("the cut at %s returned %v", stage, err)
	}
	redirectSeam = previous
	return status
}

// TestFixLateFreezeKeepsTheSeatUntilD reproduces 47b,e: the freeze lands
// while the ordinary finish of the run is inside its end scan, past the
// snapshot the finish took; the refused ordinary finish must not release
// the seat, and the redirect must still finish the files and reach D.
func TestFixLateFreezeKeepsTheSeatUntilD(t *testing.T) {
	f := newRedirectFixture(t, nil)
	f.provider.gate = nil
	entered, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	previous := scanEndWorkspace
	scanEndWorkspace = func(ctx context.Context, w *fileversion.Workspace, seat *fileversion.Seat, req fileversion.ScanRequest) (fileversion.ScanResult, error) {
		first.Do(func() { close(entered); <-release })
		return previous(ctx, w, seat, req)
	}
	t.Cleanup(func() { scanEndWorkspace = previous })
	// The lane holds at S: the seat must still be there, as the gate's
	// "released seat" probe checks.
	f.atStage = fileversion.RedirectStageS
	_, runDone := f.start(t, "late")
	<-entered
	statusCh := make(chan OperationStatus, 1)
	go func() {
		st, _ := f.redirectIn(context.Background(), t)
		statusCh <- st
	}()
	waitFor(t, func() bool { return f.trace.count("seam:W") == 1 })
	close(release)
	<-runDone
	waitFor(t, func() bool { return f.trace.count("seam:S") == 1 })
	second, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "second", HostRequestID: "late-second"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	bounded, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := second.Run(bounded); !errors.Is(err, fileversion.ErrBusy) {
		t.Fatalf("the seat was released before the completion frame: %v", err)
	}
	close(f.hold)
	status := <-statusCh
	if status.Done && status.Err == nil && f.session.LastRedirect().Stage == fileversion.RedirectStageD && f.session.LastRedirect().Savepoint.Saved {
		return
	}
	t.Fatalf("the late freeze lost the seat: done=%v err=%v facts=%+v", status.Done, status.Err, f.session.LastRedirect())
}

// TestFixCompetingRequestIsRefused reproduces 47b: after a cut at P a
// request with another target and reason for the same frozen duty is
// refused and settles nothing; the identical retry is progress only.
func TestFixCompetingRequestIsRefused(t *testing.T) {
	f := newRedirectFixture(t, nil)
	_, _ = f.start(t, "competing")
	if status := cutAt(t, f, fileversion.RedirectStageP); status.Done {
		t.Fatal("the cut at P completed")
	}
	other := RedirectRequest{Thread: "th-1", Target: fileversion.VersionRef{LineID: f.line, NodeID: f.node}, Reason: "another target"}
	_, err := f.session.CancelAndRedirect(t.Context(), other)
	if err == nil || !errors.Is(err, fileversion.ErrRedirectConflict) {
		t.Fatalf("the competing request returned %v, want the conflict refusal", err)
	}
	if f.state(t).Stage != fileversion.RedirectStageP || f.trace.count("settle:") != 0 {
		t.Fatalf("the competing request moved the redirect to %q or settled %d times", f.state(t).Stage, f.trace.count("settle:"))
	}
	// The identical request is progress only: it never settles a second
	// time and never writes a second token.
	requireDone(t, f.redirect(t), nil)
	if tokens := countKind(f.records(t), "redirect_token"); tokens != 1 || f.trace.count("settle:") != 1 {
		t.Fatalf("the retry wrote %d tokens and settled %d times, want one each", tokens, f.trace.count("settle:"))
	}
}

// TestFixAlteredDonePayloadIsRefused reproduces 47d: the Done row that
// lands differs from the bytes the wrapper fingerprinted; the redirect
// must refuse the natural confirmation and confirm nothing.
func TestFixAlteredDonePayloadIsRefused(t *testing.T) {
	f := newRedirectFixture(t, func(raw DurableStore) DurableStore { return &alterDoneStore{DurableStore: raw} })
	f.atStage = fileversion.RedirectStageW
	run, runDone := f.start(t, "altered")
	statusCh := make(chan OperationStatus, 1)
	go func() {
		st, _ := f.redirectIn(context.Background(), t)
		statusCh <- st
	}()
	waitFor(t, func() bool { return f.trace.count("seam:W") == 1 })
	close(f.provider.gate)
	if err := <-runDone; err != nil {
		t.Fatalf("the natural run returned %v", err)
	}
	if _, ok := run.expectationOf(fileversion.SessionRoleTerminal); !ok {
		t.Fatal("the wrapper recorded no terminal expectation")
	}
	close(f.hold)
	status := <-statusCh
	if status.Done || len(f.proofs.synced) != 0 || countKind(f.records(t), "redirect_confirmed") != 0 {
		t.Fatalf("an altered Done was confirmed: done=%v synced=%v", status.Done, f.proofs.synced)
	}
}

// TestFixProjectLockSpansTheSettlement reproduces 47c: while the
// settlement runs, the project lock of the session is held, so no other
// call into the version layer gets through.
func TestFixProjectLockSpansTheSettlement(t *testing.T) {
	f := newRedirectFixture(t, nil)
	_, _ = f.start(t, "span")
	var probeErr error
	previous := settleThread
	settleThread = func(ctx context.Context, a *agent.Agent, token agent.SettlementToken) error {
		bounded, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		_, probeErr = f.session.workspace.ReadLedger(bounded)
		return previous(ctx, a, token)
	}
	t.Cleanup(func() { settleThread = previous })
	requireDone(t, f.redirect(t), nil)
	if probeErr == nil {
		t.Fatal("the project lock was free while the settlement ran")
	}
}

// TestFixOwnershipLossAtPStopsTheSettlement reproduces 47c: the lease of
// the session store lost at P stops the retry before it settles; the
// redirect stays in P with the unconfirmed report.
func TestFixOwnershipLossAtPStopsTheSettlement(t *testing.T) {
	f := newRedirectFixture(t, nil)
	_, _ = f.start(t, "lease")
	if status := cutAt(t, f, fileversion.RedirectStageP); status.Done {
		t.Fatal("the cut at P completed")
	}
	loseLease(t, f)
	status := f.redirect(t)
	requireReport(t, status, nil, ReportSettlementUnconfirmed, fileversion.ErrRedirectSettlementUnconfirmed)
	if f.trace.count("settle:") != 0 || f.state(t).Stage != fileversion.RedirectStageP {
		t.Fatalf("the retry without ownership settled %d times and left the redirect at %q", f.trace.count("settle:"), f.state(t).Stage)
	}
}

// TestFixSuccessorTupleIsRefused reproduces 47g: the original run has no
// retained token and is settled outside the lane; a successor run on the
// same thread is what the inspection shows, and its tuple must never
// settle under the old redirect.
func TestFixSuccessorTupleIsRefused(t *testing.T) {
	f := newRedirectFixture(t, nil)
	previous := keepExitToken
	keepExitToken = func() bool { return false }
	t.Cleanup(func() { keepExitToken = previous })
	_, _ = f.start(t, "original")
	if status := cutAt(t, f, "joined"); status.Done {
		t.Fatal("the cut at joined completed")
	}
	target, err := f.session.managed.SettlementTarget(t.Context(), "th-1")
	if err != nil {
		t.Fatalf("SettlementTarget: %v", err)
	}
	if err := f.session.managed.SettleThread(t.Context(), *target); err != nil {
		t.Fatalf("SettleThread: %v", err)
	}
	calls := f.provider.callCount()
	successor, stop := context.WithCancel(context.Background())
	go func() { _, _ = f.session.managed.Run(successor, "second", agent.WithThread("th-1")) }()
	waitFor(t, func() bool { return f.provider.callCount() > calls })
	stop()
	waitFor(t, func() bool {
		_, err := f.session.managed.SettlementTarget(context.Background(), "th-1")
		return err == nil
	})
	inspection, err := f.session.InspectSettlement(t.Context())
	if err != nil {
		t.Fatalf("InspectSettlement: %v", err)
	}
	if inspection.Target != nil || inspection.OriginalRun != target.RunID {
		t.Fatalf("the inspection shows the successor %+v as the target of the duty of the run %q", inspection.Target, target.RunID)
	}
	tuple, err := f.session.managed.SettlementTarget(context.Background(), "th-1")
	if err != nil || tuple.RunID == target.RunID {
		t.Fatalf("the successor tuple: %v %v", tuple, err)
	}
	status, err := f.session.SettleInspected(t.Context(), SettlementDecision{DecisionID: "d-successor", Expected: fileversion.SessionToken{ThreadID: tuple.ThreadID, RunID: tuple.RunID, ExpectedHead: tuple.ExpectedHead}, Choice: fileversion.DecisionSettleInspectedRun})
	if err == nil || !errors.Is(err, fileversion.ErrRedirectConflict) || status.Done || f.trace.count("settle:") != 0 {
		t.Fatalf("a successor's tuple settled under the old redirect: done=%v err=%v settles=%d", status.Done, err, f.trace.count("settle:"))
	}
	if got := kinds(f.history(t)); countKindOf(got, store.KindRunCancelled) != 1 {
		t.Fatalf("the thread holds %v, want only the external cancellation", got)
	}
	if f.state(t).Stage != fileversion.RedirectStageW {
		t.Fatalf("the old redirect moved to %q", f.state(t).Stage)
	}
}

// TestFixSupersededDecisionNeverWrites reproduces 47g: decision A's
// settlement fails before its confirmation, B supersedes A with the
// quarantine, and a retry of A must authorize nothing.
func TestFixSupersededDecisionNeverWrites(t *testing.T) {
	f := newRedirectFixture(t, nil)
	previous := keepExitToken
	keepExitToken = func() bool { return false }
	t.Cleanup(func() { keepExitToken = previous })
	_, _ = f.start(t, "superseded")
	cutAt(t, f, "joined")
	inspection, err := f.session.InspectSettlement(t.Context())
	if err != nil || inspection.Target == nil {
		t.Fatalf("InspectSettlement: %+v %v", inspection, err)
	}
	previousSettle := settleThread
	failed := false
	settleThread = func(ctx context.Context, a *agent.Agent, token agent.SettlementToken) error {
		if !failed {
			failed = true
			return errors.New("the session store is unreachable")
		}
		return previousSettle(ctx, a, token)
	}
	t.Cleanup(func() { settleThread = previousSettle })
	if status, err := f.session.SettleInspected(t.Context(), SettlementDecision{DecisionID: "a", Expected: *inspection.Target, Choice: fileversion.DecisionSettleInspectedRun}); err != nil || status.Done {
		t.Fatalf("the failing settlement of A returned %v / %v", status, err)
	}
	if f.state(t).Stage != fileversion.RedirectStageW {
		t.Fatalf("A left the redirect at %q", f.state(t).Stage)
	}
	if status, err := f.session.SettleInspected(t.Context(), SettlementDecision{DecisionID: "b", Expected: *inspection.Target, Choice: fileversion.DecisionQuarantineThread, Supersedes: "a"}); err != nil || status.Done {
		t.Fatalf("the quarantine B returned %v / %v", status, err)
	}
	settles := f.trace.count("settle:")
	status, err := f.session.SettleInspected(t.Context(), SettlementDecision{DecisionID: "a", Expected: *inspection.Target, Choice: fileversion.DecisionSettleInspectedRun})
	refused := err != nil || status.Err != nil && errors.Is(status.Err, fileversion.ErrRedirectConflict)
	if !refused || status.Done || f.trace.count("settle:") != settles || slices.Contains(kinds(f.history(t)), store.KindRunCancelled) {
		t.Fatalf("the superseded A settled: done=%v err=%v status=%v settles=%d history=%v", status.Done, err, status.Err, f.trace.count("settle:"), kinds(f.history(t)))
	}
	if f.state(t).Stage != fileversion.RedirectStageW {
		t.Fatalf("the redirect moved to %q behind a quarantine", f.state(t).Stage)
	}
}

// TestFixInspectAfterDRefuses reproduces the NOTE on the decision API: an
// inspection after D reports the completion instead of dereferencing the
// run the lane no longer holds.
func TestFixInspectAfterDRefuses(t *testing.T) {
	f := newRedirectFixture(t, nil)
	_, _ = f.start(t, "after-d")
	requireDone(t, f.redirect(t), nil)
	inspection, err := f.session.InspectSettlement(t.Context())
	if err == nil || inspection.Target != nil {
		t.Fatalf("the inspection after D returned %+v, %v; want the refusal of a completed redirect", inspection, err)
	}
}

// TestFixFreshSessionContinuesEachStage reproduces 47f: the stores are
// reopened under fresh ownership after a cut at each durable stage, and
// the new session continues the redirect from its records to D without
// the old run: W recovers the token from the exit record, P settles with
// the stored tuple, S finishes the files, D returns the completion. The
// startup recovery itself is row 48's; its seam stands in as done.
func TestFixFreshSessionContinuesEachStage(t *testing.T) {
	for _, stage := range []string{"joined", fileversion.RedirectStageP, fileversion.RedirectStageS} {
		t.Run(stage, func(t *testing.T) {
			f := newRedirectFixture(t, nil)
			run, runDone := f.start(t, "reopen-"+stage)
			old := f.session
			if status := cutAt(t, f, stage); status.Done {
				t.Fatalf("the cut at %s completed", stage)
			}
			<-runDone
			if run.seatOf() != nil {
				if err := run.seatOf().Release(t.Context()); err != nil {
					t.Fatalf("release the seat: %v", err)
				}
			}
			if err := old.store.Release(); err != nil {
				t.Fatalf("release the ownership: %v", err)
			}
			if err := old.workspace.Close(); err != nil {
				t.Fatalf("close the workspace: %v", err)
			}
			previous := startSession
			startSession = func(ctx context.Context, workspace *fileversion.Workspace) (fileversion.StartupReport, error) {
				return fileversion.StartupReport{}, nil
			}
			t.Cleanup(func() { startSession = previous })
			fresh, err := Open(t.Context(), f.config(f.ownStore(t, f.store)))
			if err != nil {
				t.Fatalf("reopen the session: %v", err)
			}
			t.Cleanup(func() { _ = fresh.Close(t.Context()) })
			settles := f.trace.count("settle:")
			status, err := fresh.CancelAndRedirect(t.Context(), RedirectRequest{Thread: "th-1"})
			if err != nil || !status.Done {
				t.Fatalf("the fresh session stopped at %+v / %v", status, err)
			}
			if stage != "joined" && f.trace.count("settle:") != settles && stage == fileversion.RedirectStageS {
				t.Fatalf("the fresh session settled again in S")
			}
			if finishes := countKind(f.records(t), "obligation_finish"); finishes != 1 {
				t.Fatalf("the ledger holds %d finish frames, want one", finishes)
			}
		})
	}
}

// dropRowStore refuses to land the run_cancelled record the first time:
// the row the settlement wrote is lost before anyone confirmed it.
type dropRowStore struct {
	DurableStore
	dropped bool
}

func (s *dropRowStore) Append(ctx context.Context, thread string, expected int64, records ...store.Record) (int64, error) {
	if !s.dropped {
		for _, record := range records {
			if record.Kind == store.KindRunCancelled {
				s.dropped = true
				return 0, errors.New("the run_cancelled record did not land")
			}
		}
	}
	return s.DurableStore.Append(ctx, thread, expected, records...)
}

// countingStore counts the reads and confirmations a store receives.
type countingStore struct {
	DurableStore
	calls int
}

func (c *countingStore) History(ctx context.Context, thread string, from int64) ([]store.Record, error) {
	c.calls++
	return c.DurableStore.History(ctx, thread, from)
}

func (c *countingStore) SyncThreadRecord(ctx context.Context, thread string, rec store.Record) error {
	c.calls++
	return c.DurableStore.SyncThreadRecord(ctx, thread, rec)
}

// TestFixSettlementIgnoresASameNameStore reproduces the oracle the gate
// asked for: a second store that holds a thread of the same name with a
// decoy cancellation of the same run is never read or confirmed; the
// lane settles against the session's own store only.
func TestFixSettlementIgnoresASameNameStore(t *testing.T) {
	f := newRedirectFixture(t, nil)
	run, _ := f.start(t, "same-name")
	decoyDir := filepath.Join(f.root, "decoy")
	if err := os.MkdirAll(decoyDir, 0o755); err != nil {
		t.Fatalf("create the decoy directory: %v", err)
	}
	decoy, err := store.NewJSONL(filepath.Join(decoyDir, "threads"))
	if err != nil {
		t.Fatalf("open the decoy store: %v", err)
	}
	t.Cleanup(func() { _ = decoy.Close() })
	counted := &countingStore{DurableStore: decoy}
	history := f.history(t)
	if len(history) == 0 {
		t.Fatal("the thread holds no start record to mirror")
	}
	if _, err := counted.Append(t.Context(), "th-1", 0, history[0]); err != nil {
		t.Fatalf("mirror the start into the decoy: %v", err)
	}
	requireDone(t, f.redirect(t), nil)
	if counted.calls != 0 {
		t.Fatalf("the lane read or confirmed the same-name store %d times", counted.calls)
	}
	if len(f.proofs.synced) != 1 || f.proofs.synced[0].Kind != store.KindRunCancelled {
		t.Fatalf("the lane confirmed %v, want the run_cancelled row of the session's store", f.proofs.synced)
	}
	_ = run
}

// TestFixLostRowAndSyncFailures models the two unsynced-row outcomes and
// the two sync failure sites: a cancellation row that never landed is
// written again by the retry with the same token; a row that landed but
// whose file or directory chain did not sync keeps the redirect in P
// with the unconfirmed report, whatever the failure site.
func TestFixLostRowAndSyncFailures(t *testing.T) {
	t.Run("row lost", func(t *testing.T) {
		f := newRedirectFixture(t, func(raw DurableStore) DurableStore { return &dropRowStore{DurableStore: raw} })
		_, _ = f.start(t, "lost")
		requireReport(t, f.redirect(t), nil, ReportSettlementUnconfirmed, fileversion.ErrRedirectSettlementUnconfirmed)
		if f.state(t).Stage != fileversion.RedirectStageP || countKind(f.records(t), "redirect_confirmed") != 0 {
			t.Fatalf("the lost row advanced the redirect to %q", f.state(t).Stage)
		}
		first := append([]agent.SettlementToken(nil), f.tokens...)
		requireDone(t, f.redirect(t), nil)
		if len(f.tokens) != 2 || f.tokens[1] != first[0] {
			t.Fatalf("the retry settled with %v, want the token of the first attempt %v", f.tokens, first)
		}
	})
	for _, site := range []struct {
		name string
		err  error
	}{
		{"file sync", errors.New(`sync thread "th-1": fsync: input/output error`)},
		{"directory chain sync", errors.New(`sync dir "/x": fsync: input/output error`)},
	} {
		t.Run(site.name, func(t *testing.T) {
			f := newRedirectFixture(t, nil)
			_, _ = f.start(t, "sync-"+strings.ReplaceAll(site.name, " ", "-"))
			// The failure is installed after the invocation established:
			// its start was confirmed before, as a live run would have it.
			f.proofs.syncErr = site.err
			requireReport(t, f.redirect(t), nil, ReportSettlementUnconfirmed, fileversion.ErrRedirectSettlementUnconfirmed)
			if f.state(t).Stage != fileversion.RedirectStageP || countKind(f.records(t), "redirect_confirmed") != 0 {
				t.Fatalf("a %s failure advanced the redirect to %q", site.name, f.state(t).Stage)
			}
		})
	}
}

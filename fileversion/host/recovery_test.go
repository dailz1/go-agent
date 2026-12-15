package host

// The tests of the recovery entry of the session.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/store"
)

// awaitJoined waits until the finishing work of the run ended: a cut at a
// durable stage returns while the run's finish still runs beside it.
func awaitJoined(t *testing.T, run *Run) {
	t.Helper()
	select {
	case <-run.finished:
	case <-time.After(30 * time.Second):
		t.Fatal("the run of the previous holder did not finish")
	}
}

// cutRedirectAt freezes the thread of the fixture's run and cuts the redirect at
// the stage, as a process death would: the lane returns at the stage with
// the thread frozen and the run's finishing work still beside it.
func cutRedirectAt(t *testing.T, f *redirectFixture, stage string) {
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
	redirectSeam = previous
	if err != nil {
		t.Fatalf("the cut at %s returned %v", stage, err)
	}
	if status.Done || f.state(t).Stage != stage || !f.state(t).Frozen {
		t.Fatalf("the cut at %s left done=%v stage=%q frozen=%v", stage, status.Done, f.state(t).Stage, f.state(t).Frozen)
	}
}

// TestRecoverColdSessionWalksFrozenRedirect covers the restart of a process
// that froze a thread, recorded its token and died before the settlement:
// the run of the previous holder is gone, its duty stays open and frozen
// at P. The recovery of a session without a live run adopts the duty with a
// cold run, settles with the recorded token, confirms, finishes the files
// and lets the frame lift the freeze. The admission passes again only after
// that. The admission reads the recovery-only flag of the session.
func TestRecoverColdSessionWalksFrozenRedirect(t *testing.T) {
	f := newRedirectFixture(t, nil)
	run, _ := f.start(t, "cold-restart")
	cutRedirectAt(t, f, fileversion.RedirectStageP)
	awaitJoined(t, run)
	// The previous process is gone: its run holds no seat and the session
	// owns no work. The ledger keeps the open duty, the recorded token and
	// the frozen thread.
	run.releaseSeat(context.WithoutCancel(context.Background()))
	f.session.release(run)
	if f.session.currentRun() != nil {
		t.Fatal("the session still owns a run")
	}
	report, err := f.session.Recover(context.Background())
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if report.Blocking || len(report.Decisions) != 0 {
		t.Fatalf("the recovery left %+v blocking with %d decisions, want the redirect walked", report, len(report.Decisions))
	}
	found := false
	for _, op := range report.Recovered {
		if op == "redirect" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the recovery settled %v, want the redirect among them", report.Recovered)
	}
	// The walk reached D: the frame that closes the duty lifted the freeze,
	// and the survey after it lists no redirect step.
	for _, step := range report.Steps {
		if step.Kind == "redirect_freeze" {
			t.Fatalf("the survey after the walk still lists the redirect %q", step.Op)
		}
	}
	if f.trace.count("seam:"+fileversion.RedirectStageD) != 1 {
		t.Fatalf("the walk reached D %d times, want once", f.trace.count("seam:"+fileversion.RedirectStageD))
	}
	// The cut at P came after the token record and before the kernel
	// settlement: the cold run settled exactly once.
	if countKind(f.records(t), "obligation_finish") != 1 || f.trace.count("settle:") != 1 {
		t.Fatalf("the recovery finished %d times and settled %d times, want once each",
			countKind(f.records(t), "obligation_finish"), f.trace.count("settle:"))
	}
	starts := 0
	for _, kind := range kinds(f.history(t)) {
		if kind == store.KindRunStarted {
			starts++
		}
	}
	if starts != 1 {
		t.Fatalf("the thread holds %d run starts, want the one of the cancelled run: the recovery ran nothing", starts)
	}
	// The recovery cleared what blocked: the session is no longer
	// recovery-only, which is what the admission reads.
	if f.session.recoveringNow() {
		t.Fatal("the session is recovery-only after the recovery cleared every step")
	}
}

// TestRecoverColdSessionWithoutTokenReportsDecision covers the restart at W
// without the original credential: the recovery settles nothing, the
// thread stays frozen and the report carries the decision with its
// identifier and expected state, and the admission stays closed.
func TestRecoverColdSessionWithoutTokenReportsDecision(t *testing.T) {
	f := newRedirectFixture(t, nil)
	previousKeep := keepExitToken
	keepExitToken = func() bool { return false }
	t.Cleanup(func() { keepExitToken = previousKeep })
	run, _ := f.start(t, "cold-decision")
	cutRedirectAt(t, f, fileversion.RedirectStageW)
	awaitJoined(t, run)
	run.releaseSeat(context.WithoutCancel(context.Background()))
	f.session.release(run)
	report, err := f.session.Recover(context.Background())
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if !report.Blocking || len(report.Decisions) != 1 {
		t.Fatalf("the recovery reported blocking=%v with %d decisions, want one blocking decision", report.Blocking, len(report.Decisions))
	}
	decision := report.Decisions[0]
	if decision.Kind != fileversion.DecisionRedirectSettle || decision.DecisionID == "" || decision.Expected == "" ||
		decision.Report != fileversion.ReportNeedsDecision {
		t.Fatalf("the decision is %+v, want a redirect settlement with an identifier and an expected state", decision)
	}
	if state := f.state(t); state.Stage != fileversion.RedirectStageW || !state.Frozen {
		t.Fatalf("the redirect is at %q frozen=%v, want W frozen", state.Stage, state.Frozen)
	}
	if f.trace.count("settle:") != 0 {
		t.Fatal("the recovery settled without the token")
	}
	blocked, _ := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "x"})
	if err := blocked.claim(); !errors.Is(err, fileversion.ErrRecoveryRequired) {
		t.Fatalf("the admission under a blocking recovery returned %v, want ErrRecoveryRequired", err)
	}
}

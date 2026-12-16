package host

// The reproductions of the row 48 gate review on the host: a child process
// dies at each durable stage of a redirect and a new process recovers.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/dailz1/go-agent/agent"
	fv "github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/store"
)

// crashAtSeam runs the fixture inside this test binary as a child: the
// child exits at the redirect seam the environment names, after the
// optional quarantine decision at P, and writes its root to a file.
func crashAtSeam(t *testing.T) (*redirectFixture, bool) {
	at := os.Getenv("G48_STAGE")
	if at == "" {
		return nil, false
	}
	f := newRedirectFixture(t, nil)
	if err := os.WriteFile(os.Getenv("G48_ROOT"), []byte(f.root), 0600); err != nil {
		t.Fatal(err)
	}
	if at == fv.RedirectStageW {
		keepExitToken = func() bool { return false }
	}
	prev := redirectSeam
	redirectSeam = func(s string) {
		prev(s)
		if s == at {
			os.Exit(48)
		}
	}
	f.start(t, "actual-crash")
	if at == "P-quarantine" {
		cutRedirectAt(t, f, fv.RedirectStageP)
		i, e := f.session.InspectSettlement(t.Context())
		if e != nil || i.Target == nil {
			t.Fatal(i, e)
		}
		z, e := f.session.SettleInspected(t.Context(), SettlementDecision{DecisionID: "park", Expected: *i.Target, Choice: DecisionQuarantineHost})
		if e != nil || z.Err != nil {
			t.Fatal(e, z.Err)
		}
		os.Exit(48)
	}
	f.redirect(t)
	t.Fatal("seam missed")
	return f, true
}

// crashChild runs this test binary as the child dying at the stage and
// returns the fixture paths of the child.
func crashChild(t *testing.T, at string) sessionFixture {
	seam := at
	if at == "P-conflict" {
		seam = fv.RedirectStageP
	}
	d := t.TempDir()
	root := filepath.Join(d, "location")
	c := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestFix48CrashAtEachStage$")
	c.Env = append(os.Environ(), "G48_STAGE="+seam, "G48_ROOT="+root, "TMPDIR="+d)
	out, err := c.CombinedOutput()
	if err == nil || c.ProcessState.ExitCode() != 48 {
		t.Fatalf("child %v: %s", err, out)
	}
	data, err := os.ReadFile(root)
	if err != nil {
		t.Fatal(err)
	}
	r := string(data)
	return sessionFixture{root: r, repo: r + "/repo", registry: r + "/roots.json", work: r + "/work", store: r + "/store"}
}

// TestFix48CrashAtEachStage covers a process death at W, P, S and D and
// a revision conflict at P: W without a token asks, P retries, S follows
// the recorded decision or reports what it found as an explicit choice, a
// conflict at P is an explicit decision, D stays done.
func TestFix48CrashAtEachStage(t *testing.T) {
	if _, child := crashAtSeam(t); child {
		return
	}
	for _, at := range []string{fv.RedirectStageW, fv.RedirectStageP, fv.RedirectStageS, fv.RedirectStageD, "P-conflict"} {
		t.Run(at, func(t *testing.T) {
			f := crashChild(t, at)
			own := f.ownStore(t, f.store)
			s, err := Open(t.Context(), f.config(own))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.workspace.Close() }()
			recoveryOnly := s.recoveringNow()
			old := settleThread
			defer func() { settleThread = old }()
			called := 0
			settleThread = func(ctx context.Context, a *agent.Agent, tok agent.SettlementToken) error {
				called++
				if at == "P-conflict" {
					return store.ErrRevisionConflict
				}
				return old(ctx, a, tok)
			}
			rep, err := s.Recover(t.Context())
			states, x := s.workspace.RedirectsOfThread(t.Context(), s.threadRef())
			if x != nil || len(states) != 1 {
				t.Fatal(x, states)
			}
			log, x := s.workspace.ReadLedger(t.Context())
			if x != nil {
				t.Fatal(x)
			}
			notices := []string{}
			for _, n := range rep.Notices {
				notices = append(notices, n.Reports...)
			}
			t.Logf("%s: recoveryOnly=%v stage=%s frozen=%v duties=%d calls=%d blocking=%v decisions=%d notices=%v err=%v", at, recoveryOnly, states[0].Stage, states[0].Frozen, len(log.Obligations), called, rep.Blocking, len(rep.Decisions), notices, err)
			switch at {
			case fv.RedirectStageW, "P-conflict":
				if len(rep.Decisions) == 0 || !states[0].Frozen {
					t.Error("need explicit decision")
				}
			case fv.RedirectStageS, fv.RedirectStageP:
				// Neither reading of the frozen S stage is chosen here: the
				// report states what it found and the choice is a decision. A
				// P cut settles and confirms, then stops at S.
				if !rep.Blocking || len(rep.Decisions) == 0 || states[0].Stage != fv.RedirectStageS || !states[0].Frozen || err != nil {
					t.Error("S must report what it found as an explicit choice")
				}
				var found bool
				for _, d := range rep.Decisions {
					if d.Kind == fv.DecisionRedirectFinish && d.Expected != "" {
						found = true
					}
				}
				if !found {
					t.Error("no redirect finish decision with the found state")
				}
			default:
				if err != nil || states[0].Frozen || len(log.Obligations) != 0 || rep.Blocking {
					t.Error("not released cleanly")
				}
			}
		})
	}
}

// TestFix48HonorsRecordedDecisions covers a joined cut, a cut after the
// session sync, a recorded quarantine at P, W without a token and P: a
// quarantine is honored (no settlement, the thread stays quarantined and
// frozen), every cold finish claims the duty under a new epoch, and a run
// refused by the recovery-only session returns at once.
func TestFix48HonorsRecordedDecisions(t *testing.T) {
	if _, child := crashAtSeam(t); child {
		return
	}
	for _, at := range []string{"joined", "synced", "P-quarantine", fv.RedirectStageW, fv.RedirectStageP} {
		t.Run(at, func(t *testing.T) {
			f := crashChild(t, at)
			own := f.ownStore(t, f.store)
			s, err := Open(t.Context(), f.config(own))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.workspace.Close() }()
			before := s.recoveringNow()
			old := settleThread
			defer func() { settleThread = old }()
			called := 0
			settleThread = func(ctx context.Context, a *agent.Agent, tok agent.SettlementToken) error {
				called++
				return old(ctx, a, tok)
			}
			rep, err := s.Recover(t.Context())
			states, x := s.workspace.RedirectsOfThread(t.Context(), s.threadRef())
			if x != nil || len(states) != 1 {
				t.Fatal(x, states)
			}
			log, x := s.workspace.ReadLedger(t.Context())
			if x != nil {
				t.Fatal(x)
			}
			notices := []string{}
			for _, n := range rep.Notices {
				notices = append(notices, n.Reports...)
			}
			t.Logf("%s: recoveryOnly=%v stage=%s frozen=%v duties=%d calls=%d blocking=%v decisions=%d notices=%v err=%v", at, before, states[0].Stage, states[0].Frozen, len(log.Obligations), called, rep.Blocking, len(rep.Decisions), notices, err)
			handle, err := fv.Open(t.Context(), f.repo)
			if err != nil {
				t.Fatal(err)
			}
			claims, exits := 0, 0
			entries, err := handle.Records(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				switch entry.Kind {
				case "obligation_claim":
					claims++
				case "run_exit":
					exits++
				}
			}
			_ = handle.Close()
			t.Logf("%s: claims=%d exits=%d", at, claims, exits)
			if called > 0 && claims == 0 {
				t.Error("a cold finish claimed nothing under a new epoch")
			}
			switch at {
			case "P-quarantine":
				if called != 0 || !states[0].Frozen || !rep.Blocking {
					t.Error("quarantine ignored")
				}
				var honored bool
				for _, n := range notices {
					if n == fv.ReportQuarantineRecorded {
						honored = true
					}
				}
				if !honored {
					t.Error("the recorded quarantine is not reported")
				}
			case fv.RedirectStageW:
				if err != nil || !rep.Blocking || len(rep.Decisions) == 0 {
					t.Error("W without a token must ask")
				}
				blocked, _ := s.NewRun(RunRequest{ThreadID: "th-1", Input: "x"})
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				done := make(chan error, 1)
				go func() { _, err := blocked.Run(ctx); done <- err }()
				select {
				case err := <-done:
					t.Logf("blockedRun=%v", err)
					if err == nil {
						t.Error("a run under a recovery-only session was admitted")
					}
				case <-ctx.Done():
					t.Error("the refused run waited for its never-started finish")
				}
			case "joined", "synced", fv.RedirectStageP:
				// The recorded token settles and confirms; the walk stops at S
				// with the explicit finish decision, under the new epoch.
				if err != nil || called != 1 || states[0].Stage != fv.RedirectStageS || !states[0].Frozen ||
					len(rep.Decisions) != 1 || !rep.Blocking || claims != 1 {
					t.Errorf("want settled once, stopped at S with one decision and one claim: calls=%d stage=%s decisions=%d claims=%d err=%v",
						called, states[0].Stage, len(rep.Decisions), claims, err)
				}
			default:
				if err != nil || states[0].Frozen || len(log.Obligations) != 0 || rep.Blocking {
					t.Error("not released cleanly")
				}
			}
		})
	}
}

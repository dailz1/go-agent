package host

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dailz1/go-agent/fileversion"
)

// TestFinishNotStartedIsTerminalAndLeavesAStartedRunAlone checks both
// sides of the refusal of a run that never started: its waiters of the
// start and of the finishing work are released with the refusal at once
// and a later iteration of the same run is refused as started, while a
// run that did start an iteration keeps its own cleanup.
func TestFinishNotStartedIsTerminalAndLeavesAStartedRunAlone(t *testing.T) {
	f := newRedirectFixture(t, nil)
	refused, _ := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "x"})
	refused.finishNotStarted(errRecovering())
	if err := refused.claim(); !errors.Is(err, ErrRunAlreadyStarted) {
		t.Fatalf("a second iteration of a refused run was admitted: %v", err)
	}
	wait, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := refused.WaitStart(wait); !errors.Is(err, fileversion.ErrRecoveryRequired) {
		t.Fatalf("WaitStart returned %v, want the refusal at once", err)
	}
	if _, err := refused.WaitSaved(wait); !errors.Is(err, fileversion.ErrRecoveryRequired) {
		t.Fatalf("WaitSaved returned %v, want the refusal at once", err)
	}
	started, _ := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "y"})
	if err := started.claim(); err != nil {
		t.Fatalf("claim of a fresh run: %v", err)
	}
	started.finishNotStarted(errors.New("a second iteration"))
	if started.finishing {
		t.Fatal("the refusal finalized a run that had started its iteration")
	}
	quick, cancelQuick := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelQuick()
	if _, err := started.WaitSaved(quick); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitSaved of the started run returned %v, want the wait kept open", err)
	}
}

// TestEscapePathEscapesNonprintingRunes checks that a rune that prints as
// nothing is written as an escape, so two paths never look alike.
func TestEscapePathEscapesNonprintingRunes(t *testing.T) {
	if got, want := EscapePath("a\u200bb\u4e2d\t"), `a\u200bb中\t`; got != want {
		t.Fatalf("EscapePath answered %q, want %q", got, want)
	}
	if got, want := EscapePath("a\u034fb\ufe0f\u0488"), `a\u034fb\ufe0f\u0488`; got != want {
		t.Fatalf("EscapePath answered %q, want the marks escaped as %q", got, want)
	}
}

// TestRunRefusedAtClaimReturnsAtOnceThroughRun checks the synchronous
// entry: a run refused at its claim answers Run with the refusal at once.
func TestRunRefusedAtClaimReturnsAtOnceThroughRun(t *testing.T) {
	f := newRedirectFixture(t, nil)
	previousKeep := keepExitToken
	keepExitToken = func() bool { return false }
	t.Cleanup(func() { keepExitToken = previousKeep })
	run, _ := f.start(t, "cold-refused-run")
	cutRedirectAt(t, f, fileversion.RedirectStageW)
	awaitJoined(t, run)
	run.releaseSeat(context.WithoutCancel(context.Background()))
	f.session.release(run)
	if _, err := f.session.Recover(context.Background()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	blocked, _ := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "x"})
	wait, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := blocked.Run(wait); !errors.Is(err, fileversion.ErrRecoveryRequired) {
		t.Fatalf("Run returned %v, want the claim refusal at once", err)
	}
}

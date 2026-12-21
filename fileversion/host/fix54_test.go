package host

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/dailz1/go-agent/fileversion"
)

// TestRunRefusedAtClaimReleasesWaitSaved checks that a run refused at its
// claim releases the wait for its finishing work at once: the caller gets
// the claim refusal from WaitSaved instead of waiting for its own
// deadline, because nothing was taken and nothing will finish.
func TestRunRefusedAtClaimReleasesWaitSaved(t *testing.T) {
	f := newRedirectFixture(t, nil)
	previousKeep := keepExitToken
	keepExitToken = func() bool { return false }
	t.Cleanup(func() { keepExitToken = previousKeep })
	run, _ := f.start(t, "cold-refused-wait")
	cutRedirectAt(t, f, fileversion.RedirectStageW)
	awaitJoined(t, run)
	run.releaseSeat(context.WithoutCancel(context.Background()))
	f.session.release(run)
	if _, err := f.session.Recover(context.Background()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	blocked, _ := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "x"})
	var streamErr error
	for _, err := range blocked.Stream(context.Background()) {
		if err != nil {
			streamErr = err
			break
		}
	}
	if !errors.Is(streamErr, fileversion.ErrRecoveryRequired) {
		t.Fatalf("the stream yielded %v, want the claim refusal", streamErr)
	}
	wait, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := blocked.WaitSaved(wait); !errors.Is(err, fileversion.ErrRecoveryRequired) {
		t.Fatalf("WaitSaved returned %v, want the claim refusal at once", err)
	}
}

// TestRecoverWithoutRedirectListsNoWalk checks that a recovery with no
// frozen redirect to walk lists no redirect among the settled operations
// and leaves the session unblocked.
func TestRecoverWithoutRedirectListsNoWalk(t *testing.T) {
	f := newRedirectFixture(t, nil)
	report, err := f.session.Recover(context.Background())
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if report.Blocking || len(report.Recovered) != 0 {
		t.Fatalf("the recovery of an idle session reported blocking=%v recovered=%v, want neither", report.Blocking, report.Recovered)
	}
}

// TestMergeRecoveredKeepsBothPasses checks that the operations of the two
// recovery passes are each listed once and the walk ends the list.
func TestMergeRecoveredKeepsBothPasses(t *testing.T) {
	got := mergeRecovered([]string{"a", "b"}, []string{"b", "c"}, "redirect")
	if want := []string{"a", "b", "c", "redirect"}; !slices.Equal(got, want) {
		t.Fatalf("mergeRecovered answered %v, want %v", got, want)
	}
}

package host

// The test of the committed generation the guard of the round compares
// against.
//
// The local flag of a switch is the fast path of the guard: a reply that
// switched lines closes the workspace to its own calls. The flag is
// bookkeeping of the run, and it can be lost or bypassed. The guard
// keeps a second, independent reason to refuse: it compares the
// generation the round works on with the generation the copy is
// committed at. A copy that moved on leaves the round behind, and the
// call of the round is refused even when the run still believes the
// round is current.

import (
	"errors"
	"testing"

	"github.com/dailz1/go-agent/agent"
)

// TestGuardEnforcesTheCommittedGenerationWithoutLocalBookkeeping checks
// that the guard of the round refuses a call of a stale generation on
// its own.
//
// The round publishes its environment and the copy moves on behind it.
// The local bookkeeping of the run never sees the move: the round still
// looks current and no switch was marked. The guard compares the
// generation of the round with the generation the copy is committed at
// and refuses the call with the reason of the replan: the round works on
// a copy that does not exist any more.
func TestGuardEnforcesTheCommittedGenerationWithoutLocalBookkeeping(t *testing.T) {
	f := newApprovalFixture(t, knownTargetsPolicy("a.txt"), true)
	run := f.startRun(t)
	request := agent.RoundContextRequest{Round: 0, ThreadID: "th-1", Attempt: 1}
	run.noteRound(request)
	if _, err := run.RoundContext(t.Context(), request); err != nil {
		t.Fatalf("RoundContext: %v", err)
	}

	// The local bookkeeping of the run still believes the round is
	// current: no switch was marked and none is coming.
	if state := run.rounds.stateNow(); state != RoundCurrent {
		t.Fatalf("the round is %s, want current", state)
	}

	// The copy moves to another line behind the round: its committed
	// generation changes.
	f.moveGeneration(t)

	// The guard refuses the call of the round on its own.
	err := run.guardRound(t.Context(), agent.ToolHookCall{
		Phase: agent.ToolHookPre, ThreadID: "th-1", Round: 0, CallID: "call-1", Name: "writer",
	})
	if !errors.Is(err, ErrReplan) {
		t.Fatalf("the call of a stale generation returned %v, want ErrReplan", err)
	}
}

package fileversion

// The tests of the facts of a switch the host reads: the selection
// digest and the switched finish of a duty.

import (
	"strings"
	"testing"
)

// TestSwitchedFinishNeedsAnEstablishedAndExitedRun checks that the
// switched finish demands the run facts the saved finish demands.
//
// A switch commit moves the copy of the duty, and the host closes the
// duty of a switched run with the switched reason. That reason is earned
// by the switch alone only for a duty whose run established and exited;
// a duty that never ran (a boundary duty of the fixture) holds a moved
// copy and still cannot close as switched.
func TestSwitchedFinishNeedsAnEstablishedAndExitedRun(t *testing.T) {
	f := newSwitchFixture(t)
	plan, outcome, apply := appliedSwitch(t, f, "op:switched-finish", switchRouteHistory, f.target, "ui")
	if _, err := f.seat.CommitSwitch(t.Context(), commitRequest(f, plan, outcome, apply)); err != nil {
		t.Fatalf("CommitSwitch: %v", err)
	}
	if switched, err := f.workspace.DutySwitched(t.Context(), f.obligation); err != nil || !switched {
		t.Fatalf("DutySwitched = %t, %v; want the moved duty", switched, err)
	}
	err := f.workspace.CloseObligation(t.Context(), CloseObligationRequest{
		Operation: "op:switched-finish:close", Obligation: f.obligation, Owner: f.owner,
		LastC: f.state, SaveOp: "op:save", Reason: FinishSwitched,
	})
	// The fold reports a planner refusal as a corrupt record at the
	// sequence it refused; the planner's own text is what names the rule.
	if err == nil || !strings.Contains(err.Error(), "no established run") {
		t.Fatalf("the switched finish of a duty that never ran returned %v, want the refusal of a duty without a run", err)
	}
}

// TestSelectionDigestMatchesTheConsentCheck checks that the exported
// digest is the one the approval of an application compares: a consent
// minted with it passes checkSwitchApproval for the plan it was made for.
func TestSelectionDigestMatchesTheConsentCheck(t *testing.T) {
	f := newSwitchFixture(t)
	plan, err := f.seat.PlanSwitch(t.Context(), f.request("op:digest"))
	requireOK(t, err)
	digest, err := SelectionDigest(plan.Selection)
	requireOK(t, err)
	consent, grant := f.approval(plan)
	if consent.SelectionDigest != digest {
		t.Fatalf("SelectionDigest = %q, the consent check wants %q", digest, consent.SelectionDigest)
	}
	requireOK(t, checkSwitchApproval(SwitchApplyRequest{Plan: plan, Grant: grant, Consent: consent}))
}

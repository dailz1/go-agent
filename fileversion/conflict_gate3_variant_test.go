package fileversion

// The next-level variant of the directorySelection finding that needs the
// lane marker the fix round adds.

import (
	"errors"
	"testing"
)

// TestDirectoryDecisionMarkedAsBranchAppliesNothingInPlace is the
// next-level variant of directorySelection: a caller marks its request as
// the source save of a branch and then applies and commits it as a plain
// switch. The admission admits the marked request, the application applies
// nothing of a directory decision, the terminal frame finishes nothing of
// it, and the source copy stays where it is.
func TestDirectoryDecisionMarkedAsBranchAppliesNothingInPlace(t *testing.T) {
	f := newConflictFixture(t, true)
	f.resolve(t, "op:a", "op:marked", "A", "newDirectory", "", "")
	f.settledRedirectFrozen(t, "op:settlement", "S", &f.exit, nil, false)
	selection := f.selection("op:marked", "newDirectory")
	marked := f.switchFixture.request("op:marked")
	marked.ConflictRef = &f.conflict
	marked.Selection = selection
	marked.Branch = true
	plan, err := f.seat.PlanSwitch(t.Context(), marked)
	requireOK(t, err)
	consent, grant := f.approval(plan)
	consent.DecisionID = "A"
	if _, err := f.seat.ApplySwitch(t.Context(), SwitchApplyRequest{
		Seat: f.seat, Plan: plan, Grant: grant, Consent: consent, Capacity: f.capacity, Limits: f.limits,
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("the in-place application of a directory decision returned %v, want ErrInvalid", err)
	}
	f.requireNoRecord(t, "op:marked:prepare", "restore_prepared")
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		if _, _, _, err := idx.decisionFinishOf(&RestorePreparedAsk{ConflictRef: &f.conflict}, f.obligation, "A"); !errors.Is(err, ErrInvalid) {
			return errors.New("the terminal frame finished a directory decision: " + err.Error())
		}
		copy := idx.ext.copies["copy-1"]
		if copy.Line != f.base.LineID || copy.Node != f.base.NodeID || copy.Generation != 1 {
			return errors.New("the source copy moved in place")
		}
		return nil
	}))
	f.requireConflict(t, false)
}

package fileversion

import "testing"

// TestBranchRetryAfterTheLineMovedAway checks that the exemption of a
// retry holds only while the committed line still owns the reserved
// name: a line renamed away since makes the retry refuse the completion
// here, and a name taken by another line is refused as taken.
func TestBranchRetryAfterTheLineMovedAway(t *testing.T) {
	f := newBranchFixture(t)
	intent := f.plan(t, "op:renamed-line")
	f.handoff(t, intent)
	original := branchCut
	armCut(t, branchCutAfterLine, nil, true)
	_, err := f.materialize(t, intent)
	requireError(t, err, ErrRecoveryRequired)
	branchCut = original
	var opened LineID
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		opened = idx.names[intent.Plan.LineName]
		return nil
	}))
	requireOK(t, f.store.RenameLine(t.Context(), "op:renamed-line:rename", opened, "moved-away"))
	_, err = f.materialize(t, intent)
	requireError(t, err, ErrInvalid)
	f.requireNoRecord(t, "op:renamed-line:complete", "dir_complete")
	var head NodeID
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		head = idx.lines[opened].Head
		return nil
	}))
	commitNode(t, f.store, "op:renamed-line:other", NodeRequest{
		Parent: head, NewLine: intent.Plan.LineName, Changes: []Change{blobChange("c.txt", "other", 0o644)},
	})
	_, err = f.materialize(t, intent)
	requireError(t, err, ErrLineNameTaken)
	f.requireNoRecord(t, "op:renamed-line:complete", "dir_complete")
}

// TestBranchRetryAfterTheLineAdvanced checks that a node committed on
// the new line after the cut makes the retry refuse the completion as a
// line that advanced, instead of publishing a head the ledger no longer
// holds.
func TestBranchRetryAfterTheLineAdvanced(t *testing.T) {
	f := newBranchFixture(t)
	intent := f.plan(t, "op:advanced-line")
	f.handoff(t, intent)
	original := branchCut
	armCut(t, branchCutAfterLine, nil, true)
	_, err := f.materialize(t, intent)
	requireError(t, err, ErrRecoveryRequired)
	branchCut = original
	var opened LineID
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		opened = idx.names[intent.Plan.LineName]
		return nil
	}))
	commitNode(t, f.store, "op:advanced-line:extra", NodeRequest{
		Line: opened, Parent: f.store.idx.lines[opened].Head, Changes: []Change{blobChange("c.txt", "later", 0o644)},
	})
	_, err = f.materialize(t, intent)
	requireError(t, err, ErrLineAdvanced)
	f.requireNoRecord(t, "op:advanced-line:complete", "dir_complete")
}

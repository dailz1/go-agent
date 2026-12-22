package fileversion

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestIssue48Cancellation(t *testing.T) {
	for _, mode := range []string{"applied", "cached", "sameName", "inCallback", "oldStatus", "newStatus"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			f := newConflictFixture(t, false)
			f.exitRun(t, "completed")
			w := f.workspace
			choice := "adoptObserved"
			if mode == "sameName" || mode == "inCallback" {
				choice = "newDirectory"
			}
			f.resolve(t, "op:a", "op:lane", "A", choice, "", "")
			h := f.bareHandoff("op:lane", "A", choice)
			cancel := func() (RecordRef, error) {
				return w.CancelBranch(ctx, BranchCancel{Intent: "op:lane", Seat: f.seat, DecisionID: "withdraw", Owner: f.owner, Reason: "cancel"})
			}
			switch mode {
			case "applied":
				r, e := w.HandoffStartConflict(ctx, h)
				requireOK(t, e)
				ap := f.applyRequest(*r.Switch)
				ap.Consent.DecisionID = "A"
				out, e := f.seat.ApplySwitch(ctx, ap)
				requireOK(t, e)
				if len(out.Writes) != 1 {
					t.Fatal("expected one write")
				}
				_, e = cancel()
				requireError(t, e, ErrRecoveryRequired)
				f.requireNoRecord(t, "op:lane:cancel", "operation_cancel")
			case "cached":
				r, e := w.HandoffStartConflict(ctx, h)
				requireOK(t, e)
				ap := f.applyRequest(*r.Switch)
				ap.Consent.DecisionID = "A"
				_, e = cancel()
				requireOK(t, e)
				out, e := f.seat.ApplySwitch(ctx, ap)
				requireError(t, e, ErrBranchCancelled)
				if out.Prepared || len(out.Writes) != 0 {
					t.Fatal("the cancelled plan armed or wrote")
				}
				f.requireNoRecord(t, "op:lane:prepare", "restore_prepared")
				if _, err := os.Stat(filepath.Join(f.root, "b.txt")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("the cancelled plan wrote the site")
				}
			case "sameName":
				h.Approve = f.approveAs("stale")
				_, e := w.HandoffStartConflict(ctx, h)
				requireError(t, e, ErrApprovalStale)
				_, e = cancel()
				requireOK(t, e)
				f.resolve(t, "op:b", "op:lane", "B", choice, "A", "A")
				h.Operation = "op:fresh"
				h.DecisionID = "B"
				h.Approve = f.approveAs("B")
				h.Leaf = h.Selection.Destination
				h.NewLineName = h.Selection.NewLineName
				r, e := w.HandoffStartConflict(ctx, h)
				requireOK(t, e)
				if r.Handoff == nil {
					t.Fatal("the fresh handoff of the withdrawn name was refused")
				}
			case "inCallback":
				h.Approve = func(p BranchPlan) (Consent, error) {
					_, e := cancel()
					requireOK(t, e)
					return f.approveAs("A")(p)
				}
				_, e := w.HandoffStartConflict(ctx, h)
				requireError(t, e, ErrBranchCancelled)
				f.requireNoRecord(t, "op:lane", "dir_intent")
			case "oldStatus", "newStatus":
				f.resolve(t, "op:b", "op:lane", "B", "returnOriginal", "A", "A")
				r, e := w.HandoffStartConflict(ctx, f.bareHandoff("op:lane", "B", "returnOriginal"))
				requireOK(t, e)
				f.commitConflictSwitch(t, *r.Switch, "B")
				id, want := "A", ConflictSuperseded
				if mode == "newStatus" {
					id, choice, want = "B", "returnOriginal", ConflictCompleted
				}
				result := f.resolve(t, "op:query", "op:lane", id, choice, "", "")
				f.requireNoRecord(t, "op:query", "conflict_decision")
				if result.Status != want {
					t.Fatalf("the query of %q answered %q, want %q", id, result.Status, want)
				}
			}
		})
	}
}

func TestIssue48Return(t *testing.T) {
	for _, mode := range []string{"fork", "implicitFork", "cancelThenSecond", "secondWithoutCancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			f := newConflictFixture(t, false)
			f.exitRun(t, "completed")
			h := f.bareHandoff("op:first", "A", "returnOriginal")
			q := ConflictResolution{Operation: "op:a", Seat: f.seat, Owner: f.owner, Obligation: f.obligation, ConflictRef: f.conflict, ConflictID: "conflict-1", Copy: f.state, OriginalV: f.base, ObservedHead: f.observed.ID, DecisionID: "A", Choice: "returnOriginal", Selection: h.Selection}
			if mode == "fork" || mode == "implicitFork" {
				h.Selection.Route = switchRouteNewLine
				h.Selection.NewLineName = "back"
			}
			if mode == "fork" {
				q.Selection = h.Selection
			}
			_, e := f.seat.ResolveStartConflict(ctx, q)
			requireOK(t, e)
			r, e := f.workspace.HandoffStartConflict(ctx, h)
			if mode == "implicitFork" {
				requireError(t, e, ErrApprovalStale)
				f.requireNoChild(t, "op:first")
				return
			}
			requireOK(t, e)
			if mode == "fork" {
				res := f.commitConflictSwitch(t, *r.Switch, "A")
				head, e := f.workspace.LineHead(ctx, f.line)
				requireOK(t, e)
				s := f.snapshot(t)
				if res.Commit == (RecordRef{}) || head != f.observed.ID || s.line == f.line || s.generation != 2 {
					t.Fatal("did not bind a new line independently")
				}
				return
			}
			cached := f.applyRequest(*r.Switch)
			cached.Consent.DecisionID = "A"
			if mode == "cancelThenSecond" {
				_, e := f.workspace.CancelBranch(ctx, BranchCancel{Intent: h.Operation, Owner: f.owner, Seat: f.seat, DecisionID: "cancel", Reason: "withdraw"})
				requireOK(t, e)
			}
			h.Operation = "op:second"
			second, e := f.workspace.HandoffStartConflict(ctx, h)
			if mode == "secondWithoutCancel" {
				requireError(t, e, ErrPendingWork)
				f.requireNoChild(t, "op:second")
				return
			}
			requireOK(t, e)
			ap := f.applyRequest(*second.Switch)
			ap.Consent.DecisionID = "A"
			valid, e := f.seat.ApplySwitch(ctx, ap)
			requireOK(t, e)
			old, e := f.seat.ApplySwitch(ctx, cached)
			requireError(t, e, ErrBranchCancelled)
			if old.Prepared || len(old.Writes) != 0 {
				t.Fatal("the cancelled plan armed after its successor")
			}
			f.requireNoRecord(t, "op:first:prepare", "restore_prepared")
			result, e := f.seat.CommitSwitch(ctx, commitRequest(f.switchFixture, *second.Switch, valid, ap))
			requireOK(t, e)
			if result.Commit == (RecordRef{}) {
				t.Fatal("the successor did not land")
			}
			_, e = f.seat.CommitSwitch(ctx, commitRequest(f.switchFixture, *r.Switch, old, cached))
			requireError(t, e, ErrBranchCancelled)
		})
	}
}

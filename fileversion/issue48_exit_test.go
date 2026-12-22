package fileversion

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestIssue48Exit(t *testing.T) {
	for _, mode := range []string{"badCopy", "badCopyHandoff", "lateBadCopy", "lateApply", "lateCommit", "lateDirectory", "contradictionDirectory", "frozen", "completed", "newThread", "otherLeaf"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			f := newConflictFixture(t, false)
			w := f.workspace
			exit := func(id OperationID, class string, c CopyState, token string) RecordRef {
				_, err := w.RecordExecution(ctx, ExecutionRecord{Operation: id, Kind: "exit", Owner: f.owner, Obligation: f.obligation, LastC: c, ExitClass: class, ExitToken: token})
				requireOK(t, err)
				ref, ok := w.recordRef(ctx, string(id), "run_exit")
				if !ok {
					t.Fatal("exit not found")
				}
				return ref
			}
			token := SessionToken{ThreadID: "th-1", RunID: "run-1", ExpectedHead: 7}
			c := f.state
			class, choice := "cancelled", "newDirectory"
			switch mode {
			case "badCopy", "badCopyHandoff":
				c.Generation++
				choice = "adoptObserved"
				class = "completed"
			case "lateApply", "lateCommit":
				choice = "adoptObserved"
			case "lateBadCopy":
				choice = "adoptObserved"
				class = "completed"
			case "completed", "newThread", "otherLeaf":
				class = "completed"
			}
			f.exit = exit("op:exit", class, c, token.Encode())
			f.resolve(t, "op:a", "op:lane", "A", choice, "", "")
			h := f.bareHandoff("op:lane", "A", choice)
			switch mode {
			case "badCopy":
				sw := f.requestTo("op:lane", h.Selection.TargetV)
				sw.Selection = h.Selection
				sw.ConflictRef = &f.conflict
				_, e := f.seat.PlanSwitch(ctx, sw)
				requireError(t, e, ErrInvalid)
				f.requireNoChild(t, "op:lane")
				return
			case "badCopyHandoff":
				_, e := w.HandoffStartConflict(ctx, h)
				requireError(t, e, ErrInvalid)
				f.requireNoChild(t, "op:lane")
				return
			case "newThread", "otherLeaf":
				if mode == "newThread" {
					h.Selection.NewT = &ThreadRef{StoreNamespace: "ns", ThreadID: "elsewhere"}
				} else {
					h.Leaf = "elsewhere"
				}
				_, e := w.HandoffStartConflict(ctx, h)
				requireError(t, e, ErrApprovalStale)
				f.requireNoChild(t, "op:lane")
				return
			case "frozen":
				start := holderRef(t, f.store, "op:conflict-run", "run_established")
				_, e := w.FreezeRedirect(ctx, RedirectFreezeRequest{Operation: "rd:freeze", RedirectID: "rd", Seat: f.seat, Obligation: f.obligation, HostRunNo: 1, Thread: h.Thread, Owner: f.owner, SourceC: f.state, SourceV: f.base, SaveOp: h.SaveOp, StartRef: &start, KernelRunID: "run-1"})
				requireOK(t, e)
				_, e = w.RecordRedirectToken(ctx, RedirectTokenRequest{Operation: "rd:token", RedirectID: "rd", Obligation: f.obligation, Thread: h.Thread, HostRunNo: 1, StartRef: start, LastC: f.state, Owner: f.owner, Token: token, ExitRef: f.exit})
				requireOK(t, e)
				state, e := w.ConfirmRedirect(ctx, RedirectConfirmRequest{Operation: "rd:confirmed", RedirectID: "rd", Obligation: f.obligation, Thread: h.Thread, HostRunNo: 1, Owner: f.owner, LastC: f.state, Origin: RedirectOriginalCancel, StartRef: &start, TerminalRef: &f.exit, ExitRef: &f.exit})
				requireOK(t, e)
				h.SessionTerminalRef = &state.ConfirmedRef
			case "completed", "lateBadCopy":
			default:
				confirmed := f.settledRedirectFrozen(t, "op:proof", "S", &f.exit, nil, false)
				h.SessionTerminalRef = &confirmed
			}
			before := f.snapshot(t)
			r, e := w.HandoffStartConflict(ctx, h)
			requireOK(t, e)
			switch mode {
			case "completed", "frozen":
				if r.SourceFinished == nil || r.Handoff == nil || r.SourceFinished.Seq >= r.Handoff.Seq {
					t.Fatal("handoff before source finish")
				}
				f.requireConflict(t, false)
				f.requireDuty(t, true, false)
				out, e := f.materialize(t, *r.Branch)
				requireOK(t, e)
				if !out.Completed || before != f.snapshot(t) {
					t.Fatal("source moved or incomplete")
				}
				f.requireConflict(t, true)
			case "lateDirectory", "contradictionDirectory":
				want := ErrSavePending
				if mode == "contradictionDirectory" {
					class = "completed"
					want = ErrInvalid
				}
				exit("op:later", class, f.state, token.Encode())
				out, e := f.materialize(t, *r.Branch)
				requireError(t, e, want)
				if out.Completed {
					t.Fatal("the directory completed on an invalid exit history")
				}
				f.requireNoRecord(t, "op:lane:complete", "dir_complete")
				f.requireNoRecord(t, "op:lane:reserve", "reserve")
				f.requireConflict(t, false)
				if _, err := os.Stat(r.Branch.Plan.Destination.CanonicalPath); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("the destination was created before the exits of the duty were checked")
				}
				lines, e := f.store.Lines(ctx)
				requireOK(t, e)
				if len(lines) != 1 {
					t.Fatalf("the new line is public: %v", lines)
				}
			case "lateBadCopy":
				ap := f.applyRequest(*r.Switch)
				ap.Consent.DecisionID = "A"
				out, e := f.seat.ApplySwitch(ctx, ap)
				requireOK(t, e)
				later := f.state
				later.Generation++
				exit("op:later", class, later, token.Encode())
				_, e = f.seat.CommitSwitch(ctx, commitRequest(f.switchFixture, *r.Switch, out, ap))
				requireError(t, e, ErrInvalid)
				f.requireConflict(t, false)
			case "lateApply", "lateCommit":
				ap := f.applyRequest(*r.Switch)
				ap.Consent.DecisionID = "A"
				if mode == "lateApply" {
					exit("op:later", class, f.state, token.Encode())
				}
				out, e := f.seat.ApplySwitch(ctx, ap)
				if mode == "lateApply" {
					requireError(t, e, ErrSavePending)
					if out.Prepared || len(out.Writes) != 0 {
						t.Fatal("the application armed or wrote under a stale proof")
					}
					f.requireNoRecord(t, "op:lane:prepare", "restore_prepared")
					if _, err := os.Stat(filepath.Join(f.root, "b.txt")); !errors.Is(err, os.ErrNotExist) {
						t.Fatal("the site holds the content of the refused application")
					}
					f.requireConflict(t, false)
					return
				}
				requireOK(t, e)
				exit("op:later", class, f.state, token.Encode())
				_, e = f.seat.CommitSwitch(ctx, commitRequest(f.switchFixture, *r.Switch, out, ap))
				requireError(t, e, ErrSavePending)
				f.requireConflict(t, false)
			}
		})
	}
}

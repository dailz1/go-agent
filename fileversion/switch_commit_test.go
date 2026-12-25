package fileversion

// The tests of the commit lane of a switch.
//
// The tests below cover the landing of an applied switch: the route compared
// again under the project lock, the one frame that moves the line, the
// binding, the generation, the duty, the credentials, the decision, the load
// evidence and the notice together, the growth of the generation exactly
// once, the notice of the owner alone, and the survival of the frame through
// a power cut at every one of its durable actions.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// appliedSwitch plans and applies one switch of the fixture and returns the
// request the application ran under.
func appliedSwitch(t *testing.T, f *switchFixture, op OperationID, route string, target VersionRef, principal string) (SwitchPlan, SwitchApplyOutcome, SwitchApplyRequest) {
	t.Helper()
	request := f.requestTo(op, target)
	request.Selection.Route = route
	plan, err := f.seat.PlanSwitch(t.Context(), request)
	requireOK(t, err)
	apply := f.applyRequest(plan)
	apply.Consent.Principal = principal
	if principal == "model" {
		// The write grant and the consent of a model switch name the same
		// direct request; the commit binds exactly that tuple.
		apply.Grant.Request = *modelGuard(plan)
		grant := apply.Grant
		apply.Consent.ModelGrant = &grant
		apply.Consent.Call = &ToolCall{
			CallID: "call-1", RegistrationID: "switch", ToolName: "switch", Request: grant.Request,
		}
	}
	outcome, err := f.seat.ApplySwitch(t.Context(), apply)
	requireOK(t, err)
	return plan, outcome, apply
}

// modelGuard is the direct request the model consent of the fixture names.
func modelGuard(plan SwitchPlan) *RequestAttempt {
	return &RequestAttempt{HostRunNo: 1, Thread: plan.Thread, Round: 3, Attempt: 2}
}

// commitRequest builds the request that commits an applied switch under a
// principal.
func commitRequest(f *switchFixture, plan SwitchPlan, outcome SwitchApplyOutcome, apply SwitchApplyRequest) SwitchCommitRequest {
	return SwitchCommitRequest{
		Seat:    f.seat,
		Plan:    plan,
		Apply:   outcome,
		Consent: apply.Consent,
		Writes:  outcome.Writes,
	}
}

// commitRecords returns the switch_commit records of the log and the number
// of its bind records.
func commitRecords(t *testing.T, f *switchFixture) (map[string]SwitchCommitAsk, int) {
	t.Helper()
	commits := map[string]SwitchCommitAsk{}
	binds := 0
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		for key, stored := range idx.receipts {
			switch stored.kind {
			case "switch_commit":
				var ask SwitchCommitAsk
				if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
					return err
				}
				commits[key.op] = ask
			case "bind":
				binds++
			}
		}
		return nil
	}))
	return commits, binds
}

// committedOut returns the out of the one switch_commit record of the log.
func committedOut(t *testing.T, f *switchFixture, op string) SwitchCommitOut {
	t.Helper()
	var out SwitchCommitOut
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		return decodeCanonicalShape(idx.receipts[receiptKey{op, "switch_commit"}].out, &out)
	}))
	return out
}

// copyOfLedger returns the copy summary of the fixture's copy.
func copyOfLedger(t *testing.T, f *switchFixture) CopySummary {
	t.Helper()
	ledger, err := f.workspace.ReadLedger(t.Context())
	requireOK(t, err)
	for _, copy := range ledger.Copies {
		if copy.CopyID == "copy-1" {
			return copy
		}
	}
	t.Fatal("the ledger does not list the copy of the fixture")
	return CopySummary{}
}

// requireNoCommit holds that the copy of the fixture did not move: it is at
// the first generation on its first node and no commit record exists.
func requireNoCommit(t *testing.T, f *switchFixture) {
	t.Helper()
	if copy := copyOfLedger(t, f); copy.Generation != 1 || copy.Node != f.node {
		t.Fatalf("the copy moved to generation %d at %v", copy.Generation, copy.Node)
	}
	if commits, _ := commitRecords(t, f); len(commits) != 0 {
		t.Fatalf("%d switch_commit records landed", len(commits))
	}
}

// TestHistoricalCheckoutAndHeadCAS checks the two routes that move no line.
//
// A history checkout binds the copy to the fixed node below the head: the
// line keeps its head, the copy cannot commit on the line any more, and the
// expectation of the thread moves to the fixed node. A head checkout needs
// the selected node to still be the head when the commit runs: a head that
// another copy advanced under the plan refuses the commit, and the plan and
// both of its ends stay where they are.
func TestHistoricalCheckoutAndHeadCAS(t *testing.T) {
	ctx := t.Context()
	t.Run("a historical checkout binds the fixed node and moves no line", func(t *testing.T) {
		f := newSwitchFixture(t)
		plan, outcome, apply := appliedSwitch(t, f, "op:switch", switchRouteHistory, f.target, "ui")
		result, err := f.seat.CommitSwitch(ctx, commitRequest(f, plan, outcome, apply))
		requireOK(t, err)
		if result.Adopted || result.Generation != 2 || result.Node != f.target.NodeID || result.Line != f.line {
			t.Fatalf("the commit installed %+v, want generation 2 at %v", result, f.target)
		}
		if result.Attachment != switchAttachHistory {
			t.Fatalf("the copy is attached as %q, want a fixed node", result.Attachment)
		}
		head, err := f.workspace.LineHead(ctx, f.line)
		requireOK(t, err)
		if head != f.base.NodeID {
			t.Fatalf("the historical checkout moved the head of the line to %v, want %v", head, f.base.NodeID)
		}
		copy := copyOfLedger(t, f)
		if copy.Generation != 2 || copy.Node != f.target.NodeID || copy.Line != f.line {
			t.Fatalf("the ledger shows the copy at generation %d on %v at %v, want 2 on %v at %v",
				copy.Generation, copy.Line, copy.Node, f.line, f.target.NodeID)
		}
		ledger, err := f.workspace.ReadLedger(ctx)
		requireOK(t, err)
		if len(ledger.Threads) != 1 || ledger.Threads[0].Expectation.AnchorNode != f.target.NodeID ||
			ledger.Threads[0].Expectation.ExpectedGeneration != 2 {
			t.Fatalf("the expectation of the thread is %v, want the fixed node at generation 2", ledger.Threads)
		}
		// The copy shows a fixed node: a node committed on the line from
		// that node is refused, because a line writes from its head.
		_, err = f.store.CommitNode(ctx, "op:historical-write", NodeRequest{
			Line: f.line, Parent: f.target.NodeID, Changes: []Change{blobChange("a.txt", "edit", 0o644)},
		})
		if err == nil {
			t.Fatal("a node was committed on the line from the historical node")
		}
		after, err := f.workspace.LineHead(ctx, f.line)
		requireOK(t, err)
		if after != f.base.NodeID {
			t.Fatalf("the refused commit moved the head of the line to %v", after)
		}
	})

	t.Run("a head whose line advanced under the plan refuses the commit and keeps the plan", func(t *testing.T) {
		f := newSwitchFixture(t)
		// The plan targets the head the copy shows; another copy advances
		// the line before the commit runs.
		request := f.requestTo("op:switch", f.base)
		request.Selection.Route = switchRouteHead
		plan, err := f.seat.PlanSwitch(ctx, request)
		requireOK(t, err)
		apply := f.applyRequest(plan)
		moved := commitNode(t, f.store, "op:other-copy", NodeRequest{
			Line: f.line, Parent: f.node, Changes: []Change{blobChange("a.txt", "three", 0o644)},
		})
		_, err = f.seat.CommitSwitch(ctx, SwitchCommitRequest{Seat: f.seat, Plan: plan, Consent: apply.Consent})
		if !errors.Is(err, ErrLineAdvanced) {
			t.Fatalf("the commit over a moved head returned %v, want ErrLineAdvanced", err)
		}
		copy := copyOfLedger(t, f)
		if copy.Generation != 1 || copy.Node != f.node {
			t.Fatalf("the refused commit moved the copy to generation %d at %v, want 1 at %v",
				copy.Generation, copy.Node, f.node)
		}
		head, err := f.workspace.LineHead(ctx, f.line)
		requireOK(t, err)
		if head != moved.ID {
			t.Fatalf("the refused commit moved the head of the line to %v, want %v", head, moved.ID)
		}
		// The plan stays: the request still holds its anchors and no
		// commit landed.
		ledger, err := f.workspace.ReadLedger(ctx)
		requireOK(t, err)
		var pending []string
		for _, holder := range ledger.Pending {
			pending = append(pending, holder.Kind)
		}
		if !slices.Contains(pending, "switch_request") {
			t.Fatalf("the refused commit released the plan: pending %v", pending)
		}
		requireNoCommit(t, f)
		if got := f.siteContent(t, "a.txt"); got != "two" {
			t.Fatalf("the refused commit changed the site to %q", got)
		}
	})
}

// TestSharedSwitchServiceGuardAndHistoricalOutbox checks that the UI and
// the model commit through the same frame, that the binding, the generation
// and the notice are one record, that a reply of the old generation can no
// longer plan or write, and that a queued notice is never taken for the
// binding of the copy.
func TestSharedSwitchServiceGuardAndHistoricalOutbox(t *testing.T) {
	ctx := t.Context()
	t.Run("the UI commit stores the binding, the generation and the notice in one frame", func(t *testing.T) {
		f := newSwitchFixture(t)
		plan, outcome, apply := appliedSwitch(t, f, "op:switch", switchRouteHistory, f.target, "ui")
		_, bindsBefore := commitRecords(t, f)
		result, err := f.seat.CommitSwitch(ctx, commitRequest(f, plan, outcome, apply))
		requireOK(t, err)
		commits, bindsAfter := commitRecords(t, f)
		if len(commits) != 1 || bindsAfter != bindsBefore {
			t.Fatalf("the commit landed %d switch_commit records and %d bind records, want 1 and %d",
				len(commits), bindsAfter, bindsBefore)
		}
		ask := commits["op:switch:commit"]
		if ask.Bind.Outbox == nil || ask.Bind.NewGeneration != 2 || ask.Bind.NewV.NodeID != f.target.NodeID ||
			ask.Bind.NewAttachment != switchAttachHistory {
			t.Fatalf("the frame carries %+v, want the binding at generation 2 and a notice", ask.Bind)
		}
		notice := ask.Bind.Outbox
		if notice.NotificationID != string(ChildOperationID("op:switch", "ui-notice", 0)) ||
			notice.CopyID != "copy-1" || notice.Generation != 2 || notice.OldLine != f.line ||
			notice.NewLine != f.line || notice.TargetNode != f.target.NodeID || notice.ChangedCount != 1 ||
			notice.TemplateVersion != 1 || !strings.HasPrefix(notice.IdempotencyKey, "fv1:") {
			t.Fatalf("the notice carries %+v", notice)
		}
		if notice.ExactText != result.Text || len(notice.ExactText) > maxSwitchNoticeBytes {
			t.Fatalf("the notice text %q differs from the result %q or is too long", notice.ExactText, result.Text)
		}
		lookup, err := switchLookupCode(operationProject, "op:switch")
		requireOK(t, err)
		if want := "历史操作 " + lookup + "：副本 000001 在代数 000002 从线 000001 切到 000001，目标节点 " +
			shortRender(uint64(f.target.NodeID), 6) + "，变更 1 项。"; notice.ExactText != want {
			t.Fatalf("the notice text is %q, want %q", notice.ExactText, want)
		}
		ledger, err := f.workspace.ReadLedger(ctx)
		requireOK(t, err)
		if !slices.Equal(ledger.Notifications, []string{notice.NotificationID}) {
			t.Fatalf("the ledger waits on %v, want the one notice", ledger.Notifications)
		}
		copy := copyOfLedger(t, f)
		if copy.Generation != 2 || copy.Node != f.target.NodeID {
			t.Fatalf("the ledger shows the copy at generation %d at %v, want 2 at %v",
				copy.Generation, copy.Node, f.target.NodeID)
		}
		requireSwitchHoldersReleased(t, ledger)
		// A retry of the commit returns the committed result and lands no
		// second frame.
		again, err := f.seat.CommitSwitch(ctx, commitRequest(f, plan, outcome, apply))
		requireOK(t, err)
		if again.Generation != 2 || again.Adopted || again.Text != result.Text || again.Notice == nil {
			t.Fatalf("the retry returned %+v, want the first result", again)
		}
		if commits, _ = commitRecords(t, f); len(commits) != 1 {
			t.Fatalf("the retry landed a second switch_commit record")
		}
	})

	t.Run("a reply of the old generation can no longer plan or write", func(t *testing.T) {
		f := newSwitchFixture(t)
		plan, outcome, apply := appliedSwitch(t, f, "op:switch", switchRouteHistory, f.target, "ui")
		_, err := f.seat.CommitSwitch(ctx, commitRequest(f, plan, outcome, apply))
		requireOK(t, err)
		// A plan of the old generation is refused before any preview.
		if _, err := f.seat.PlanSwitch(ctx, f.requestTo("op:old-reply", f.base)); !errors.Is(err, ErrGenerationChanged) {
			t.Fatalf("the plan of the old generation returned %v, want ErrGenerationChanged", err)
		}
		if info, ok := holderRefLookup(t, f, "op:old-reply", "switch_request"); ok && info != (RecordRef{}) {
			t.Fatal("the refused plan wrote a request record")
		}
		// A write under a credential of the old generation is refused.
		read, err := f.workspace.ReadForUpdate(ctx, f.seat, UpdateRequest{Path: "a.txt", Copy: f.state})
		requireOK(t, err)
		_, err = f.workspace.Replace(ctx, f.seat, WriteRequest{
			Operation: "op:old-reply-write", Ordinal: 1,
			Row:   PlanRow{Path: "a.txt", AllowedActions: []string{writeActionReplace}},
			Read:  read.Credential,
			Grant: Grant{GrantID: "grant-old", SourceC: f.state},
			Data:  []byte("edit"),
		})
		if !errors.Is(err, ErrStaleRead) {
			t.Fatalf("the write of the old generation returned %v, want ErrStaleRead", err)
		}
	})

	t.Run("a notice is never taken for the binding", func(t *testing.T) {
		// The fold refuses a frame whose notice names another generation
		// than the binding it is stored in, even when its text renders
		// from its own facts.
		f := newSwitchFixture(t)
		plan, outcome, apply := appliedSwitch(t, f, "op:switch", switchRouteHistory, f.target, "ui")
		_, err := f.seat.CommitSwitch(ctx, commitRequest(f, plan, outcome, apply))
		requireOK(t, err)
		commits, _ := commitRecords(t, f)
		original := commits["op:switch:commit"]
		originalOut := committedOut(t, f, "op:switch:commit")
		g := newSwitchFixture(t)
		gPlan, gOutcome, _ := appliedSwitch(t, g, "op:switch", switchRouteHistory, g.target, "ui")
		if gPlan.Seal.Digest != plan.Seal.Digest || gOutcome.PreparedRef.Seq != outcome.PreparedRef.Seq {
			t.Fatal("fixture: the second fixture prepared another switch")
		}
		tampered := original
		retargetCommit(t, g, &tampered)
		tampered.Bind.Outbox.Generation = 1
		tampered.Bind.Outbox.ExactText, err = renderSwitchNotice(operationProject, 1, tampered.Bind.Outbox)
		requireOK(t, err)
		if _, _, err := g.store.AppendOperation(ctx, "op:switch:commit", &tampered, &originalOut); !errors.Is(err, ErrCorruptLog) {
			t.Fatalf("the frame whose notice names the old generation was accepted: %v", err)
		}
		requireNoCommit(t, g)
	})

	t.Run("the model commit binds the direct request and stores no notice", func(t *testing.T) {
		f := newSwitchFixture(t)
		plan, outcome, apply := appliedSwitch(t, f, "op:switch", switchRouteHistory, f.target, "model")
		request := commitRequest(f, plan, outcome, apply)
		if _, err := f.seat.CommitSwitch(ctx, request); !errors.Is(err, ErrInvalid) {
			t.Fatalf("the model switch without a direct request returned %v, want ErrInvalid", err)
		}
		requireNoCommit(t, f)
		guard := modelGuard(plan)
		request.Guard = guard
		result, err := f.seat.CommitSwitch(ctx, request)
		requireOK(t, err)
		if result.Generation != 2 || result.Notice != nil || result.Text == "" {
			t.Fatalf("the model commit returned %+v, want generation 2, no notice and a fact line", result)
		}
		if !strings.HasPrefix(result.Text, "历史操作 ") || !strings.HasSuffix(result.Text, "变更 1 项。") {
			t.Fatalf("the fact line of the model switch is %q", result.Text)
		}
		commits, _ := commitRecords(t, f)
		ask := commits["op:switch:commit"]
		if ask.Bind.GuardQ == nil || *ask.Bind.GuardQ != *guard || ask.Bind.Outbox != nil {
			t.Fatalf("the frame carries the guard %v and the notice %v, want the direct request and none", ask.Bind.GuardQ, ask.Bind.Outbox)
		}
		ledger, err := f.workspace.ReadLedger(ctx)
		requireOK(t, err)
		if len(ledger.Notifications) != 0 {
			t.Fatalf("the model switch queued %v", ledger.Notifications)
		}
	})
}

// retargetCommit moves a frame captured from one fixture onto the copy of
// another: the two fixtures hold the same switch, each under its own root
// registration.
func retargetCommit(t *testing.T, f *switchFixture, ask *SwitchCommitAsk) {
	t.Helper()
	registration := copyOfLedger(t, f).Registration
	ask.Bind.OldR = &registration
	ask.Bind.NewR = registration
	ask.Bind.DutyEffect.OldC.RegistrationID = registration.RegistrationID
	ask.Bind.DutyEffect.NewC.RegistrationID = registration.RegistrationID
	ask.EndCheck.RootRegistrationID = registration.RegistrationID
}

// requireSwitchHoldersReleased holds that nothing of the switch of the
// fixture is pending any more: no holder of its operation, no write intent
// and no stop proof. The boundary duty of the fixture is not the switch's.
func requireSwitchHoldersReleased(t *testing.T, ledger LedgerState) {
	t.Helper()
	for _, holder := range ledger.Pending {
		switch {
		case holder.Kind == "write_intent" || holder.Kind == "stopped" || holder.Kind == "load_intent" ||
			holder.Kind == "program_start" || (strings.HasPrefix(holder.Op, "op:switch") && holder.Op != "op:switch-duty"):
			t.Fatalf("the committed switch still holds %s %q as pending work", holder.Kind, holder.Op)
		}
	}
}

// holderRefLookup returns the reference of a record of the fixture's log,
// or the zero reference when none exists.
func holderRefLookup(t *testing.T, f *switchFixture, op, step string) (RecordRef, bool) {
	t.Helper()
	var ref RecordRef
	found := false
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		info, ok := idx.ext.records[recordKey(op, step)]
		if ok {
			ref, found = RecordRef{Seq: info.Seq, Op: info.Op, Step: info.Step}, true
		}
		return nil
	}))
	return ref, found
}

// TestModelSwitchWritesNoOutbox checks that a model switch stores no notice:
// the frame of a model switch carries none, the ledger waits on none, and
// the fold refuses a frame that queues one over a model preparation.
func TestModelSwitchWritesNoOutbox(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	plan, outcome, apply := appliedSwitch(t, f, "op:switch", switchRouteHistory, f.target, "model")
	request := commitRequest(f, plan, outcome, apply)
	request.Guard = modelGuard(plan)
	result, err := f.seat.CommitSwitch(ctx, request)
	requireOK(t, err)
	if result.Notice != nil {
		t.Fatalf("the model switch queued %+v", result.Notice)
	}
	commits, _ := commitRecords(t, f)
	original := commits["op:switch:commit"]
	if original.Bind.Outbox != nil {
		t.Fatal("the frame of the model switch carries a notice")
	}
	originalOut := committedOut(t, f, "op:switch:commit")
	ledger, err := f.workspace.ReadLedger(ctx)
	requireOK(t, err)
	if len(ledger.Notifications) != 0 {
		t.Fatalf("the ledger waits on %v after a model switch", ledger.Notifications)
	}
	// A frame that queues a notice over the model preparation is refused
	// by the fold, whatever its facts say.
	g := newSwitchFixture(t)
	gPlan, gOutcome, gApply := appliedSwitch(t, g, "op:switch", switchRouteHistory, g.target, "model")
	tampered := original
	retargetCommit(t, g, &tampered)
	tampered.Bind.Outbox = &OutboxItem{
		NotificationID: string(ChildOperationID("op:switch", "ui-notice", 0)), OperationID: "op:switch",
		Thread: original.Bind.Thread, CopyID: "copy-1", Generation: 2,
		OldLine: original.Bind.OldV.LineID, NewLine: original.Bind.NewV.LineID, TargetNode: g.target.NodeID,
		ChangedCount: 1, TemplateVersion: 1,
	}
	tampered.Bind.Outbox.IdempotencyKey = switchNoticeKey(operationProject, tampered.Bind.Outbox.Thread, tampered.Bind.Outbox.NotificationID)
	tampered.Bind.Outbox.ExactText, err = renderSwitchNotice(operationProject, 1, tampered.Bind.Outbox)
	requireOK(t, err)
	if _, _, err := g.store.AppendOperation(ctx, "op:switch:commit", &tampered, &originalOut); !errors.Is(err, ErrCorruptLog) {
		t.Fatalf("the frame that queues a notice over a model switch was accepted: %v", err)
	}
	requireNoCommit(t, g)
	if gPlan.Source != plan.Source || gOutcome.PreparedRef != outcome.PreparedRef || gApply.Grant.GrantID == "" {
		t.Fatal("fixture: the second fixture prepared another switch")
	}
}

// TestSwitchBumpsGenerationOnceEvenWithZeroWrites checks that a deliberate
// whole restore to a node whose content the site already holds grows the
// generation exactly once, and that a target the copy already shows is
// adopted without a frame of this lane.
func TestSwitchBumpsGenerationOnceEvenWithZeroWrites(t *testing.T) {
	ctx := t.Context()
	t.Run("a restore that changes no file still grows the generation once", func(t *testing.T) {
		f := newSwitchFixture(t)
		// Two nodes on a side line: one that changes the file and one that
		// brings it back. The last one has the tree of the copy.
		first := commitNode(t, f.store, "op:away", NodeRequest{
			NewLine: "side", Parent: f.node, Changes: []Change{blobChange("a.txt", "three", 0o644)},
		})
		back := commitNode(t, f.store, "op:back", NodeRequest{
			Line: first.Line, Parent: first.ID, Changes: []Change{blobChange("a.txt", "two", 0o644)},
		})
		plan, outcome, apply := appliedSwitch(t, f, "op:switch", switchRouteHead, VersionRef{LineID: back.Line, NodeID: back.ID}, "ui")
		if len(outcome.Writes) != 0 {
			t.Fatalf("fixture: the restore wrote %d files, want none", len(outcome.Writes))
		}
		result, err := f.seat.CommitSwitch(ctx, commitRequest(f, plan, outcome, apply))
		requireOK(t, err)
		if result.Generation != 2 || result.Node != back.ID {
			t.Fatalf("the commit returned generation %d at %v, want 2 at %v", result.Generation, result.Node, back.ID)
		}
		if result.Notice == nil || result.Notice.ChangedCount != 0 || !strings.HasSuffix(result.Text, "变更 0 项。") {
			t.Fatalf("the notice of the restore is %+v, text %q", result.Notice, result.Text)
		}
		if copy := copyOfLedger(t, f); copy.Generation != 2 {
			t.Fatalf("the copy is at generation %d, want 2", copy.Generation)
		}
		commits, binds := commitRecords(t, f)
		if len(commits) != 1 || binds != 1 {
			t.Fatalf("the restore landed %d switch_commit records and %d bind records, want 1 and the one of the fixture", len(commits), binds)
		}
		// A retry does not grow the generation again.
		again, err := f.seat.CommitSwitch(ctx, commitRequest(f, plan, outcome, apply))
		requireOK(t, err)
		if again.Generation != 2 || copyOfLedger(t, f).Generation != 2 {
			t.Fatalf("the retry moved the copy to generation %d", copyOfLedger(t, f).Generation)
		}
	})

	t.Run("a target the copy already shows is adopted without a frame or a growth", func(t *testing.T) {
		f := newSwitchFixture(t)
		// The copy is bound to the head and the site holds its content:
		// a switch to the head itself adopts the current expectation.
		request := f.requestTo("op:switch", f.base)
		request.Selection.Route = switchRouteHead
		plan, err := f.seat.PlanSwitch(ctx, request)
		requireOK(t, err)
		apply := f.applyRequest(plan)
		result, err := f.seat.CommitSwitch(ctx, SwitchCommitRequest{
			Seat: f.seat, Plan: plan, Consent: apply.Consent,
		})
		requireOK(t, err)
		if !result.Adopted || result.Generation != 1 || result.Node != f.node || result.Notice != nil {
			t.Fatalf("the adoption returned %+v", result)
		}
		if result.Commit.Step != "bind" || result.Commit.Op != "op:switch:adopt" {
			t.Fatalf("the adoption committed %+v, want the bind of the adoption", result.Commit)
		}
		commits, binds := commitRecords(t, f)
		if len(commits) != 0 || binds != 2 {
			t.Fatalf("the adoption landed %d switch_commit records and %d bind records, want 0 and 2", len(commits), binds)
		}
		if copy := copyOfLedger(t, f); copy.Generation != 1 {
			t.Fatalf("the adoption moved the copy to generation %d", copy.Generation)
		}
		ledger, err := f.workspace.ReadLedger(ctx)
		requireOK(t, err)
		if len(ledger.Notifications) != 0 {
			t.Fatalf("the adoption queued %v", ledger.Notifications)
		}
		// A target the copy does not show is refused without a
		// preparation: a restore commits only through its preparation.
		other := f.requestTo("op:unprepared", f.target)
		otherPlan, err := f.seat.PlanSwitch(ctx, other)
		requireOK(t, err)
		otherApply := f.applyRequest(otherPlan)
		_, err = f.seat.CommitSwitch(ctx, SwitchCommitRequest{Seat: f.seat, Plan: otherPlan, Consent: otherApply.Consent})
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("the unprepared restore returned %v, want ErrInvalid", err)
		}
	})
}

// TestSwitchCommitNewLineInstallsLineAtTarget checks the new-line route: the
// commit installs a line of the requested name at the selected node and
// binds the copy to its head.
func TestSwitchCommitNewLineInstallsLineAtTarget(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	request := f.requestTo("op:switch", f.target)
	request.Selection.Route = switchRouteNewLine
	request.Selection.NewLineName = "exp"
	plan, err := f.seat.PlanSwitch(ctx, request)
	requireOK(t, err)
	apply := f.applyRequest(plan)
	outcome, err := f.seat.ApplySwitch(ctx, apply)
	requireOK(t, err)
	result, err := f.seat.CommitSwitch(ctx, commitRequest(f, plan, outcome, apply))
	requireOK(t, err)
	if result.Line == f.line || result.Node == 0 || result.Node == f.target.NodeID {
		t.Fatalf("the commit bound the copy to line %v at %v, want a new line at a new node", result.Line, result.Node)
	}
	lines, err := f.store.Lines(ctx)
	requireOK(t, err)
	var installed LineInfo
	for _, line := range lines {
		if line.ID == result.Line {
			installed = line
		}
	}
	if installed.Name != "exp" || installed.Head != result.Node {
		t.Fatalf("the installed line is %+v, want %q headed at %v", installed, "exp", result.Node)
	}
	commits, _ := commitRecords(t, f)
	ask := commits["op:switch:commit"]
	if ask.LineEffect.Kind != switchLineCreate || ask.LineEffect.Head != f.target.NodeID ||
		ask.ResultNode != result.Node || ask.VisibleI.Kind != "new" || ask.VisibleI.Parent != f.target.NodeID ||
		ask.VisibleI.Tree != nodeTreeHash(t, f.store, f.target.NodeID) {
		t.Fatalf("the frame installs %+v from %+v", ask.LineEffect, ask.VisibleI)
	}
	node, err := f.store.Node(ctx, result.Node)
	requireOK(t, err)
	if node.Parent != f.target.NodeID || node.Line != result.Line {
		t.Fatalf("the installed node is %+v, want a child of %v on line %v", node, f.target.NodeID, result.Line)
	}
	head, err := f.workspace.LineHead(ctx, f.line)
	requireOK(t, err)
	if head != f.base.NodeID {
		t.Fatalf("the new-line switch moved the head of the source line to %v", head)
	}
	// The copy shows the head of its new line.
	if copy := copyOfLedger(t, f); copy.Generation != 2 || copy.Line != result.Line || copy.Node != result.Node {
		t.Fatalf("the ledger shows the copy at generation %d on %v at %v", copy.Generation, copy.Line, copy.Node)
	}
}

// TestSwitchCommitAdvanceCASInstallsCandidate checks the source route: the
// commit installs the private candidate of a single-file restore on the
// source line, moves the head from the saved source to it and keeps the
// provenance.
func TestSwitchCommitAdvanceCASInstallsCandidate(t *testing.T) {
	ctx := t.Context()
	f, _, _ := newManagedSwitchFixture(t, "clean")
	writeFile(t, f.root, "notes.txt", "source-only")
	request := f.requestTo("op:switch", f.target)
	request.Selection = Selection{
		Action: switchActionSingleFile, Route: switchRouteAppendSource, TargetV: f.target, Path: "a.txt",
	}
	plan, err := f.seat.PlanSwitch(ctx, request)
	requireOK(t, err)
	apply := f.applyRequest(plan)
	outcome, err := f.seat.ApplySwitch(ctx, apply)
	requireOK(t, err)
	result, err := f.seat.CommitSwitch(ctx, commitRequest(f, plan, outcome, apply))
	requireOK(t, err)
	if result.Line != f.line || result.Node == 0 || result.Node == plan.Source {
		t.Fatalf("the commit bound the copy to %v at %v, want the source line at a new node", result.Line, result.Node)
	}
	head, err := f.workspace.LineHead(ctx, f.line)
	requireOK(t, err)
	if head != result.Node {
		t.Fatalf("the head of the source line is %v, want the candidate %v", head, result.Node)
	}
	node, err := f.store.Node(ctx, result.Node)
	requireOK(t, err)
	if node.Parent != plan.Source || node.Origin.From != f.target.NodeID || !slices.Equal(node.Origin.Paths, []string{"a.txt"}) {
		t.Fatalf("the candidate is %+v, want a child of %v taken from %v at a.txt", node, plan.Source, f.target.NodeID)
	}
	commits, _ := commitRecords(t, f)
	ask := commits["op:switch:commit"]
	if ask.LineEffect.Kind != switchLineAdvance || ask.LineEffect.ExpectedHead != plan.Source ||
		ask.LineEffect.NewHead != result.Node || ask.ResultNode != result.Node {
		t.Fatalf("the frame applies %+v for %v", ask.LineEffect, ask.ResultNode)
	}
	if copy := copyOfLedger(t, f); copy.Generation != 2 || copy.Node != result.Node {
		t.Fatalf("the ledger shows the copy at generation %d at %v", copy.Generation, copy.Node)
	}
}

// TestSwitchCommitAppliesBindingGenerationAndLoadProofTogether checks that
// a switch whose copy holds a resident program commits the binding, the
// generation and the evidence of the load in one frame: a preparation that
// requires a load refuses a commit without the evidence, and a reopened
// projection shows the binding and the load together.
func TestSwitchCommitAppliesBindingGenerationAndLoadProofTogether(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	program := Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"}
	appendRecord(t, f.store, "op:attach", &ProgramAttachAsk{
		Project: operationProject, Obligation: f.obligation, Copy: f.state,
		Program: program, State: programStateClean,
		PairedNode: &f.base.NodeID, PairedTree: f.tree,
	}, &ProgramAttachOut{AtUTCns: 11})
	proof := StopProof{
		Stop: StopEvidence{
			Method: "cgroup", IssuerID: "host", InstanceID: "inst-1",
			ExecutionDomain: "domain-1", ArmID: "arm-1",
			Copy: f.state,
		},
		Disposition: "joined", SealID: "seal-1", LastWriteOrdinal: 1,
	}
	target := commitNode(t, f.store, "op:new", NodeRequest{
		NewLine: "with-c", Parent: f.node,
		Changes: []Change{blobChange("c.txt", "fresh", 0o644)},
	})
	targetRequest := f.requestTo("op:switch", VersionRef{LineID: target.Line, NodeID: target.ID})
	targetRequest.Selection.Route = switchRouteHead
	plan, err := f.seat.PlanSwitch(ctx, targetRequest)
	requireOK(t, err)
	adapter := &loadFakeProgram{program: program}
	load := ManagedLoadRequest{
		Obligation: f.obligation, LoadOp: "op:load", ParentSwitchOp: "op:switch", AttemptOp: "op:attempt",
		Owner: f.owner, Copy: f.state, SourceV: f.base, SourceHigh: 1, SourceSavedThrough: 1,
		TargetC: f.state, TargetV: plan.Target, TargetProgram: program,
		ExpectedTree: targetTree(t, f, target.ID), Plan: plan.Rows, Adapter: adapter,
	}
	apply := f.applyRequest(plan)
	apply.Load = &load
	apply.Proof = &proof
	outcome, err := f.seat.ApplySwitch(ctx, apply)
	requireOK(t, err)
	if outcome.Load == nil {
		t.Fatal("the application proved no load")
	}
	// A commit without the evidence is refused and lands nothing.
	request := commitRequest(f, plan, outcome, apply)
	if _, err := f.seat.CommitSwitch(ctx, request); !errors.Is(err, ErrLoadUnconfirmed) {
		t.Fatalf("the commit without the load evidence returned %v, want ErrLoadUnconfirmed", err)
	}
	requireNoCommit(t, f)
	// The commit with the evidence lands the binding, the generation and
	// the evidence together.
	request.Load = outcome.Load
	result, err := f.seat.CommitSwitch(ctx, request)
	requireOK(t, err)
	if result.Generation != 2 || result.Node != target.ID {
		t.Fatalf("the commit returned generation %d at %v, want 2 at %v", result.Generation, result.Node, target.ID)
	}
	commits, _ := commitRecords(t, f)
	ask := commits["op:switch:commit"]
	wantLoad, err := encodeCanonical(outcome.Load.Load)
	requireOK(t, err)
	gotLoad, err := encodeCanonical(ask.Bind.ProgramLoads)
	requireOK(t, err)
	if len(ask.Bind.ProgramLoads) != 1 || !strings.Contains(string(gotLoad), string(wantLoad)) ||
		ask.Bind.ResidentAfter != programStateClean || ask.LoadRef == nil ||
		*ask.LoadRef != outcome.Load.Load.IntentRef || ask.EndCheck.ProgramProofRef == nil {
		t.Fatalf("the frame carries %s, resident state %q and proof %v, want the evidence %s", gotLoad, ask.Bind.ResidentAfter, ask.LoadRef, wantLoad)
	}
	// A projection rebuilt from the log alone shows the same facts: the
	// binding, the expectation and the paired program.
	reopened, err := Open(ctx, f.repo)
	requireOK(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	for _, store := range []*Store{f.store, reopened} {
		var live programState
		requireOK(t, store.withReadIndex(ctx, func(idx *index) error {
			state := idx.ext.copies["copy-1"]
			if state.Generation != 2 || state.Node != target.ID {
				t.Errorf("the copy is at generation %d at %v, want 2 at %v", state.Generation, state.Node, target.ID)
			}
			if expectation := idx.ext.threads[threadKey(plan.Thread)]; expectation.ExpectedGeneration != 2 ||
				expectation.AnchorNode != target.ID {
				t.Errorf("the thread expects %v", expectation)
			}
			live = *idx.ext.programs["prog-1"]
			return nil
		}))
		if live.PairedTree != load.ExpectedTree || live.PairedNode != target.ID || live.State != programStateClean ||
			!live.ResidentLoaded || live.Copy.Generation != 2 {
			t.Fatalf("the program is %+v after the commit, want the target paired at generation 2", live)
		}
	}
	// The report of the load is a published object the frame roots.
	if !objectExists(t, reopened, outcome.Load.Load.ReceiptOrStatusBlob) {
		t.Fatal("the report of the load is not published")
	}
}

// TestSwitchCommitSurvivesReopen checks that a committed switch reads back
// the same after the repository is reopened: the binding, the expectation,
// the pending notice and the released holders.
func TestSwitchCommitSurvivesReopen(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	plan, outcome, apply := appliedSwitch(t, f, "op:switch", switchRouteHistory, f.target, "ui")
	result, err := f.seat.CommitSwitch(ctx, commitRequest(f, plan, outcome, apply))
	requireOK(t, err)
	reopened, err := Open(ctx, f.repo)
	requireOK(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	var out LedgerState
	requireOK(t, reopened.withReadIndex(ctx, func(idx *index) error {
		out = ledgerStateOf(idx, operationProject)
		return nil
	}))
	if len(out.Copies) != 1 || out.Copies[0].Generation != 2 || out.Copies[0].Node != f.target.NodeID {
		t.Fatalf("the reopened ledger shows %v", out.Copies)
	}
	if !slices.Equal(out.Notifications, []string{result.Notice.NotificationID}) {
		t.Fatalf("the reopened ledger waits on %v", out.Notifications)
	}
	requireSwitchHoldersReleased(t, out)
}

// switchCutState is the folded state a reopened repository shows after a cut
// around the commit of a switch: the binding, the expectation, the notices,
// the pending holders, the lines and the nodes.
type switchCutState struct {
	generation    uint64
	line          LineID
	node          NodeID
	head          NodeID
	anchor        NodeID
	expectation   uint64
	notifications string
	pending       string
	lines         int
	nodes         int
	commits       int
}

// switchCutStateOf reads the state of the fixture's switch from a store.
func switchCutStateOf(t *testing.T, s *Store) switchCutState {
	t.Helper()
	var state switchCutState
	requireOK(t, s.withReadIndex(t.Context(), func(idx *index) error {
		copy := idx.ext.copies["copy-1"]
		state.generation, state.line, state.node = copy.Generation, copy.Line, copy.Node
		state.head = idx.lines[copy.Line].Head
		expectation := idx.ext.threads[threadKey(ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"})]
		state.anchor, state.expectation = expectation.AnchorNode, expectation.ExpectedGeneration
		state.notifications = strings.Join(notificationsOf(idx), ",")
		var pending []string
		for _, holder := range pendingWorkOf(idx) {
			if holder.Kind == "boundary_open" {
				continue
			}
			pending = append(pending, holder.Kind+" "+holder.Op)
		}
		slices.Sort(pending)
		state.pending = strings.Join(pending, ",")
		state.lines, state.nodes = len(idx.lines), len(idx.nodes)
		for _, stored := range idx.receipts {
			if stored.kind == "switch_commit" {
				state.commits++
			}
		}
		return nil
	}))
	return state
}

// modelSwitchIncarnation is one incarnation of the switch fixture over a
// modeled repository: the power cut discards everything the model did not
// sync.
type modelSwitchIncarnation struct {
	set          *modelFSSet
	repo         string
	store        *Store
	commit       SwitchCommitRequest
	registration Registration
	seat         *Seat
	obligation   ObligationID
	owner        Owner
	state        CopyState
	base         VersionRef
	target       VersionRef
	line         LineID
	node         NodeID
	tree         string
	capacity     *CapacityManager
	limits       CaptureLimits
}

// newModelSwitchIncarnation builds the fixture over a modeled repository:
// the two nodes, the registered copy, the seat, the boundary duty and the
// managed tree, as the ordinary fixture does.
func newModelSwitchIncarnation(t *testing.T, survive bool) *modelSwitchIncarnation {
	t.Helper()
	if !platformSupported() {
		t.Skip("repository locking unavailable")
	}
	base := t.TempDir()
	env := &modelSwitchIncarnation{
		repo: filepath.Join(base, "repofs", "repo"),
	}
	ws := filepath.Join(base, "wsfs", "ws")
	registryPath := filepath.Join(base, "roots.json")
	// The capacity arenas are modeled too: the reservation of the switch
	// allocates real blocks through the filesystem seam.
	arenaWS, arenaRecovery := filepath.Join(base, "capwsfs", "workspace"), filepath.Join(base, "caprecfs", "recovery")
	requireOK(t, os.MkdirAll(arenaWS, 0o755))
	requireOK(t, os.MkdirAll(arenaRecovery, 0o755))
	env.set = newModelFSSet(t, env.repo, arenaWS, arenaRecovery)
	for _, m := range env.set.models {
		m.survive = survive
	}
	s, err := Create(t.Context(), env.repo, withFS(env.set))
	requireOK(t, err)
	t.Cleanup(func() { _ = s.Close() })
	env.store = s
	first := commitNode(t, s, "op:node-1", NodeRequest{NewLine: "main", Changes: []Change{blobChange("a.txt", "one", 0o644)}})
	second := commitNode(t, s, "op:node-2", NodeRequest{
		Line: first.Line, Parent: first.ID, Changes: []Change{blobChange("a.txt", "two", 0o644)},
	})
	env.line, env.node, env.tree = second.Line, second.ID, nodeTreeHash(t, s, second.ID)
	env.base = VersionRef{LineID: second.Line, NodeID: second.ID}
	env.target = VersionRef{LineID: second.Line, NodeID: first.ID}
	requireOK(t, os.MkdirAll(ws, 0o755))
	registry, err := OpenRootRegistry(registryPath)
	requireOK(t, err)
	registration, err := registry.RegisterRoot(t.Context(), ws)
	requireOK(t, err)
	appendRecord(t, s, "op:project", &ProjectOpenAsk{
		Project: operationProject, MetaProjectID: "meta-1", ShortRadix: 36, ShortWidth: 6,
	}, &ProjectOpenOut{AtUTCns: 1})
	env.registration = registration
	env.state = CopyState{CopyID: "copy-1", RegistrationID: registration.RegistrationID, Generation: 1}
	appendRecord(t, s, "op:copy", &CopyRegisterAsk{
		Project: operationProject, CopyID: "copy-1", Registration: &registration,
		ScopeHash: "scope-1", Visibility: "online", InitialV: env.base,
		BaselineImage: NodeImage{Kind: "existing", NodeID: second.ID, Tree: env.tree},
	}, &CopyRegisterOut{
		AtUTCns: 2, NewCopyCodes: []uint64{1}, Generation: 1, CopyCode: 1,
		Node: second.ID, Line: second.Line,
	})
	appendRecord(t, s, "op:bind", &BindAsk{
		Project: operationProject,
		Effect: BindEffect{
			Reason: "register", CopyID: "copy-1", NewR: registration, NewGeneration: 1,
			NewV:   env.base,
			Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
			ExpectedAfter: Expectation{
				CopyID: "copy-1", ExpectedLine: second.Line, ExpectedGeneration: 1, AnchorNode: second.ID,
			},
		},
	}, &BindOut{AtUTCns: 3, Generation: 1})
	requireOK(t, registry.RegisterCopy(t.Context(), registration.RegistrationID, "copy-1"))
	workspace, err := OpenWorkspace(t.Context(), WorkspaceConfig{
		RepositoryPath: env.repo, RootRegistryPath: registryPath, WorkspacePath: ws,
		Project: operationProject, StoreNamespace: "ns", ThreadID: "th-1",
		Options: []Option{withFS(env.set)},
	})
	requireOK(t, err)
	seat, err := workspace.Acquire(t.Context(), AdmissionRequest{
		CopyID: "copy-1", Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Mode: "write",
	})
	requireOK(t, err)
	env.seat = seat
	env.obligation = "ob-switch"
	env.owner = Owner{HolderID: "holder-1", ClaimEpoch: 1}
	appendRecord(t, s, "op:switch-duty", &BoundaryOpenAsk{
		Project: operationProject, Obligation: env.obligation, Purpose: "switchSource",
		Copy: env.state, Version: env.base,
		Thread: &ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Owner: env.owner,
		SaveOp: "op:save", LoadOp: "op:load",
	}, &BoundaryOpenOut{AtUTCns: 10, NewRunNos: []uint64{1}, HostRunNo: 1})
	writeFile(t, ws, "a.txt", "two")
	env.capacity = NewCapacityManager(CapacityPlan{
		Workspace: CapacityArena{
			FsID: "fs-workspace", Root: arenaWS, ArenaID: "workspace",
			Enforce: true, Capacity: 1 << 20, MaxInodes: 256,
		},
		Recovery: CapacityArena{
			FsID: "fs-recovery", Root: arenaRecovery, ArenaID: "recovery",
			Enforce: true, Protect: true, Capacity: 1 << 20, MaxInodes: 256,
		},
	})
	env.limits = CaptureLimits{
		MaxPaths: 64, MaxWrites: 64, MaxFileBytes: 1 << 20,
		MaxStageBytes: 1 << 20, MaxPublishedBytes: 1 << 20, MaxRecoveryBytes: 1 << 20,
	}
	return env
}

// prepareApplied plans and applies the switch of the incarnation and keeps
// what the commit needs.
func (e *modelSwitchIncarnation) prepareApplied(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	request := SwitchRequest{
		Operation: "op:switch", Seat: e.seat, Obligation: e.obligation, Owner: e.owner, Copy: e.state,
		Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Base: e.base,
		Selection: Selection{Action: switchActionWhole, Route: switchRouteHistory, TargetV: e.target},
		FrontEnd:  "ui", Rules: Scope{MaxFileBytes: 1 << 20, MaxFiles: 256, MaxDepth: 8, MaxTotalBytes: 1 << 24},
		SaveOp: "op:save",
	}
	plan, err := e.seat.PlanSwitch(ctx, request)
	requireOK(t, err)
	digest, err := switchSelectionDigest(plan.Selection)
	requireOK(t, err)
	apply := SwitchApplyRequest{
		Seat: e.seat, Plan: plan, Capacity: e.capacity, Limits: e.limits,
		Consent: Consent{
			Principal: "ui", DecisionID: "decision-1", ActorT: request.Thread,
			SourceR: e.registration, SourceC: e.state,
			SourceV: plan.SourceV, SourceTree: plan.SourceTree, TargetV: plan.Target,
			SelectionDigest: digest, ScopeHash: plan.ScopeHash, SealDigest: plan.Seal.Digest,
		},
		Grant: Grant{GrantID: "grant-1", RegistrationID: e.state.RegistrationID, SourceC: e.state, SourceV: plan.SourceV, PlanOrScopeDigest: plan.Seal.Digest},
	}
	outcome, err := e.seat.ApplySwitch(ctx, apply)
	requireOK(t, err)
	e.commit = SwitchCommitRequest{
		Seat: e.seat, Plan: plan, Apply: outcome, Consent: apply.Consent, Writes: outcome.Writes,
	}
}

// commitPrepared lands the prepared switch.
func (e *modelSwitchIncarnation) commitPrepared(t *testing.T) {
	t.Helper()
	_, err := e.seat.CommitSwitch(t.Context(), e.commit)
	requireOK(t, err)
}

// reopenModelSwitch reopens the modeled repository of an incarnation after
// a power cut.
func (e *modelSwitchIncarnation) reopenModelSwitch(t *testing.T) *Store {
	t.Helper()
	set := newModelFSSet(t, e.repo)
	s, err := Open(t.Context(), e.repo, withFS(set))
	requireOK(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// cutCommit arms the power cut at the k-th durable action of the commit of
// the incarnation and reports whether it fired. The preparation ran before
// the cut was armed and is durable.
func (e *modelSwitchIncarnation) cutCommit(t *testing.T, k int) bool {
	t.Helper()
	e.prepareApplied(t)
	before := snapshotFDs(t, e.set)
	e.set.events.reset()
	cut := false
	if k > 0 {
		e.set.events.arm(k, func() {
			e.set.freeze()
			panic(modelCut{k})
		})
	}
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(modelCut); !ok {
					panic(r)
				}
				cut = true
			}
		}()
		e.commitPrepared(t)
	}()
	e.set.events.disarm()
	endIncarnation(t, e.set, before)
	return cut
}

// TestSwitchCommitAtomic cuts the power after every durable action of the
// commit of a switch, in both cut modes, and holds that a reopened
// repository shows the copy either wholly before the commit or wholly after
// it: never a new generation without the binding and the notice, and never
// a notice without the switch.
func TestSwitchCommitAtomic(t *testing.T) {
	old := newModelSwitchIncarnation(t, false)
	old.prepareApplied(t)
	before := snapshotFDs(t, old.set)
	endIncarnation(t, old.set, before)
	wantOld := switchCutStateOf(t, old.reopenModelSwitch(t))
	if wantOld.commits != 0 || wantOld.notifications != "" || wantOld.generation != 1 {
		t.Fatalf("the state before the commit is %+v", wantOld)
	}
	ref := newModelSwitchIncarnation(t, false)
	ref.prepareApplied(t)
	before = snapshotFDs(t, ref.set)
	ref.set.events.reset()
	ref.commitPrepared(t)
	total := ref.set.events.total()
	if total == 0 {
		t.Fatal("the commit performed no durable action")
	}
	wantNew := switchCutStateOf(t, ref.store)
	if wantNew.commits != 1 || wantNew.notifications == "" || wantNew.generation != 2 || wantNew.pending != "" {
		t.Fatalf("the state after the commit is %+v", wantNew)
	}
	for k := 1; k <= total; k++ {
		for _, survive := range []bool{false, true} {
			t.Run(fmt.Sprintf("k=%d/survive=%t", k, survive), func(t *testing.T) {
				env := newModelSwitchIncarnation(t, survive)
				if !env.cutCommit(t, k) {
					t.Fatalf("the cut after durable action %d of %d never fired", k, total)
				}
				got := switchCutStateOf(t, env.reopenModelSwitch(t))
				if got != wantOld && got != wantNew {
					t.Fatalf("the state after the cut is neither the old nor the new one\n got %+v\n old %+v\n new %+v", got, wantOld, wantNew)
				}
				if got.generation == 2 && (got.commits != 1 || got.notifications == "" || got.anchor != wantNew.anchor) {
					t.Fatalf("a new generation without the binding and the notice: %+v", got)
				}
				if got.notifications != "" && got.commits != 1 {
					t.Fatalf("a notice without the switch: %+v", got)
				}
			})
		}
	}
}

// The tests below are the inputs of the layer-2 gate (report
// layer2-gate-review-st_01a2752c.md), written as named tests: each was red
// on f11ada0 and is green after the fix round.

// captureRequestOver builds the Pre of a capture of a.txt over the binding
// the fixture's copy shows after a switch.
func captureRequestOver(f *switchFixture, plan SwitchPlan, generation uint64, base VersionRef) CaptureRequest {
	state := CopyState{CopyID: "copy-1", RegistrationID: f.state.RegistrationID, Generation: generation}
	rows := []PlanRow{{
		Path: "a.txt", AllowedActions: []string{"replace"},
		ExpectedF:   FileState{Type: fileTypeRegular, Blob: blobPtr(contentHash([]byte("one")).String()), Size: 3, Mode: 0o644},
		MaxNewBytes: 1 << 20,
	}}
	seal := PlanSeal{PlanID: "plan-1", PartCount: 1, RowCount: 1, Digest: planPartDigest(rows)}
	call := ToolCall{
		Request:         RequestAttempt{HostRunNo: 1, Thread: plan.Thread, Round: 1, Attempt: 1},
		DispatchOrdinal: 1, CallID: "call-1", RegistrationID: "reg-1",
		ToolName: "edit", ArgsByteLength: 3, ArgsSHA256: "args-1",
	}
	grant := Grant{
		GrantID: "grant-1", Request: call.Request, RegistrationID: "reg-1",
		ArgsByteLength: 3, ArgsSHA256: "args-1", SourceC: state, SourceV: base,
		PlanOrScopeDigest: seal.Digest, ExpiryUTCns: time.Now().Add(time.Hour).UnixNano(),
	}
	return CaptureRequest{
		Seat: f.seat, Operation: "op:edit", Obligation: f.obligation, Copy: state, Call: call, Grant: grant,
		Base: base, Targets: []string{"a.txt"}, Rows: rows, Plan: seal,
		Limits: CaptureLimits{MaxPaths: 8, MaxWrites: 8, MaxFileBytes: 1 << 20},
		Stop: StopEvidence{
			Method: "cgroup", IssuerID: "host", InstanceID: "inst-1", ExecutionDomain: "domain-1",
			ArmID: "arm-1", OperationID: "op:edit", Copy: state,
		},
		Window:    ScanWindow{Attempt: 1, StartUTCns: 10, EndUTCns: 11, ElapsedNS: 1},
		HostRunNo: 1, Description: "edit", DescriptionBy: "model",
	}
}

// TestCommitProofsEveryWriteFromTheLog checks that the writes of a switch
// are proved from the log and not from the caller's claims: the rows the
// caller hands over are the sealed rows of the preparation, the receipts
// are the receipts of the materialization, one per row that changes the
// site, and the frame digests exactly those receipts.
//
// Gate inputs: Gate41/missing (rows rewritten to ExpectedF = DesiredF under
// the kept seal, no receipts claimed) and Gate41/dup (the first receipt
// claimed twice).
func TestCommitProofsEveryWriteFromTheLog(t *testing.T) {
	ctx := t.Context()
	newTwoPathSwitch := func(t *testing.T) *switchFixture {
		f := newSwitchFixture(t)
		// The site gains a file the target does not hold: the restore
		// replaces a.txt and removes c.txt.
		writeFile(t, f.root, "c.txt", "extra")
		return f
	}
	applyTwo := func(t *testing.T, f *switchFixture) (SwitchPlan, SwitchApplyOutcome, SwitchApplyRequest) {
		plan, outcome, apply := appliedSwitch(t, f, "op:switch", switchRouteHistory, f.target, "ui")
		if len(outcome.Writes) != 2 {
			t.Fatalf("fixture: the restore holds %d receipts, want 2", len(outcome.Writes))
		}
		return plan, outcome, apply
	}

	t.Run("rows rewritten under the kept seal are not the sealed rows", func(t *testing.T) {
		f := newTwoPathSwitch(t)
		plan, outcome, apply := applyTwo(t, f)
		request := commitRequest(f, plan, outcome, apply)
		for i := range request.Plan.Rows {
			if request.Plan.Rows[i].DesiredF != nil {
				request.Plan.Rows[i].ExpectedF = *request.Plan.Rows[i].DesiredF
			}
			if request.Apply.Rows[i].DesiredF != nil {
				request.Apply.Rows[i].ExpectedF = *request.Apply.Rows[i].DesiredF
			}
		}
		request.Writes = nil
		if _, err := f.seat.CommitSwitch(ctx, request); !errors.Is(err, ErrApprovalStale) {
			t.Fatalf("the commit of rewritten rows returned %v, want ErrApprovalStale", err)
		}
		requireNoCommit(t, f)
		if got := f.siteContent(t, "a.txt"); got != "one" {
			t.Fatalf("the refused commit changed the site to %q", got)
		}
	})

	t.Run("a receipt claimed twice proves nothing", func(t *testing.T) {
		f := newTwoPathSwitch(t)
		plan, outcome, apply := applyTwo(t, f)
		request := commitRequest(f, plan, outcome, apply)
		request.Writes = []WriteReceipt{outcome.Writes[0], outcome.Writes[0]}
		if _, err := f.seat.CommitSwitch(ctx, request); !errors.Is(err, ErrSaveUnconfirmed) {
			t.Fatalf("the commit of a duplicated receipt returned %v, want ErrSaveUnconfirmed", err)
		}
		requireNoCommit(t, f)
	})

	t.Run("a receipt of a row that changes nothing is refused", func(t *testing.T) {
		f := newSwitchFixture(t)
		plan, outcome, apply := appliedSwitch(t, f, "op:switch", switchRouteHistory, f.target, "ui")
		if len(outcome.Writes) != 1 {
			t.Fatalf("fixture: the restore holds %d receipts, want 1", len(outcome.Writes))
		}
		// A second write under the preparation's operation, for the row
		// after the changing one: the log then holds a receipt where the
		// sealed plan changes nothing.
		read, err := f.workspace.ReadForUpdate(ctx, f.seat, UpdateRequest{Path: "a.txt", Copy: f.state})
		requireOK(t, err)
		_, err = f.workspace.Replace(ctx, f.seat, WriteRequest{
			Operation: switchPrepareOp(plan.Operation), Ordinal: 2,
			Row:  PlanRow{Path: "a.txt", AllowedActions: []string{writeActionReplace}},
			Read: read.Credential, Grant: apply.Grant, Limits: f.limits, Data: []byte("one"),
		})
		requireOK(t, err)
		request := commitRequest(f, plan, outcome, apply)
		if _, err := f.seat.CommitSwitch(ctx, request); !errors.Is(err, ErrSaveUnconfirmed) {
			t.Fatalf("the commit over a stray receipt returned %v, want ErrSaveUnconfirmed", err)
		}
		requireNoCommit(t, f)
	})

	t.Run("the fold refuses a frame that digests other receipts than the log holds", func(t *testing.T) {
		f := newTwoPathSwitch(t)
		plan, outcome, apply := applyTwo(t, f)
		_, err := f.seat.CommitSwitch(ctx, commitRequest(f, plan, outcome, apply))
		requireOK(t, err)
		commits, _ := commitRecords(t, f)
		original := commits["op:switch:commit"]
		originalOut := committedOut(t, f, "op:switch:commit")
		g := newTwoPathSwitch(t)
		gPlan, gOutcome, _ := appliedSwitch(t, g, "op:switch", switchRouteHistory, g.target, "ui")
		if gPlan.Seal.Digest != plan.Seal.Digest || len(gOutcome.Writes) != 2 {
			t.Fatal("fixture: the second fixture prepared another switch")
		}
		tampered := original
		retargetCommit(t, g, &tampered)
		tampered.EndCheck.ReceiptSetDigest = switchReceiptSetDigest(gOutcome.Writes[:1])
		if _, _, err := g.store.AppendOperation(ctx, "op:switch:commit", &tampered, &originalOut); !errors.Is(err, ErrCorruptLog) {
			t.Fatalf("the frame digesting one of two receipts was accepted: %v", err)
		}
		requireNoCommit(t, g)
	})
}

// TestCommitRefusesAFailedLoadReportAndAChangedDecision checks that the
// load evidence is the report the lane verified and that the frame decides
// what the preparation applied.
//
// Gate inputs: GateLoad (a redeemed load whose report was replaced by a
// failed one under a recomputed content ID) and Gate41/notice (a real UI
// frame replayed with another decision).
func TestCommitRefusesAFailedLoadReportAndAChangedDecision(t *testing.T) {
	ctx := t.Context()
	t.Run("a replaced load report commits nothing", func(t *testing.T) {
		f, plan, outcome, apply := loadProofSwitch(t)
		evidence := *outcome.Load
		receipt := *evidence.Receipt
		receipt.Outcome = "failed"
		blob, err := encodeCanonical(&receipt)
		requireOK(t, err)
		evidence.Blob = blob
		evidence.Receipt = &receipt
		evidence.Load.ReceiptOrStatusBlob = ContentID(blob)
		request := commitRequest(f, plan, outcome, apply)
		request.Load = &evidence
		if _, err := f.seat.CommitSwitch(ctx, request); !errors.Is(err, ErrLoadUnconfirmed) {
			t.Fatalf("the commit of a failed load report returned %v, want ErrLoadUnconfirmed", err)
		}
		requireNoCommit(t, f)
		// The genuine report commits.
		request.Load = outcome.Load
		if _, err := f.seat.CommitSwitch(ctx, request); err != nil {
			t.Fatalf("the commit of the genuine load report returned %v", err)
		}
	})

	t.Run("a frame that names another decision than the preparation applied is refused", func(t *testing.T) {
		f := newSwitchFixture(t)
		plan, outcome, apply := appliedSwitch(t, f, "op:switch", switchRouteHistory, f.target, "ui")
		_, err := f.seat.CommitSwitch(ctx, commitRequest(f, plan, outcome, apply))
		requireOK(t, err)
		commits, _ := commitRecords(t, f)
		original := commits["op:switch:commit"]
		originalOut := committedOut(t, f, "op:switch:commit")
		g := newSwitchFixture(t)
		appliedSwitch(t, g, "op:switch", switchRouteHistory, g.target, "ui")
		tampered := original
		retargetCommit(t, g, &tampered)
		tampered.Bind.DecisionID = "decision-9"
		if _, _, err := g.store.AppendOperation(ctx, "op:switch:commit", &tampered, &originalOut); !errors.Is(err, ErrCorruptLog) {
			t.Fatalf("the frame deciding another decision was accepted: %v", err)
		}
		requireNoCommit(t, g)
		// The service refuses a commit whose consent is not the applied
		// one, decision included.
		h := newSwitchFixture(t)
		hPlan, hOutcome, hApply := appliedSwitch(t, h, "op:switch", switchRouteHistory, h.target, "ui")
		other := commitRequest(h, hPlan, hOutcome, hApply)
		other.Consent.DecisionID = "decision-9"
		if _, err := h.seat.CommitSwitch(ctx, other); !errors.Is(err, ErrApprovalStale) {
			t.Fatalf("the commit under another decision returned %v, want ErrApprovalStale", err)
		}
		requireNoCommit(t, h)
	})
}

// loadProofSwitch plans, applies and proves the load of a switch whose copy
// holds a resident program.
func loadProofSwitch(t *testing.T) (*switchFixture, SwitchPlan, SwitchApplyOutcome, SwitchApplyRequest) {
	t.Helper()
	f := newSwitchFixture(t)
	program := Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"}
	appendRecord(t, f.store, "op:attach", &ProgramAttachAsk{
		Project: operationProject, Obligation: f.obligation, Copy: f.state,
		Program: program, State: programStateClean,
		PairedNode: &f.base.NodeID, PairedTree: f.tree,
	}, &ProgramAttachOut{AtUTCns: 11})
	proof := StopProof{
		Stop: StopEvidence{
			Method: "cgroup", IssuerID: "host", InstanceID: "inst-1",
			ExecutionDomain: "domain-1", ArmID: "arm-1",
			Copy: f.state,
		},
		Disposition: "joined", SealID: "seal-1", LastWriteOrdinal: 1,
	}
	target := commitNode(t, f.store, "op:new", NodeRequest{
		NewLine: "with-c", Parent: f.node,
		Changes: []Change{blobChange("c.txt", "fresh", 0o644)},
	})
	targetRequest := f.requestTo("op:switch", VersionRef{LineID: target.Line, NodeID: target.ID})
	targetRequest.Selection.Route = switchRouteHead
	plan, err := f.seat.PlanSwitch(t.Context(), targetRequest)
	requireOK(t, err)
	load := ManagedLoadRequest{
		Obligation: f.obligation, LoadOp: "op:load", ParentSwitchOp: "op:switch", AttemptOp: "op:attempt",
		Owner: f.owner, Copy: f.state, SourceV: f.base, SourceHigh: 1, SourceSavedThrough: 1,
		TargetC: f.state, TargetV: plan.Target, TargetProgram: program,
		ExpectedTree: targetTree(t, f, target.ID), Plan: plan.Rows, Adapter: &loadFakeProgram{program: program},
	}
	apply := f.applyRequest(plan)
	apply.Load = &load
	apply.Proof = &proof
	outcome, err := f.seat.ApplySwitch(t.Context(), apply)
	requireOK(t, err)
	if outcome.Load == nil {
		t.Fatal("the application proved no load")
	}
	return f, plan, outcome, apply
}

// TestPreparedRestoreCommitsOnceAtTheNextGeneration checks that a prepared
// restore is never adopted: whether or not it changes a file, it lands in
// one switch_commit frame, grows the generation once, queues its notice and
// releases the holders of its plan. Only an unprepared plan to the binding
// the copy already shows is adopted.
//
// Gate inputs: Gate41/alias (a prepared restore with zero writes to the
// copy's own node) and Gate41/actualRestore (a hand edit saved as P, then
// the history route back to the copy's node, which restores one file).
func TestPreparedRestoreCommitsOnceAtTheNextGeneration(t *testing.T) {
	ctx := t.Context()
	t.Run("a prepared restore with zero writes to the shown node is a frame", func(t *testing.T) {
		f := newSwitchFixture(t)
		plan, outcome, apply := appliedSwitch(t, f, "op:switch", switchRouteHead, f.base, "ui")
		if len(outcome.Writes) != 0 || !outcome.Prepared {
			t.Fatalf("fixture: the restore holds %d receipts with prepared=%t, want none prepared", len(outcome.Writes), outcome.Prepared)
		}
		result, err := f.seat.CommitSwitch(ctx, commitRequest(f, plan, outcome, apply))
		requireOK(t, err)
		if result.Adopted || result.Generation != 2 || result.Commit.Step != "switch_commit" || result.Notice == nil {
			t.Fatalf("the prepared restore returned %+v, want a switch_commit frame at generation 2 with a notice", result)
		}
		commits, binds := commitRecords(t, f)
		if len(commits) != 1 || binds != 1 {
			t.Fatalf("the prepared restore landed %d switch_commit records and %d bind records, want 1 and the one of the fixture", len(commits), binds)
		}
		if copy := copyOfLedger(t, f); copy.Generation != 2 || copy.Node != f.node {
			t.Fatalf("the copy is at generation %d at %v, want 2 at %v", copy.Generation, copy.Node, f.node)
		}
	})

	t.Run("a restore of the shown node after a hand edit is refused, never adopted", func(t *testing.T) {
		f := newSwitchFixture(t)
		writeFile(t, f.root, "a.txt", "three")
		plan, outcome, apply := appliedSwitch(t, f, "op:switch", switchRouteHistory, f.base, "ui")
		if len(outcome.Writes) != 1 {
			t.Fatalf("fixture: the restore holds %d receipts, want 1", len(outcome.Writes))
		}
		result, err := f.seat.CommitSwitch(ctx, commitRequest(f, plan, outcome, apply))
		if !errors.Is(err, ErrInvalid) || result.Adopted {
			t.Fatalf("the history restore of the shown node returned %+v, %v; want ErrInvalid and no adoption", result, err)
		}
		// The shown node is the head of its line: a history checkout may
		// not bind it, and a prepared restore is never adopted. The plan
		// stays for a re-plan or a cancel.
		if copy := copyOfLedger(t, f); copy.Generation != 1 || copy.Node != f.node {
			t.Fatalf("the refused restore moved the copy to generation %d at %v", copy.Generation, copy.Node)
		}
		commits, _ := commitRecords(t, f)
		if len(commits) != 0 {
			t.Fatalf("the refused restore landed %d switch_commit records", len(commits))
		}
		ledger, err := f.workspace.ReadLedger(ctx)
		requireOK(t, err)
		var pending []string
		for _, holder := range ledger.Pending {
			pending = append(pending, holder.Kind)
		}
		if !slices.Contains(pending, "restore_prepared") || !slices.Contains(pending, "switch_request") {
			t.Fatalf("the refused restore released its plan: pending %v", pending)
		}
	})
}

// TestHistoryCheckoutBindsNoHeadAndStaysReadOnly checks that the history
// route never binds a head (a head is bound by the head route) and that the
// node it binds stays read-only: the capture lane refuses a capture from it.
//
// Gate inputs: Gate41/historyHead and Gate41Extras/history (another line's
// current head chosen explicitly as history, then a workspace capture and a
// replace over it).
func TestHistoryCheckoutBindsNoHeadAndStaysReadOnly(t *testing.T) {
	ctx := t.Context()
	t.Run("a head is not inspected by the history route", func(t *testing.T) {
		f := newSwitchFixture(t)
		side := commitNode(t, f.store, "op:side", NodeRequest{
			NewLine: "side", Parent: f.node, Changes: []Change{blobChange("b.txt", "b", 0o644)},
		})
		plan, outcome, apply := appliedSwitch(t, f, "op:switch", switchRouteHistory, VersionRef{LineID: side.Line, NodeID: side.ID}, "ui")
		if _, err := f.seat.CommitSwitch(ctx, commitRequest(f, plan, outcome, apply)); !errors.Is(err, ErrInvalid) {
			t.Fatalf("the history checkout of a head returned %v, want ErrInvalid", err)
		}
		requireNoCommit(t, f)
	})

	t.Run("a capture from a historical binding is refused", func(t *testing.T) {
		f := newSwitchFixture(t)
		plan, outcome, apply := appliedSwitch(t, f, "op:switch", switchRouteHistory, f.target, "ui")
		result, err := f.seat.CommitSwitch(ctx, commitRequest(f, plan, outcome, apply))
		requireOK(t, err)
		if result.Attachment != switchAttachHistory {
			t.Fatalf("the copy is attached as %q, want a fixed node", result.Attachment)
		}
		head, err := f.workspace.LineHead(ctx, f.line)
		requireOK(t, err)
		if head == result.Node {
			t.Fatalf("the history route bound the head %v of the line", head)
		}
		binding := VersionRef{LineID: result.Line, NodeID: result.Node}
		_, err = f.workspace.Prepare(ctx, captureRequestOver(f, plan, result.Generation, binding))
		if !errors.Is(err, ErrStartConflict) {
			t.Fatalf("the capture over the historical binding returned %v, want ErrStartConflict", err)
		}
	})
}

// TestCommitFinishesTheConflictAndReleasesItsPins checks that a switch that
// answers a conflict finishes its decision and releases the conflict: the
// head_conflict record and the decision record hold nothing after the
// commit, and the pins of both heads are gone.
//
// Gate input: Gate41Last/decision (after adoptObserved the conflict map is
// empty but the head_conflict holder stays pending with both pins).
func TestCommitFinishesTheConflictAndReleasesItsPins(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	// The managed tree changed, so the save of the source commits a held
	// node instead of reusing the head the conflict is about.
	writeFile(t, f.root, "a.txt", "three")
	conflict, target := f.recordHeadConflict(t, "adoptObserved", f.owner)
	request := f.requestTo("op:switch", target)
	request.Selection.Route = switchRouteHead
	request.ConflictRef = &conflict
	plan, err := f.seat.PlanSwitch(ctx, request)
	requireOK(t, err)
	apply := f.applyRequest(plan)
	outcome, err := f.seat.ApplySwitch(ctx, apply)
	requireOK(t, err)
	before, err := f.workspace.ReadLedger(ctx)
	requireOK(t, err)
	var held []string
	for _, holder := range before.Pending {
		if holder.Kind == "head_conflict" || holder.Kind == "conflict_decision" {
			held = append(held, holder.Kind)
		}
	}
	if len(held) != 2 {
		t.Fatalf("fixture: the conflict holds %v before the commit, want its conflict and decision", held)
	}
	result, err := f.seat.CommitSwitch(ctx, commitRequest(f, plan, outcome, apply))
	requireOK(t, err)
	if result.Generation != 2 || result.Node != target.NodeID {
		t.Fatalf("the commit returned %+v, want generation 2 at %v", result, target)
	}
	after, err := f.workspace.ReadLedger(ctx)
	requireOK(t, err)
	if len(after.Conflicts) != 0 {
		t.Fatalf("the conflict is still open after the commit: %v", after.Conflicts)
	}
	requireSwitchHoldersReleased(t, after)
	for _, holder := range after.Pending {
		if holder.Kind == "head_conflict" || holder.Kind == "conflict_decision" {
			t.Fatalf("the finished conflict still holds %s %q", holder.Kind, holder.Op)
		}
	}
	requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
		if pins := idx.ext.pins[f.node]; pins[holderKey{Op: "op:switch-conflict", Kind: "head_conflict"}] {
			t.Errorf("the conflict still pins the original head %v: %v", f.node, pins)
		}
		return nil
	}))
}

// TestGuardBindsTheRoundAndAttemptOfTheGrant checks that the direct request
// a model switch binds is the tuple its grant and its call name: a request
// of another round or another attempt of the same run is refused by the
// service and by the fold.
//
// Gate input: Gate41Extras/guard (grant and call at round 5 attempt 3, guard
// at round 3 attempt 1 for the same run and thread, accepted at G2).
func TestGuardBindsTheRoundAndAttemptOfTheGrant(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	plan, outcome, apply := appliedSwitch(t, f, "op:switch", switchRouteHistory, f.target, "model")
	request := commitRequest(f, plan, outcome, apply)
	stale := *modelGuard(plan)
	stale.Attempt = 1
	request.Guard = &stale
	if _, err := f.seat.CommitSwitch(ctx, request); !errors.Is(err, ErrInvalid) {
		t.Fatalf("the commit of a stale direct request returned %v, want ErrInvalid", err)
	}
	requireNoCommit(t, f)
	request.Guard = modelGuard(plan)
	if _, err := f.seat.CommitSwitch(ctx, request); err != nil {
		t.Fatalf("the commit of the granted direct request returned %v", err)
	}
	// The fold refuses a frame whose direct request is not the granted one.
	commits, _ := commitRecords(t, f)
	original := commits["op:switch:commit"]
	originalOut := committedOut(t, f, "op:switch:commit")
	g := newSwitchFixture(t)
	appliedSwitch(t, g, "op:switch", switchRouteHistory, g.target, "model")
	tampered := original
	retargetCommit(t, g, &tampered)
	tampered.Bind.GuardQ = &stale
	if _, _, err := g.store.AppendOperation(ctx, "op:switch:commit", &tampered, &originalOut); !errors.Is(err, ErrCorruptLog) {
		t.Fatalf("the frame binding a stale direct request was accepted: %v", err)
	}
	requireNoCommit(t, g)
}

// TestNoticeFactsMatchThePreparationAndTheModelRetryReplaysThem checks that
// the notice names the selected node and the proved count of the switch,
// and that a retry of a model switch replays its fact line instead of
// returning nothing.
//
// Gate inputs: Gate41/notice (a notice re-rendered after changing the target
// to the old node or the count from 1 to 12) and Gate41/retry (the model
// replay returned 0 bytes of text).
func TestNoticeFactsMatchThePreparationAndTheModelRetryReplaysThem(t *testing.T) {
	ctx := t.Context()
	t.Run("a notice with another target or another count is refused", func(t *testing.T) {
		f := newSwitchFixture(t)
		plan, outcome, apply := appliedSwitch(t, f, "op:switch", switchRouteHistory, f.target, "ui")
		_, err := f.seat.CommitSwitch(ctx, commitRequest(f, plan, outcome, apply))
		requireOK(t, err)
		commits, _ := commitRecords(t, f)
		original := commits["op:switch:commit"]
		originalOut := committedOut(t, f, "op:switch:commit")
		for _, change := range []struct {
			name   string
			mutate func(*OutboxItem)
		}{
			{"target", func(item *OutboxItem) { item.TargetNode = f.node }},
			{"count", func(item *OutboxItem) { item.ChangedCount = 12 }},
		} {
			g := newSwitchFixture(t)
			appliedSwitch(t, g, "op:switch", switchRouteHistory, g.target, "ui")
			tampered := original
			retargetCommit(t, g, &tampered)
			change.mutate(tampered.Bind.Outbox)
			tampered.Bind.Outbox.ExactText, err = renderSwitchNotice(operationProject, 1, tampered.Bind.Outbox)
			requireOK(t, err)
			if _, _, err := g.store.AppendOperation(ctx, "op:switch:commit", &tampered, &originalOut); !errors.Is(err, ErrCorruptLog) {
				t.Fatalf("the frame whose notice carries another %s was accepted: %v", change.name, err)
			}
			requireNoCommit(t, g)
		}
	})

	t.Run("a retry of a model switch replays its fact line", func(t *testing.T) {
		f := newSwitchFixture(t)
		plan, outcome, apply := appliedSwitch(t, f, "op:switch", switchRouteHistory, f.target, "model")
		request := commitRequest(f, plan, outcome, apply)
		request.Guard = modelGuard(plan)
		result, err := f.seat.CommitSwitch(ctx, request)
		requireOK(t, err)
		if result.Text == "" || result.Notice != nil {
			t.Fatalf("the model commit returned the text %q and the notice %v", result.Text, result.Notice)
		}
		again, err := f.seat.CommitSwitch(ctx, request)
		requireOK(t, err)
		if again.Text != result.Text || again.Generation != result.Generation || again.Notice != nil {
			t.Fatalf("the retry returned the text %q (%d bytes) and generation %d, want the first text (%d bytes) at generation %d",
				again.Text, len(again.Text), again.Generation, len(result.Text), result.Generation)
		}
		// The replayed facts survive a reopen as well.
		reopened, err := Open(ctx, f.repo)
		requireOK(t, err)
		t.Cleanup(func() { _ = reopened.Close() })
		var text string
		requireOK(t, reopened.withReadIndex(ctx, func(idx *index) error {
			// The facts are in the log: the sealed rows of the plan, the
			// receipts under the preparation and the binding of the frame.
			var part PlanPartAsk
			if err := decodeCanonicalShape(idx.receipts[receiptKey{"op:switch:plan", "plan_part"}].ask, &part); err != nil {
				return err
			}
			changed := 0
			for i, row := range part.Rows {
				if _, ok := receiptOf(idx, "op:switch:prepare", uint64(i+1)); ok && row.DesiredF != nil {
					changed++
				}
			}
			var frame SwitchCommitAsk
			if err := decodeCanonicalShape(idx.receipts[receiptKey{"op:switch:commit", "switch_commit"}].ask, &frame); err != nil {
				return err
			}
			facts := &OutboxItem{
				OperationID: "op:switch", Thread: frame.Bind.Thread, CopyID: "copy-1",
				Generation: frame.Bind.NewGeneration, OldLine: frame.Bind.OldV.LineID, NewLine: frame.Bind.NewV.LineID,
				TargetNode: f.target.NodeID, ChangedCount: int64(changed), TemplateVersion: switchNoticeTemplate,
			}
			text, err = renderSwitchNotice(operationProject, idx.ext.copies["copy-1"].Code, facts)
			return err
		}))
		if text != result.Text {
			t.Fatalf("the facts read back from the reopened log render %q, want the committed text %q", text, result.Text)
		}
	})
}

// The tests below are the two inputs of the layer-2 round-2 gate (report
// layer2-gate-review-st_01a276fe-round2.md), written as named tests: each
// was red on 4174376 and is green after the third fix round.

// TestAdoptionHonoursTheDurablePreparation checks that an adoption never
// rides over a preparation the log holds: a caller that hides the applied
// preparation (Apply zero, no receipts) is refused, the copy stays at its
// generation, nothing is adopted, the plan stays for its commit or its
// cancel, and the proper commit settles once at the next generation.
//
// Gate inputs: Gate41/hiddenPrep (a zero-write preparation hidden behind
// an empty Apply, adopted at G1, then a second settle at G2 on resubmission)
// and Gate41Extras/hiddenWrites (a return to the copy's node below a
// competitor after a hand edit: one real write, hidden, adopted at G1 with
// the request, the preparation and the write intent pending).
func TestAdoptionHonoursTheDurablePreparation(t *testing.T) {
	ctx := t.Context()
	requireRefused := func(t *testing.T, f *switchFixture, plan SwitchPlan, consent Consent) {
		t.Helper()
		bindsBefore, _ := commitKinds(t, f)
		result, err := f.seat.CommitSwitch(ctx, SwitchCommitRequest{Seat: f.seat, Plan: plan, Consent: consent})
		if !errors.Is(err, ErrInvalid) || result.Adopted {
			t.Fatalf("the commit over a hidden preparation returned %+v, %v; want ErrInvalid and no adoption", result, err)
		}
		if copy := copyOfLedger(t, f); copy.Generation != 1 {
			t.Fatalf("the refused commit moved the copy to generation %d", copy.Generation)
		}
		if binds, _ := commitKinds(t, f); binds != bindsBefore {
			t.Fatalf("the refused commit landed a bind record (%d before, %d after)", bindsBefore, binds)
		}
		if commits, _ := commitRecords(t, f); len(commits) != 0 {
			t.Fatalf("the refused commit landed %d switch_commit records", len(commits))
		}
		ledger, err := f.workspace.ReadLedger(ctx)
		requireOK(t, err)
		var pending []string
		for _, holder := range ledger.Pending {
			pending = append(pending, holder.Kind)
		}
		if !slices.Contains(pending, "restore_prepared") || !slices.Contains(pending, "switch_request") {
			t.Fatalf("the refused commit released the plan: pending %v", pending)
		}
	}

	t.Run("a zero-write preparation hidden behind an empty Apply is not adopted", func(t *testing.T) {
		f := newSwitchFixture(t)
		plan, outcome, apply := appliedSwitch(t, f, "op:hide", switchRouteHead, f.base, "ui")
		if !outcome.Prepared || len(outcome.Writes) != 0 {
			t.Fatalf("fixture: prepared=%t writes=%d, want a zero-write preparation", outcome.Prepared, len(outcome.Writes))
		}
		requireRefused(t, f, plan, apply.Consent)
		// The proper commit settles once, and a retry does not settle again.
		result, err := f.seat.CommitSwitch(ctx, commitRequest(f, plan, outcome, apply))
		requireOK(t, err)
		if result.Adopted || result.Generation != 2 || result.Commit.Step != "switch_commit" {
			t.Fatalf("the commit returned %+v, want one switch_commit frame at generation 2", result)
		}
		if again, err := f.seat.CommitSwitch(ctx, commitRequest(f, plan, outcome, apply)); err != nil || again.Generation != 2 {
			t.Fatalf("the retry returned %+v, %v", again, err)
		}
		commits, binds := commitRecords(t, f)
		if len(commits) != 1 || binds != 1 {
			t.Fatalf("the switch landed %d switch_commit records and %d bind records, want 1 and the one of the fixture", len(commits), binds)
		}
	})

	t.Run("a one-write return below a competitor, hidden behind an empty Apply, is not adopted", func(t *testing.T) {
		f := newSwitchFixture(t)
		// The managed tree changed, so the held save commits a node, and a
		// competitor advanced the line: the return goes to the copy's own
		// node, which is now below the head.
		writeFile(t, f.root, "a.txt", "three")
		conflict, target := f.recordHeadConflict(t, "returnOriginal", f.owner)
		request := f.requestTo("op:return", target)
		request.Selection.Route = switchRouteHistory
		request.ConflictRef = &conflict
		plan, err := f.seat.PlanSwitch(ctx, request)
		requireOK(t, err)
		apply := f.applyRequest(plan)
		outcome, err := f.seat.ApplySwitch(ctx, apply)
		requireOK(t, err)
		if !outcome.Prepared || len(outcome.Writes) != 1 {
			t.Fatalf("fixture: prepared=%t writes=%d, want a preparation with one write", outcome.Prepared, len(outcome.Writes))
		}
		if got := f.siteContent(t, "a.txt"); got != "two" {
			t.Fatalf("fixture: the site holds %q, want the restored content", got)
		}
		requireRefused(t, f, plan, apply.Consent)
		ledger, err := f.workspace.ReadLedger(ctx)
		requireOK(t, err)
		if len(ledger.Conflicts) != 1 {
			t.Fatalf("the refused commit closed the conflict: %v", ledger.Conflicts)
		}
		// The proper commit settles once and finishes the decision.
		result, err := f.seat.CommitSwitch(ctx, commitRequest(f, plan, outcome, apply))
		requireOK(t, err)
		if result.Adopted || result.Generation != 2 || result.Node != f.node {
			t.Fatalf("the commit returned %+v, want one frame at generation 2 on %v", result, f.node)
		}
		ledger, err = f.workspace.ReadLedger(ctx)
		requireOK(t, err)
		if len(ledger.Conflicts) != 0 {
			t.Fatalf("the conflict is still open after the commit: %v", ledger.Conflicts)
		}
		requireSwitchHoldersReleased(t, ledger)
	})
}

// commitKinds counts the bind records and the switch_commit records of the
// fixture's log.
func commitKinds(t *testing.T, f *switchFixture) (int, int) {
	t.Helper()
	commits, binds := commitRecords(t, f)
	return binds, len(commits)
}

// TestGuardRequiresTheExactTuple checks that the direct request a model
// switch binds is exactly the tuple its consent's grant and call name, with
// no exception for a consent that names none: a consent with empty tuples
// is refused whatever the guard says, and a populated consent refuses a
// guard of another round or attempt.
//
// Gate input: Gate41/round#01 (apply grant 5/3, model consent with an empty
// grant request and an empty call request, guard 3/1 for the same run and
// thread, accepted at G2) and Gate41/round (populated 5/3 against 3/1).
func TestGuardRequiresTheExactTuple(t *testing.T) {
	ctx := t.Context()
	applied := func(t *testing.T, f *switchFixture, granted RequestAttempt) (SwitchPlan, SwitchApplyOutcome, SwitchApplyRequest) {
		t.Helper()
		request := f.requestTo("op:switch", f.target)
		request.Selection.Route = switchRouteHistory
		plan, err := f.seat.PlanSwitch(ctx, request)
		requireOK(t, err)
		apply := f.applyRequest(plan)
		apply.Grant.Request = RequestAttempt{HostRunNo: 1, Thread: plan.Thread, Round: 5, Attempt: 3}
		apply.Consent.Principal = "model"
		grant := apply.Grant
		grant.Request = granted
		apply.Consent.ModelGrant = &grant
		apply.Consent.Call = &ToolCall{CallID: "call-1", RegistrationID: "switch", ToolName: "switch", Request: granted}
		outcome, err := f.seat.ApplySwitch(ctx, apply)
		requireOK(t, err)
		return plan, outcome, apply
	}
	t.Run("a consent with empty tuples is refused before any write", func(t *testing.T) {
		f := newSwitchFixture(t)
		// The apply refuses a model consent whose grant and call name no
		// request against the write grant; nothing is prepared, so no
		// guard reaches the commit. The commit's own refusal covers a
		// preparation the log already holds (the fold reads the same
		// tuples from the preparation's consent).
		request := f.requestTo("op:switch", f.target)
		request.Selection.Route = switchRouteHistory
		plan, err := f.seat.PlanSwitch(ctx, request)
		requireOK(t, err)
		apply := f.applyRequest(plan)
		apply.Grant.Request = RequestAttempt{HostRunNo: 1, Thread: plan.Thread, Round: 5, Attempt: 3}
		apply.Consent.Principal = "model"
		grant := apply.Grant
		grant.Request = RequestAttempt{}
		apply.Consent.ModelGrant = &grant
		apply.Consent.Call = &ToolCall{CallID: "call-1", RegistrationID: "switch", ToolName: "switch"}
		if _, err := f.seat.ApplySwitch(ctx, apply); !errors.Is(err, ErrApprovalStale) {
			t.Fatalf("the apply of a model consent without a direct request returned %v, want ErrApprovalStale", err)
		}
		requireNoCommit(t, f)
		if got := f.siteContent(t, "a.txt"); got != "two" {
			t.Fatalf("the refused apply changed the site to %q", got)
		}
	})
	t.Run("a populated consent refuses a guard of another round or attempt", func(t *testing.T) {
		f := newSwitchFixture(t)
		plan, outcome, apply := applied(t, f, RequestAttempt{HostRunNo: 1, Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Round: 5, Attempt: 3})
		request := commitRequest(f, plan, outcome, apply)
		request.Guard = &RequestAttempt{HostRunNo: 1, Thread: plan.Thread, Round: 3, Attempt: 1}
		if _, err := f.seat.CommitSwitch(ctx, request); !errors.Is(err, ErrInvalid) {
			t.Fatalf("the commit of a stale guard returned %v, want ErrInvalid", err)
		}
		requireNoCommit(t, f)
		request.Guard = &RequestAttempt{HostRunNo: 1, Thread: plan.Thread, Round: 5, Attempt: 3}
		if _, err := f.seat.CommitSwitch(ctx, request); err != nil {
			t.Fatalf("the commit of the granted guard returned %v", err)
		}
	})
}

// The tests below are the two inputs of the layer-2 round-3 gate (report
// layer2-gate-review-st_01a276fe-round3.md) and their next-level variants,
// written as named tests: each gate input was red on df62df0 and is green
// after the fourth fix round.

// rollbackTuple is the direct request a rollback's grants and guard name in
// the tests of the rollback lane.
var rollbackTuple = RequestAttempt{HostRunNo: 1, Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Round: 5, Attempt: 3}

// modelRollback runs one model rollback of a.txt under an approval whose
// write grant names writeRequest under writeGrantID (the fixture's grant
// otherwise), whose consent's grant is consentGrant and whose call and
// guard name callRequest and guard.
func modelRollback(t *testing.T, f *rollbackFixture, writeGrantID string, writeRequest RequestAttempt,
	consentGrant Grant, callRequest, guard RequestAttempt) (RollbackResult, error) {
	t.Helper()
	req := f.request("op:rb", f.donor, "a.txt")
	req.FrontEnd = "model"
	return f.seat.RollbackFile(t.Context(), req, func(plan SwitchPlan) (RollbackApproval, error) {
		approval, err := f.approve(plan)
		if err != nil {
			return approval, err
		}
		approval.Grant.Request = writeRequest
		if writeGrantID != "" {
			approval.Grant.GrantID = writeGrantID
		}
		consentGrant := consentGrant
		consentGrant.RegistrationID = approval.Grant.RegistrationID
		approval.Consent.Principal = "model"
		approval.Consent.ModelGrant = &consentGrant
		approval.Consent.Call = &ToolCall{CallID: "call-1", RegistrationID: "rollback", ToolName: "rollback", Request: callRequest}
		approval.Guard = &guard
		return approval, nil
	})
}

// TestRollbackGuardNeverOverridesTheWriteGrant checks that the rollback
// lane never lets its guard override the grant the writer consumes: the
// direct request is proved by the write grant, the consent's grant and
// call and the guard naming the same tuple, and the consent's grant is
// the consumed grant.
//
// Gate input: delta41/rollback_empty (write grant 5/3, consent with an
// empty grant request and an empty call request, guard 3/1, committed at
// G2). Variants: the same request under another grant ID; a write grant
// that names no request (rollback_guardOnly); the exact tuple.
func TestRollbackGuardNeverOverridesTheWriteGrant(t *testing.T) {
	granted := Grant{GrantID: "grant-1", RegistrationID: "reg-1", PlanOrScopeDigest: "digest-1", Request: rollbackTuple}
	refused := func(t *testing.T, f *rollbackFixture, err error) {
		t.Helper()
		if !errors.Is(err, ErrInvalid) && !errors.Is(err, ErrApprovalRequired) {
			t.Fatalf("the rollback returned %v, want ErrInvalid or ErrApprovalRequired", err)
		}
		if copy := copyOfLedger(t, f.switchFixture); copy.Generation != 1 {
			t.Fatalf("the refused rollback moved the copy to generation %d", copy.Generation)
		}
		requireNoCommit(t, f.switchFixture)
		if got := f.siteContent(t, "a.txt"); got != "three" {
			t.Fatalf("the refused rollback changed the site to %q", got)
		}
	}
	staleGuard := RequestAttempt{HostRunNo: 1, Thread: rollbackTuple.Thread, Round: 3, Attempt: 1}
	t.Run("a guard never overrides the write grant", func(t *testing.T) {
		f := newRollbackFixture(t)
		empty := granted
		empty.Request = RequestAttempt{}
		_, err := modelRollback(t, f, "", rollbackTuple, empty, RequestAttempt{}, staleGuard)
		refused(t, f, err)
	})
	t.Run("the consent's grant is the consumed grant", func(t *testing.T) {
		f := newRollbackFixture(t)
		other := granted
		other.GrantID = "grant-9"
		_, err := modelRollback(t, f, "", rollbackTuple, other, rollbackTuple, rollbackTuple)
		refused(t, f, err)
	})
	t.Run("a write grant that names no request proves no direct request", func(t *testing.T) {
		f := newRollbackFixture(t)
		none := granted
		none.Request = RequestAttempt{}
		_, err := modelRollback(t, f, "", RequestAttempt{}, none, RequestAttempt{}, staleGuard)
		refused(t, f, err)
	})
	t.Run("the exact tuple commits", func(t *testing.T) {
		f := newRollbackFixture(t)
		result, err := modelRollback(t, f, "", rollbackTuple, granted, rollbackTuple, rollbackTuple)
		requireOK(t, err)
		if result.Generation != 2 {
			t.Fatalf("the rollback returned %+v", result)
		}
		commits, _ := commitRecords(t, f.switchFixture)
		if ask := commits["op:rb:commit"]; ask.Bind.GuardQ == nil || *ask.Bind.GuardQ != rollbackTuple {
			t.Fatalf("the frame binds %+v, want %v", ask.Bind.GuardQ, rollbackTuple)
		}
	})
}

// TestApplyBindsTheConsentToTheWriteGrant checks that a model switch is
// applied only when its consent's grant and call name the direct request
// the write grant names, under the same grant ID: a consent that agrees
// with itself but not with the grant the writer consumes is stale.
//
// Gate input: delta41/selfConsistentStale (write grant 5/3, consent grant
// and call 3/1, guard 3/1, committed at G2). Variants: the same request
// under another grant ID; a model consent and grant that name no request;
// the exact tuple.
func TestApplyBindsTheConsentToTheWriteGrant(t *testing.T) {
	ctx := t.Context()
	stale := RequestAttempt{HostRunNo: 1, Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Round: 3, Attempt: 1}
	exact := rollbackTuple
	apply := func(t *testing.T, f *switchFixture, writeRequest RequestAttempt, consentGrant Grant, callRequest RequestAttempt) (SwitchPlan, SwitchApplyOutcome, SwitchApplyRequest, error) {
		t.Helper()
		request := f.requestTo("op:switch", f.target)
		request.Selection.Route = switchRouteHistory
		plan, err := f.seat.PlanSwitch(ctx, request)
		requireOK(t, err)
		req := f.applyRequest(plan)
		req.Grant.Request = writeRequest
		req.Consent.Principal = "model"
		req.Consent.ModelGrant = &consentGrant
		req.Consent.Call = &ToolCall{CallID: "call-1", RegistrationID: "switch", ToolName: "switch", Request: callRequest}
		outcome, err := f.seat.ApplySwitch(ctx, req)
		return plan, outcome, req, err
	}
	t.Run("a self-consistent stale consent is refused against the actual grant", func(t *testing.T) {
		f := newSwitchFixture(t)
		consent := f.applyRequest(SwitchPlan{}).Grant
		consent.Request = stale
		plan, outcome, req, err := apply(t, f, exact, consent, stale)
		if !errors.Is(err, ErrApprovalStale) {
			if err == nil {
				// The apply admitted it: the commit must still refuse.
				_, err = f.seat.CommitSwitch(ctx, SwitchCommitRequest{Seat: f.seat, Plan: plan, Apply: outcome, Consent: req.Consent, Writes: outcome.Writes, Guard: &stale})
			}
			t.Fatalf("the apply of a stale consent returned %v, want ErrApprovalStale", err)
		}
		requireNoCommit(t, f)
		if got := f.siteContent(t, "a.txt"); got != "two" {
			t.Fatalf("the refused apply changed the site to %q", got)
		}
	})
	t.Run("the consent's grant is the consumed grant", func(t *testing.T) {
		f := newSwitchFixture(t)
		consent := f.applyRequest(SwitchPlan{}).Grant
		consent.Request = exact
		consent.GrantID = "grant-9"
		_, _, _, err := apply(t, f, exact, consent, exact)
		if !errors.Is(err, ErrApprovalStale) {
			t.Fatalf("the apply under another grant ID returned %v, want ErrApprovalStale", err)
		}
		requireNoCommit(t, f)
	})
	t.Run("a model switch whose grant names no request is refused", func(t *testing.T) {
		f := newSwitchFixture(t)
		consent := f.applyRequest(SwitchPlan{}).Grant
		consent.Request = RequestAttempt{}
		_, _, _, err := apply(t, f, RequestAttempt{}, consent, RequestAttempt{})
		if !errors.Is(err, ErrApprovalStale) && !errors.Is(err, ErrApprovalRequired) {
			t.Fatalf("the apply without a direct request returned %v, want a refusal", err)
		}
		requireNoCommit(t, f)
	})
	t.Run("the exact tuple applies and commits", func(t *testing.T) {
		f := newSwitchFixture(t)
		consent := f.applyRequest(SwitchPlan{}).Grant
		consent.Request = exact
		plan, outcome, req, err := apply(t, f, exact, consent, exact)
		requireOK(t, err)
		result, err := f.seat.CommitSwitch(ctx, SwitchCommitRequest{Seat: f.seat, Plan: plan, Apply: outcome, Consent: req.Consent, Writes: outcome.Writes, Guard: &exact})
		requireOK(t, err)
		if result.Generation != 2 || result.Notice != nil {
			t.Fatalf("the commit returned %+v", result)
		}
	})
}

// TestCommitBindsTheWritesToTheConsentsGrant checks the durable side: the
// writes the commit proves were consumed under the consent's grant, as the
// write intents record it. A frame over writes made under another grant
// is refused by the fold, and the service refuses the commit.
//
// Variant constructed for round 3: a self-consistent consent and guard
// whose writes were consumed under a grant of another ID.
func TestCommitBindsTheWritesToTheConsentsGrant(t *testing.T) {
	ctx := t.Context()
	tuple := rollbackTuple
	// chain builds the records of a model switch whose one write was
	// consumed under the grant named by intentGrant, and returns the
	// commit frame over it.
	chain := func(t *testing.T, intentGrant string) (*operationFixture, *SwitchCommitAsk, *SwitchCommitOut) {
		t.Helper()
		f := newOperationFixture(t)
		f.switchRequest(t, "op:switch", f.first.ID)
		window := ScanWindow{Attempt: 1, StartUTCns: 10, EndUTCns: 11, ElapsedNS: 1}
		rows := []PlanRow{{
			Path: "a.txt", AllowedActions: []string{"replace"},
			ExpectedF:   FileState{Type: fileTypeRegular, Blob: blobPtr(contentHash([]byte("two")).String()), Size: 3, Mode: 0o644},
			DesiredF:    &FileState{Type: fileTypeRegular, Blob: blobPtr(contentHash([]byte("one")).String()), Size: 3, Mode: 0o644},
			MaxNewBytes: 1024,
		}}
		appendRecord(t, f.store, "op:switch:plan", &PlanPartAsk{
			Project: operationProject, OwnerOp: "op:switch", PlanID: string(switchPlanOp("op:switch")), Index: 0,
			Rows: rows,
		}, &PlanPartOut{AtUTCns: 5, Digest: planPartDigest(rows), RowCount: 1})
		seal, err := SealPlanRows(string(switchPlanOp("op:switch")), rows)
		requireOK(t, err)
		appendRecord(t, f.store, "op:switch:source", &BoundarySavedAsk{
			Project: operationProject, Obligation: f.obligation, Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1},
			Copy: f.copyState(), SaveOp: "op:save", Route: "sourceHead",
			SourceV:      VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
			ExpectedHead: f.second.ID, ScanWindows: []ScanWindow{window}, Window: window,
			Image:      &NodeImage{Kind: "existing", NodeID: f.second.ID, Tree: f.treeSecond},
			RequestRef: refPtr(holderRef(t, f.store, "op:switch", "switch_request")),
		}, &BoundarySavedOut{AtUTCns: 6, Node: f.second.ID, Line: f.second.Line})
		target := VersionRef{LineID: f.second.Line, NodeID: f.first.ID}
		consent := Consent{
			Principal: "model", DecisionID: "decision-1", ActorT: f.thread(),
			SourceR: Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"},
			SourceC: f.copyState(), SourceV: VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
			SourceTree: f.treeSecond, TargetV: target,
			SelectionDigest: "digest-1", ScopeHash: "scope-1", SealDigest: seal.Digest, ExpiresUTCns: 1000,
			ModelGrant: &Grant{GrantID: "grant-consent", RegistrationID: "reg-1", Request: tuple},
			Call:       &ToolCall{CallID: "call-1", RegistrationID: "switch", ToolName: "switch", DispatchOrdinal: 1, Request: tuple},
		}
		appendRecord(t, f.store, string(switchPrepareOp("op:switch")), &RestorePreparedAsk{
			Project:   operationProject,
			SourceRef: holderRef(t, f.store, "op:switch:source", "boundary_saved"),
			SourceC:   f.copyState(), OldG: 1, NewG: 2, P: f.second.ID, TargetV: target,
			Selection:   Selection{Action: "whole", TargetV: target, Route: switchRouteHistory},
			SourceScope: Scope{RuleVersion: 1}, TargetScope: Scope{RuleVersion: 1},
			Seal: seal, SiteBeforeTree: f.treeSecond, Consent: consent, ReservationIDs: []string{"res-2"},
		}, &RestorePreparedOut{AtUTCns: 7, PrivateNode: f.second.ID, SpareLine: 902, NewLine: 903})
		// The write of the one changing row, consumed under intentGrant.
		prepare := switchPrepareOp("op:switch")
		oldF, newF := rows[0].ExpectedF, *rows[0].DesiredF
		appendRecord(t, f.store, writeOpID(prepare, writePurposeIntent, 1), &WriteIntentAsk{
			Project: operationProject, OwnerOp: prepare, Copy: f.copyState(), Ordinal: 1, Path: "a.txt", Action: "replace",
			GrantID: intentGrant, ExpectedOld: oldF, CandidateNew: newF,
		}, &WriteIntentOut{AtUTCns: 8})
		appendRecord(t, f.store, writeOpID(prepare, writePurposeReceipt, 1), &ActualWriteAsk{
			Project: operationProject, OwnerOp: prepare, Copy: f.copyState(), Ordinal: 1, Path: "a.txt", Action: "replace",
			OldF: oldF, NewF: &newF, CheckOld: "matched", MutationResult: "ok", ReadbackResult: "verified", DirSyncResult: "ok",
			Status: "verified",
		}, &ActualWriteOut{AtUTCns: 9})
		registration := Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"}
		shown := VersionRef{LineID: f.second.Line, NodeID: f.second.ID}
		oldGeneration, saveOp := uint64(1), OperationID("op:save")
		proved := []WriteReceipt{receiptFromAsk(&ActualWriteAsk{OwnerOp: prepare, Ordinal: 1, Path: "a.txt", Action: "replace", Status: "verified", NewF: &newF})}
		ask := &SwitchCommitAsk{
			Project:     operationProject,
			PreparedRef: holderRef(t, f.store, string(switchPrepareOp("op:switch")), "restore_prepared"),
			EndCheck: EndCheck{
				Direction: "forward", ScopeHash: "scope-1", Seal: seal, ObservationTree: f.treeFirst,
				ReceiptSetDigest: switchReceiptSetDigest(proved), ControlSetDigest: "controls-1", Window: window,
				RootRegistrationID: "reg-1",
			},
			ResultNode: f.first.ID,
			VisibleI:   NodeImage{Kind: "existing", NodeID: f.first.ID, Tree: f.treeFirst, Role: "restoreResult"},
			LineEffect: LineEffect{Kind: switchLineUnchanged},
			Bind: BindPlus{
				Reason: "switch", CopyID: f.copyID, OldR: &registration, NewR: registration,
				OldGeneration: &oldGeneration, NewGeneration: 2, OldV: &shown, NewV: target,
				Thread:         f.thread(),
				ExpectedBefore: &Expectation{CopyID: f.copyID, ExpectedLine: f.second.Line, ExpectedGeneration: 1, AnchorNode: f.second.ID},
				ExpectedAfter:  Expectation{CopyID: f.copyID, ExpectedLine: f.second.Line, ExpectedGeneration: 2, AnchorNode: f.first.ID},
				DecisionID:     "decision-1", OldAttachment: "lineHead", NewAttachment: "history", GuardQ: &tuple,
				DutyEffect: &DutyEffect{Obligation: f.obligation,
					OldC: CopyState{CopyID: f.copyID, RegistrationID: "reg-1", Generation: 1},
					NewC: CopyState{CopyID: f.copyID, RegistrationID: "reg-1", Generation: 2}, OldSaveOp: &saveOp},
			},
		}
		return f, ask, &SwitchCommitOut{AtUTCns: 22, Generation: 2, Node: f.first.ID, Line: f.second.Line}
	}
	t.Run("writes consumed under another grant than the consent's are refused", func(t *testing.T) {
		f, ask, out := chain(t, "grant-writer")
		if _, _, err := f.store.AppendOperation(ctx, "op:switch:commit", ask, out); !errors.Is(err, ErrCorruptLog) {
			t.Fatalf("the frame over writes of another grant was accepted: %v", err)
		}
	})
	t.Run("writes consumed under the consent's grant fold", func(t *testing.T) {
		f, ask, out := chain(t, "grant-consent")
		if _, _, err := f.store.AppendOperation(ctx, "op:switch:commit", ask, out); err != nil {
			t.Fatalf("the frame over writes of the consent's grant was refused: %v", err)
		}
	})
}

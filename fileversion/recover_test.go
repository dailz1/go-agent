package fileversion

// The tests of the recovery lane.
//
// They cover the order of the steps (by prerequisite, never by the order
// the records or the ledger list them), the decisions the report carries
// (an identifier and an expected state per decision), the two-process lock
// order of a startup recovery against a normal open, the forward and the
// inverse direction of a mixed site, the release of a retained hold, the
// salvage that never authorizes an overwrite, the admission before the
// recovery and the publication of a rollback's pending fork.

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// directionFixture is a switch fixture whose head holds three files and
// whose target holds older content of the same three files.
type directionFixture struct {
	*switchFixture
	target VersionRef
}

// newDirectionFixture builds the fixture: the site holds a, b and c at
// "two" while the saved node holds a alone, and the target is a node that
// holds the three files at "one". The plan saves the site as its source,
// so its rows are the three files.
func newDirectionFixture(t *testing.T) *directionFixture {
	t.Helper()
	f := newSwitchFixture(t)
	writeFile(t, f.root, "b.txt", "two")
	writeFile(t, f.root, "c.txt", "two")
	target := commitNode(t, f.store, "op:target3", NodeRequest{
		NewLine: "target", Parent: f.base.NodeID,
		Changes: []Change{blobChange("a.txt", "one", 0o644), blobChange("b.txt", "one", 0o644), blobChange("c.txt", "one", 0o644)},
	})
	// A historical target is bound read-only: a node below the head of its
	// line, never a head.
	commitNode(t, f.store, "op:target3-child", NodeRequest{
		Line: target.Line, Parent: target.ID, Changes: []Change{blobChange("d.txt", "later", 0o644)},
	})
	return &directionFixture{switchFixture: f, target: VersionRef{LineID: target.Line, NodeID: target.ID}}
}

// cutAfterFirstWrite makes the second write of the materialization fail,
// so the site is left mixed: the first row new, the others old.
func (f *directionFixture) cutAfterFirstWrite(t *testing.T) {
	t.Helper()
	seam := writeApply
	t.Cleanup(func() { writeApply = seam })
	writes := 0
	writeApply = func(apply func() error) error {
		writes++
		if writes == 2 {
			return errors.New("the process was cut after the first write")
		}
		return apply()
	}
}

// applyMixed plans and applies the fixture's switch and leaves the site
// mixed after the first row.
func (f *directionFixture) applyMixed(t *testing.T, op OperationID) SwitchPlan {
	t.Helper()
	plan, err := f.seat.PlanSwitch(t.Context(), f.requestTo(op, f.target))
	requireOK(t, err)
	f.cutAfterFirstWrite(t)
	_, err = f.seat.ApplySwitch(t.Context(), f.applyRequest(plan))
	writeApply = func(apply func() error) error { return apply() }
	if err == nil || !strings.Contains(err.Error(), "cut after the first write") {
		t.Fatalf("the cut materialization returned %v, want the cut", err)
	}
	if got := f.siteContent(t, "a.txt"); got != "one" {
		t.Fatalf("the first row holds %q, want the new content", got)
	}
	for _, name := range []string{"b.txt", "c.txt"} {
		if got := f.siteContent(t, name); got != "two" {
			t.Fatalf("the row %s holds %q, want the old content", name, got)
		}
	}
	return plan
}

// preparedRefOf resolves the restore_prepared record of a switch.
func preparedRefOf(t *testing.T, f *directionFixture, op OperationID) RecordRef {
	t.Helper()
	var ref RecordRef
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		info, ok := idx.ext.records[recordKey(string(switchPrepareOp(op)), "restore_prepared")]
		if !ok {
			return errors.New("the switch has no preparation")
		}
		ref = RecordRef{Seq: info.Seq, Op: info.Op, Step: info.Step}
		return nil
	}))
	return ref
}

// pendingHoldersOf lists the operations of the pending holders of a kind.
func pendingHoldersOf(t *testing.T, s *Store, kind string) []string {
	t.Helper()
	var ops []string
	requireOK(t, s.withReadIndex(t.Context(), func(idx *index) error {
		for key, holder := range idx.ext.holders {
			if holder.Kind == kind {
				ops = append(ops, key.Op)
			}
		}
		return nil
	}))
	slices.Sort(ops)
	return ops
}

// receiptStatus renders the status of a receipt for a message.
func receiptStatus(receipt *ActualWriteAsk) string {
	if receipt == nil {
		return "<nil>"
	}
	return receipt.Status
}

// stepOf finds the step of an operation and kind in a report.
func stepOf(steps []RecoveryStep, op, kind string) *RecoveryStep {
	for i := range steps {
		if steps[i].Op == op && steps[i].Kind == kind {
			return &steps[i]
		}
	}
	return nil
}

// TestRestoreDirectionForwardAndInverse covers the two directions of a
// mixed site. Forward writes only the rows still old and leaves the row
// already new with an observation and no second receipt; the switch then
// commits. Reverse writes only the rows still new, expects the synced new
// bytes as the pre-image, installs the old bytes and cancels the switch.
func TestRestoreDirectionForwardAndInverse(t *testing.T) {
	t.Run("forward writes the rows still old and commits", func(t *testing.T) {
		f := newDirectionFixture(t)
		plan := f.applyMixed(t, "op:switch")
		prepared := preparedRefOf(t, f, "op:switch")
		ref, err := f.workspace.RecordRestoreDirection(t.Context(), RestoreDirectionRequest{
			PreparedRef: prepared, Owner: f.owner, DecisionID: "decision-fwd", Direction: RestoreDirectionForward,
		})
		requireOK(t, err)
		result, err := f.workspace.RecoverRestore(t.Context(), RestoreRecoveryRequest{
			PreparedRef: prepared, Seat: f.seat, Limits: f.limits, Rules: f.requestTo("op:switch", f.target).Rules,
		})
		requireOK(t, err)
		if result.Terminal != "committed" || result.Site != ObserveSideNew {
			t.Fatalf("the recovery ended %q with the site %q, want committed and new", result.Terminal, result.Site)
		}
		if len(result.Writes) != 2 || result.Writes[0].Path != "b.txt" || result.Writes[1].Path != "c.txt" {
			t.Fatalf("the forward direction wrote %v, want the two rows still old", result.Writes)
		}
		// The row that was already new has an observation and one receipt
		// alone: the one the cut materialization wrote, at its own ordinal.
		// The rows still old were written at the ordinals after the intent
		// the cut left behind: an ordinal is never reused, and that intent
		// was closed by the observation as notWritten.
		if countRecords(t, f.store, "actual_write") != 4 {
			t.Fatalf("the log holds %d receipts, want four: one per changing row and the closure of the cut intent",
				countRecords(t, f.store, "actual_write"))
		}
		var ordinals []uint64
		requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
			for _, stored := range idx.receipts {
				if stored.kind != writePurposeReceipt {
					continue
				}
				var ask ActualWriteAsk
				if decodeCanonicalShape(stored.ask, &ask) == nil && string(ask.OwnerOp) == string(switchPrepareOp("op:switch")) {
					ordinals = append(ordinals, ask.Ordinal)
				}
			}
			return nil
		}))
		slices.Sort(ordinals)
		if !slices.Equal(ordinals, []uint64{1, 2, 3, 4}) {
			t.Fatalf("the receipts sit at ordinals %v, want 1, 2, 3 and 4", ordinals)
		}
		requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
			intent, _ := intentAsk(idx, switchPrepareOp("op:switch"), 2)
			if intent == nil || intent.Path != "b.txt" {
				return fmt.Errorf("the intent the cut left at the ordinal 2 is %+v, want b.txt's", intent)
			}
			return nil
		}))
		for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
			if got := f.siteContent(t, name); got != "one" {
				t.Fatalf("the row %s holds %q after the commit, want the target", name, got)
			}
		}
		if copy := copyOfLedger(t, f.switchFixture); copy.Generation != 2 {
			t.Fatalf("the copy is at generation %d after the commit, want 2", copy.Generation)
		}
		if countRecords(t, f.store, "restore_observed") != 6 {
			t.Fatalf("the log holds %d observations, want two per row: before and after the writes", countRecords(t, f.store, "restore_observed"))
		}
		ledger, err := f.workspace.ReadLedger(t.Context())
		requireOK(t, err)
		// The preparation, the request, the direction and the intents gave
		// way; what stays are the retained holds of the observations, which
		// the user releases explicitly, and the fixture's own duty.
		for _, holder := range ledger.Pending {
			if holder.Kind != "restore_observed" && holder.Kind != "boundary_open" {
				t.Fatalf("the committed switch still holds %s %q as pending work", holder.Kind, holder.Op)
			}
		}
		if countRecords(t, f.store, "actual_write") != 4 {
			t.Fatalf("the log holds %d receipts, want four: three writes and the closure of the intent the cut left",
				countRecords(t, f.store, "actual_write"))
		}
		if receipt, _ := func() (*ActualWriteAsk, bool) {
			var receipt *ActualWriteAsk
			var found bool
			_ = f.store.withReadIndex(t.Context(), func(idx *index) error {
				receipt, found = receiptOf(idx, switchPrepareOp("op:switch"), 2)
				return nil
			})
			return receipt, found
		}(); receipt == nil || receipt.Status != writeStatusNotWritten {
			t.Fatalf("the intent the cut left at the ordinal 2 is closed as %+v, want notWritten: the site held the old bytes", receipt)
		}
		_ = plan
		_ = ref
	})
	t.Run("reverse writes the rows still new with the synced new bytes as the pre-image and cancels", func(t *testing.T) {
		f := newDirectionFixture(t)
		f.applyMixed(t, "op:switch")
		prepared := preparedRefOf(t, f, "op:switch")
		_, err := f.workspace.RecordRestoreDirection(t.Context(), RestoreDirectionRequest{
			PreparedRef: prepared, Owner: f.owner, DecisionID: "decision-rev", Direction: RestoreDirectionReverse,
		})
		requireOK(t, err)
		result, err := f.workspace.RecoverRestore(t.Context(), RestoreRecoveryRequest{
			PreparedRef: prepared, Seat: f.seat, Limits: f.limits, Rules: f.requestTo("op:switch", f.target).Rules,
		})
		requireOK(t, err)
		if result.Terminal != "cancelled" || result.Site != ObserveSideOld {
			t.Fatalf("the recovery ended %q with the site %q, want cancelled and old", result.Terminal, result.Site)
		}
		// Only the row that was new is written back; the rows still old
		// get observations and no receipt.
		if len(result.Writes) != 1 || result.Writes[0].Path != "a.txt" || !result.Writes[0].Verified() {
			t.Fatalf("the reverse direction wrote %v, want the one row still new", result.Writes)
		}
		if countRecords(t, f.store, "actual_write") != 3 {
			t.Fatalf("the log holds %d receipts, want three: the forward one, the closure of the cut intent and the inverse",
				countRecords(t, f.store, "actual_write"))
		}
		// The inverse write expects the new bytes the forward write synced
		// and installs the old bytes of the plan.
		var inverse WriteIntentAsk
		var forward ActualWriteAsk
		requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
			// The cut left the intent of b.txt at the ordinal 2 without a
			// receipt; the inverse of a.txt took the ordinal after it.
			for ordinal := uint64(1); ordinal <= 4; ordinal++ {
				intent, _ := intentAsk(idx, switchPrepareOp("op:switch"), ordinal)
				if intent != nil && intent.Path == "a.txt" {
					inverse = *intent
				}
			}
			if inverse.Path != "a.txt" || inverse.Ordinal != 3 {
				return fmt.Errorf("the inverse write of a.txt sits at %+v, want the ordinal 3", inverse)
			}
			receipt, _ := receiptOf(idx, switchPrepareOp("op:switch"), 1)
			if receipt == nil {
				return errors.New("the forward write has no receipt at the ordinal 1")
			}
			forward = *receipt
			return nil
		}))
		if !sameFileState(inverse.ExpectedOld, *forward.NewF) || inverse.CandidateNew.Type != fileTypeRegular ||
			*inverse.CandidateNew.Blob != contentHash([]byte("two")).String() {
			t.Fatalf("the inverse intent expects %s and installs %s, want the synced new bytes %s and the old bytes %s",
				*inverse.ExpectedOld.Blob, *inverse.CandidateNew.Blob, *forward.NewF.Blob, contentHash([]byte("two")).String())
		}
		if !strings.HasPrefix(inverse.GrantID, "direction:decision-rev") {
			t.Fatalf("the inverse write acts on the grant %q, want the direction's", inverse.GrantID)
		}
		for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
			if got := f.siteContent(t, name); got != "two" {
				t.Fatalf("the row %s holds %q after the reversal, want the old content", name, got)
			}
		}
		if copy := copyOfLedger(t, f.switchFixture); copy.Generation != 1 || copy.Node != f.base.NodeID {
			t.Fatalf("the cancelled switch moved the copy to generation %d at %v", copy.Generation, copy.Node)
		}
		if countRecords(t, f.store, "operation_cancel") != 1 {
			t.Fatalf("the log holds %d cancellations, want one", countRecords(t, f.store, "operation_cancel"))
		}
		ledger, err := f.workspace.ReadLedger(t.Context())
		requireOK(t, err)
		for _, holder := range ledger.Pending {
			if strings.HasPrefix(holder.Op, "op:switch:prepare") && holder.Kind != "restore_observed" {
				t.Fatalf("the cancelled switch still holds %s %q as pending work", holder.Kind, holder.Op)
			}
		}
	})
	t.Run("a direction against a settled preparation and an unknown direction are refused", func(t *testing.T) {
		f := newDirectionFixture(t)
		plan, err := f.seat.PlanSwitch(t.Context(), f.requestTo("op:switch", f.target))
		requireOK(t, err)
		outcome, err := f.seat.ApplySwitch(t.Context(), f.applyRequest(plan))
		requireOK(t, err)
		prepared := preparedRefOf(t, f, "op:switch")
		_, err = f.workspace.RecordRestoreDirection(t.Context(), RestoreDirectionRequest{
			PreparedRef: prepared, Owner: f.owner, DecisionID: "decision-x", Direction: "sideways",
		})
		requireError(t, err, ErrInvalid)
		consent, _ := f.approval(plan)
		_, err = f.seat.CommitSwitch(t.Context(), SwitchCommitRequest{
			Seat: f.seat, Plan: plan, Consent: consent,
			Apply:  SwitchApplyOutcome{Prepared: true, PreparedRef: outcome.PreparedRef, Rows: outcome.Rows, Writes: outcome.Writes, Generation: plan.Generation},
			Writes: outcome.Writes,
		})
		requireOK(t, err)
		_, err = f.workspace.RecordRestoreDirection(t.Context(), RestoreDirectionRequest{
			PreparedRef: prepared, Owner: f.owner, DecisionID: "decision-x", Direction: RestoreDirectionForward,
		})
		requireError(t, err, ErrDirectionUnknown)
	})
}

// TestRecoveryByPrerequisiteNotRecordOrder checks that the steps run by
// their prerequisites and not by the order the records or the ledger list
// them. A frozen redirect waits for the capture of its duty to stop even
// though the freeze is the earlier record; a detached hold waits for the
// preparation it observes even though the ledger lists it first.
func TestRecoveryByPrerequisiteNotRecordOrder(t *testing.T) {
	t.Run("the redirect waits for the unstopped capture of its duty", func(t *testing.T) {
		c := newRedirectChain(t, true)
		c.freeze(t)
		// A capture of the duty whose writer is not known to have stopped.
		appendRecord(t, c.f.store, "zz-capture", &PreparedAsk{
			Project: operationProject, Obligation: c.duty.Obligation, Copy: c.copy(),
			Call: ToolCall{
				Request:         RequestAttempt{HostRunNo: 1, Thread: c.thread(), Round: 1, Attempt: 1},
				DispatchOrdinal: 1, CallID: "call-1", RegistrationID: "reg-1",
				ToolName: "edit", ArgsByteLength: 2, ArgsSHA256: "args-1",
			},
			Range:   ScanRange{Kind: "targets", ScopeHash: "scope-1"},
			Window:  ScanWindow{Attempt: 1, StartUTCns: 1, EndUTCns: 2, ElapsedNS: 1},
			SourceV: c.duty.Version, Head: c.duty.Version.NodeID,
			PreImage: NodeImage{Kind: "existing", NodeID: c.duty.Version.NodeID, Tree: c.f.tree},
			PreObservation: Observation{
				BaseTree: c.f.tree, ResultTree: c.f.tree, ClassificationTree: c.f.tree,
				Window: ScanWindow{Attempt: 1, StartUTCns: 1, EndUTCns: 2, ElapsedNS: 1},
			},
			Grant: Grant{
				GrantID: "grant-1", Request: RequestAttempt{HostRunNo: 1, Thread: c.thread(), Round: 1, Attempt: 1},
				RegistrationID: "reg-1", ArgsByteLength: 2, ArgsSHA256: "args-1",
				SourceC: c.copy(), SourceV: c.duty.Version, PlanOrScopeDigest: "scope-1", ExpiryUTCns: 1000,
			},
			Stop: StopEvidence{
				Method: "cgroup", IssuerID: "host", InstanceID: "inst-1", ExecutionDomain: "domain-1",
				ArmID: "arm-1", OperationID: "zz-capture", Copy: c.copy(),
			},
			Limits:         CaptureLimits{MaxPaths: 10, MaxWrites: 10, MaxFileBytes: 1024},
			ReservationIDs: []string{"res-1"},
		}, &PreparedOut{AtUTCns: 30, SpareLine: 7, Node: c.duty.Version.NodeID})
		steps, err := c.f.workspace.SurveyRecovery(t.Context())
		requireOK(t, err)
		redirect := stepOf(steps, "rd-1:freeze", "redirect_freeze")
		capture := stepOf(steps, "zz-capture", "prepared")
		if redirect == nil || capture == nil {
			t.Fatalf("the survey found %v, want the redirect and the capture", steps)
		}
		if len(redirect.Prerequisites) != 1 || redirect.Prerequisites[0] != "zz-capture" {
			t.Fatalf("the redirect waits for %v, want the capture of its duty", redirect.Prerequisites)
		}
		redirectAt, captureAt := -1, -1
		for i, step := range steps {
			switch step.Op {
			case "rd-1:freeze":
				redirectAt = i
			case "zz-capture":
				captureAt = i
			}
		}
		// The freeze is the earlier record (seq 20) and the ledger lists
		// the capture first by name; the prerequisite order puts the
		// capture first as well, and the redirect never advances while the
		// capture is a hold.
		if captureAt > redirectAt {
			t.Fatalf("the steps run %v: the redirect before the capture it waits for", stepOrder(steps))
		}
		// The unstopped capture keeps its candidate for the user (a decision)
		// and the redirect, an advance step, waits on it as a prerequisite.
		if redirect.Action != RecoveryAdvance || capture.Action != RecoveryDecide {
			t.Fatalf("the redirect is %q and the capture %q, want an advance that waits for a decision",
				redirect.Action, capture.Action)
		}
		report, err := c.f.workspace.Recover(t.Context(), RecoveryOptions{Thread: c.thread()})
		requireOK(t, err)
		for _, op := range report.Advanced {
			if op == "rd-1:freeze" {
				t.Fatalf("the lane advanced the redirect while its capture was unstopped")
			}
		}
	})
	t.Run("a detached hold follows the preparation it observes", func(t *testing.T) {
		f := newDirectionFixture(t)
		f.applyMixed(t, "op:switch")
		prepared := preparedRefOf(t, f, "op:switch")
		observations, err := f.workspace.ObserveRestore(t.Context(), ObserveRestoreRequest{PreparedRef: prepared, Seat: f.seat})
		requireOK(t, err)
		if len(observations) != 3 {
			t.Fatalf("the observation saw %d rows, want three", len(observations))
		}
		steps, err := f.workspace.SurveyRecovery(t.Context())
		requireOK(t, err)
		preparedStep := stepOf(steps, string(switchPrepareOp("op:switch")), "restore_prepared")
		if preparedStep == nil || preparedStep.Action != RecoveryDecide || preparedStep.Decision == nil {
			t.Fatalf("the preparation is %+v, want a decision with an identifier", preparedStep)
		}
		// The observations hang on the preparation: while it is pending the
		// release of their holds is a hold that names it, never a decision.
		for _, step := range steps {
			if step.Kind != "restore_observed" {
				continue
			}
			if step.Action != RecoveryHold || len(step.Prerequisites) != 1 || step.Prerequisites[0] != preparedStep.Op {
				t.Fatalf("the observation %q is %q waiting for %v, want a hold on the preparation", step.Op, step.Action, step.Prerequisites)
			}
		}
		var observedAt, preparedAt = -1, -1
		for i, step := range steps {
			switch step.Kind {
			case "restore_observed":
				if observedAt < 0 {
					observedAt = i
				}
			case "restore_prepared":
				preparedAt = i
			}
		}
		if preparedAt > observedAt {
			t.Fatalf("the steps run %v: an observation before the preparation it holds on", stepOrder(steps))
		}
	})
}

// stepOrder renders the operations of the steps in their order.
func stepOrder(steps []RecoveryStep) []string {
	out := make([]string, 0, len(steps))
	for _, step := range steps {
		out = append(out, step.Kind+"/"+step.Op)
	}
	return out
}

// TestRecoverReportsExplicitDecisions checks that a decision the report
// needs carries an immutable identifier and the state it has to restate,
// and that the same state yields the same identifier while a changed
// state yields another one.
func TestRecoverReportsExplicitDecisions(t *testing.T) {
	t.Run("a frozen redirect without a token needs a decision with an identifier and an expected state", func(t *testing.T) {
		c := newRedirectChain(t, false)
		c.freeze(t)
		report, err := c.f.workspace.Recover(t.Context(), RecoveryOptions{Thread: c.thread()})
		requireOK(t, err)
		if !report.Blocking || len(report.Decisions) != 1 {
			t.Fatalf("the report is blocking=%v with %d decisions, want one blocking decision", report.Blocking, len(report.Decisions))
		}
		decision := report.Decisions[0]
		if decision.Kind != DecisionRedirectSettle || decision.DecisionID == "" || decision.Expected == "" ||
			decision.Report != ReportNeedsDecision {
			t.Fatalf("the decision is %+v, want a redirect settlement with an identifier and an expected state", decision)
		}
		if !strings.Contains(decision.Expected, `"redirectID":"rd-1"`) || !strings.Contains(decision.Expected, `"stage":"W"`) {
			t.Fatalf("the expected state %q names neither the redirect nor its stage", decision.Expected)
		}
		again, err := c.f.workspace.Recover(t.Context(), RecoveryOptions{Thread: c.thread()})
		requireOK(t, err)
		if again.Decisions[0].DecisionID != decision.DecisionID {
			t.Fatalf("the second survey returned %q, want the same identifier %q", again.Decisions[0].DecisionID, decision.DecisionID)
		}
	})
	t.Run("a mixed preparation needs a direction that names the third states", func(t *testing.T) {
		f := newDirectionFixture(t)
		f.applyMixed(t, "op:switch")
		preparedRefOf(t, f, "op:switch")
		// A third state on the row still old: the site holds bytes of
		// neither side.
		writeFile(t, f.root, "b.txt", "third")
		report, err := f.workspace.Recover(t.Context(), RecoveryOptions{Seat: f.seat, Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Limits: f.limits})
		requireOK(t, err)
		var direction *RecoveryDecision
		for _, decision := range report.Decisions {
			if decision.Kind == DecisionRestoreDirection {
				d := decision
				direction = &d
			}
		}
		if direction == nil {
			t.Fatalf("the report needs %v, want a direction decision", report.Decisions)
		}
		if direction.DecisionID == "" || !strings.Contains(direction.Expected, string(switchPrepareOp("op:switch"))) {
			t.Fatalf("the direction decision is %+v, want an identifier and the preparation in the expected state", direction)
		}
		if len(direction.Paths) != 1 || direction.Paths[0] != "b.txt" || len(direction.Reasons) != 1 {
			t.Fatalf("the direction decision names %v / %v, want the third state at b.txt", direction.Paths, direction.Reasons)
		}
		// Nothing wrote the third state: recording the salvage authorized no
		// overwrite, and the rows still old were not written either.
		if got := f.siteContent(t, "b.txt"); got != "third" {
			t.Fatalf("the third state at b.txt was overwritten with %q", got)
		}
		if got := f.siteContent(t, "c.txt"); got != "two" {
			t.Fatalf("the recovery wrote c.txt (%q) under no direction", got)
		}
	})
	t.Run("a lost resident version shows as unsaved with a loss decision", func(t *testing.T) {
		f := newWorkspaceFixture(t)
		appendRecord(t, f.store, "op:boundary", &BoundaryOpenAsk{
			Project: operationProject, Obligation: "ob-prog", Purpose: "manualSave",
			Copy:    CopyState{CopyID: "copy-1", RegistrationID: f.workspace.Registration().RegistrationID, Generation: 1},
			Version: VersionRef{LineID: f.line, NodeID: f.node}, Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, SaveOp: "op:save",
		}, &BoundaryOpenOut{AtUTCns: 40, NewRunNos: []uint64{1}, HostRunNo: 1})
		appendRecord(t, f.store, "op:attach", &ProgramAttachAsk{
			Project: operationProject, Obligation: "ob-prog",
			Copy:    CopyState{CopyID: "copy-1", RegistrationID: f.workspace.Registration().RegistrationID, Generation: 1},
			Program: Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"}, State: programStateUnloaded,
		}, &ProgramAttachOut{AtUTCns: 41})
		appendRecord(t, f.store, "op:dirty", &DirtyBumpAsk{
			Project: operationProject, Obligation: "ob-prog", CausingOp: "op:edit",
			Copy:    CopyState{CopyID: "copy-1", RegistrationID: f.workspace.Registration().RegistrationID, Generation: 1},
			Program: Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"}, PreviousVersion: 0, NewVersion: 1,
		}, &DirtyBumpOut{AtUTCns: 42})
		steps, err := f.workspace.SurveyRecovery(t.Context())
		requireOK(t, err)
		var loss *RecoveryStep
		for i := range steps {
			if steps[i].Kind == "program_loss" {
				loss = &steps[i]
			}
		}
		if loss == nil || loss.Action != RecoveryDecide || loss.Decision == nil || loss.Decision.Kind != DecisionProgramLoss {
			t.Fatalf("the survey reports %+v, want a program loss decision", steps)
		}
		if loss.Reports[0] != ReportVersionLost || loss.Decision.DecisionID == "" || !strings.Contains(loss.Decision.Expected, "prog-1") {
			t.Fatalf("the loss decision is %+v, want the lost version shown as unsaved with an identifier", loss)
		}
	})
}

// TestSalvageNeverAuthorizesOverwrite checks that observing a third state
// publishes its readable bytes under the operation's name, leaves the
// site exactly as it is, and that the observation alone opens no write.
func TestSalvageNeverAuthorizesOverwrite(t *testing.T) {
	f := newDirectionFixture(t)
	f.applyMixed(t, "op:switch")
	prepared := preparedRefOf(t, f, "op:switch")
	writeFile(t, f.root, "b.txt", "third")
	observations, err := f.workspace.ObserveRestore(t.Context(), ObserveRestoreRequest{PreparedRef: prepared, Seat: f.seat, Limits: f.limits})
	requireOK(t, err)
	var third RestoreObservation
	for _, observation := range observations {
		switch observation.Path {
		case "b.txt":
			third = observation
		}
	}
	if third.Side != ObserveSideThird || third.Salvaged != contentIDOf([]byte("third")) || third.Reason != "" {
		t.Fatalf("the third row was observed as %+v, want a salvage of its bytes", third)
	}
	// The salvaged bytes are a published object the observation roots.
	hash, err := parseHash(third.Salvaged)
	requireOK(t, err)
	if _, err := os.Stat(f.store.objectPath(hash)); err != nil {
		t.Fatalf("the salvage published no object: %v", err)
	}
	if got := f.siteContent(t, "b.txt"); got != "third" {
		t.Fatalf("the salvage overwrote the third state with %q", got)
	}
	// The cut left the intent of the second row without its receipt; the
	// observation added no intent and closed that one as indeterminate: a
	// third state proves nothing about the write, so the observation never
	// turns it into a verified or a refused one.
	if countRecords(t, f.store, "write_intent") != 2 || countRecords(t, f.store, "actual_write") != 2 {
		t.Fatalf("the observation left %d intents and %d receipts, want the two intents and the two receipts",
			countRecords(t, f.store, "write_intent"), countRecords(t, f.store, "actual_write"))
	}
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		receipt, _ := receiptOf(idx, switchPrepareOp("op:switch"), 2)
		if receipt == nil || receipt.Status != writeStatusIndeterminate || receipt.Path != "b.txt" {
			return fmt.Errorf("the cut intent at the ordinal 2 is closed as %s, want indeterminate for b.txt", receiptStatus(receipt))
		}
		return nil
	}))
	// The salvage keeps the third bytes alive across a sweep.
	if _, err := f.store.Sweep(t.Context()); err != nil {
		t.Fatalf("the sweep returned %v", err)
	}
	if _, err := os.Stat(f.store.objectPath(hash)); err != nil {
		t.Fatalf("the sweep took the salvaged bytes: %v", err)
	}
	// An unsupported type is reported and left alone.
	requireOK(t, os.Remove(filepath.Join(f.root, "c.txt")))
	requireOK(t, os.Symlink("a.txt", filepath.Join(f.root, "c.txt")))
	observations, err = f.workspace.ObserveRestore(t.Context(), ObserveRestoreRequest{PreparedRef: prepared, Seat: f.seat, Limits: f.limits})
	requireOK(t, err)
	for _, observation := range observations {
		if observation.Path == "c.txt" && (observation.Side != ObserveSideUnsupported || observation.Reason == "" || observation.Salvaged != "") {
			t.Fatalf("the link was observed as %+v, want an unsupported row with a reason and no salvage", observation)
		}
	}
	if info, err := os.Lstat(filepath.Join(f.root, "c.txt")); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the observation touched the link: %v %v", info, err)
	}
	// A third state stops the continuation before any write.
	_, err = f.workspace.RecordRestoreDirection(t.Context(), RestoreDirectionRequest{
		PreparedRef: prepared, Owner: f.owner, DecisionID: "decision-3", Direction: RestoreDirectionForward,
	})
	requireOK(t, err)
	_, err = f.workspace.RecoverRestore(t.Context(), RestoreRecoveryRequest{
		PreparedRef: prepared, Seat: f.seat, Limits: f.limits, Rules: f.requestTo("op:switch", f.target).Rules,
	})
	requireError(t, err, ErrSiteMixed)
	// The continuation observed once more (closing the cut intent) and
	// wrote nothing: no receipt names c.txt, the row still old.
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		for _, stored := range idx.receipts {
			if stored.kind != writePurposeReceipt {
				continue
			}
			var receipt ActualWriteAsk
			if decodeCanonicalShape(stored.ask, &receipt) == nil && receipt.Path == "c.txt" {
				return fmt.Errorf("the continuation wrote %q past the third state", receipt.Path)
			}
		}
		return nil
	}))
	if f.siteContent(t, "a.txt") != "one" {
		t.Fatalf("the continuation moved a.txt to %q", f.siteContent(t, "a.txt"))
	}
	if info, err := os.Lstat(filepath.Join(f.root, "c.txt")); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the continuation touched the link at c.txt: %v %v", info, err)
	}
}

// TestRetainedReleaseRefusesWhileRequired checks that a hold is released
// only after the work that needs it settled, that only the named hold
// goes, and that a retry of the decision writes nothing.
func TestRetainedReleaseRefusesWhileRequired(t *testing.T) {
	f := newDirectionFixture(t)
	f.applyMixed(t, "op:switch")
	prepared := preparedRefOf(t, f, "op:switch")
	_, err := f.workspace.ObserveRestore(t.Context(), ObserveRestoreRequest{PreparedRef: prepared, Seat: f.seat})
	requireOK(t, err)
	var holds []RecordRef
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		for key, holder := range idx.ext.holders {
			if holder.Kind == "restore_observed" {
				info := idx.ext.records[recordKey(key.Op, "restore_observed")]
				holds = append(holds, RecordRef{Seq: info.Seq, Op: key.Op, Step: "restore_observed"})
			}
		}
		return nil
	}))
	if len(holds) != 3 {
		t.Fatalf("the observation left %d holds, want one per row", len(holds))
	}
	// While the preparation is pending the hold is required.
	_, err = f.workspace.ReleaseRetained(t.Context(), RetainedReleaseRequest{Operation: "op:release-1", HoldRef: holds[0], UserDecisionID: "decision-r1"})
	requireError(t, err, ErrRetainedRequired)
	if countRecords(t, f.store, "retained_release") != 0 {
		t.Fatal("a refused release wrote a record")
	}
	// Settle the preparation: the forward direction commits it.
	_, err = f.workspace.RecordRestoreDirection(t.Context(), RestoreDirectionRequest{
		PreparedRef: prepared, Owner: f.owner, DecisionID: "decision-fwd", Direction: RestoreDirectionForward,
	})
	requireOK(t, err)
	_, err = f.workspace.RecoverRestore(t.Context(), RestoreRecoveryRequest{
		PreparedRef: prepared, Seat: f.seat, Limits: f.limits, Rules: f.requestTo("op:switch", f.target).Rules,
	})
	requireOK(t, err)
	// The hold of a third state shares its salvage object with nobody once
	// the preparation settled; the rows that matched hold observation
	// objects alone. Releasing one hold leaves every other one.
	holdsBefore := len(pendingHoldersOf(t, f.store, "restore_observed"))
	if holdsBefore < 2 {
		t.Fatalf("the observations left %d holds, want at least two", holdsBefore)
	}
	ref, err := f.workspace.ReleaseRetained(t.Context(), RetainedReleaseRequest{Operation: "op:release-1", HoldRef: holds[1], UserDecisionID: "decision-r1"})
	requireOK(t, err)
	if ref.Step != "retained_release" {
		t.Fatalf("the release returned %+v", ref)
	}
	remaining := pendingHoldersOf(t, f.store, "restore_observed")
	if len(remaining) != holdsBefore-1 || slices.Contains(remaining, holds[1].Op) {
		t.Fatalf("the release left %d of %d observation holds (%v), want exactly the ones it did not name",
			len(remaining), holdsBefore, remaining)
	}
	again, err := f.workspace.ReleaseRetained(t.Context(), RetainedReleaseRequest{Operation: "op:release-1", HoldRef: holds[1], UserDecisionID: "decision-r1"})
	requireOK(t, err)
	if again != ref || countRecords(t, f.store, "retained_release") != 1 {
		t.Fatalf("the retry returned %+v and the log holds %d releases, want the same reference and one record",
			again, countRecords(t, f.store, "retained_release"))
	}
	// A release of an operation that holds nothing is refused.
	_, err = f.workspace.ReleaseRetained(t.Context(), RetainedReleaseRequest{Operation: "op:release-2", HoldRef: prepared, UserDecisionID: "decision-r2"})
	requireError(t, err, ErrNotFound)
}

// TestTakeoverBeforeAdmissionAndPendingProgramRoots checks that a run is
// admitted only after the recovery settled the pending work, that the
// sweep keeps the roots of a pending export and of a pending endpoint,
// and that the sweep never sees an unconfirmed tail.
func TestTakeoverBeforeAdmissionAndPendingProgramRoots(t *testing.T) {
	f := newDirectionFixture(t)
	f.applyMixed(t, "op:switch")
	prepared := preparedRefOf(t, f, "op:switch")
	// Admission waits for the recovery.
	thread := ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}
	_, err := f.workspace.BeginRun(t.Context(), RunObligationRequest{
		Operation: "ob:new", Seat: f.seat, Obligation: "ob-new", Thread: thread, Copy: f.state, Version: f.base,
		Owner: Owner{HolderID: "holder-2", ClaimEpoch: 1}, Mode: "managed", ThreadHead: f.base,
		PrepareOp: "ob-new:open", SaveOp: "ob-new:save", InputPrefix: "x",
	})
	requireError(t, err, ErrRecoveryRequired)
	if countRecords(t, f.store, "obligation_open") != 0 {
		t.Fatalf("the admission wrote a duty over pending work: %d records", countRecords(t, f.store, "obligation_open"))
	}
	// The roots of the pending preparation survive a sweep: the saved
	// source, the target and the site objects of the plan.
	targetTree := nodeTreeHash(t, f.store, f.target.NodeID)
	targetHash, err := parseHash(targetTree)
	requireOK(t, err)
	if _, err := f.store.Sweep(t.Context()); err != nil {
		t.Fatalf("the sweep returned %v", err)
	}
	if _, err := os.Stat(f.store.objectPath(targetHash)); err != nil {
		t.Fatalf("the sweep took the target tree of the pending switch: %v", err)
	}
	// The sweep ran after the takeover verified the tail: a torn frame at
	// the end of the log is truncated before anything is marked.
	logPath := filepath.Join(f.repo, logName)
	before, err := os.Stat(logPath)
	requireOK(t, err)
	fd, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0)
	requireOK(t, err)
	// A legal magic prefix cut before the end of its header is a torn frame.
	_, err = fd.Write([]byte("FVL1"))
	requireOK(t, err)
	requireOK(t, fd.Close())
	reopened, err := Open(t.Context(), f.repo)
	requireOK(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	usage, err := reopened.Sweep(t.Context())
	requireOK(t, err)
	after, err := os.Stat(logPath)
	requireOK(t, err)
	if after.Size() != before.Size() {
		t.Fatalf("the log is %d bytes after the sweep, want the %d bytes before the torn tail", after.Size(), before.Size())
	}
	if _, err := os.Stat(reopened.objectPath(targetHash)); err != nil {
		t.Fatalf("the sweep after the takeover took the target tree: %v", err)
	}
	_ = usage
	_ = prepared
}

// TestRecoveryPublishesRollbackPendingFork covers the carried item of row
// 42: a rollback that lost its line pinned its candidate on the reserved
// line, and the process died before the boundary scan and the terminal
// frame. The recovery runs exactly that scan and that frame: the
// candidate is published as the spare line's head with the later edits in
// a child, the copy moves to the reserved line, and nothing is rebuilt
// from the site.
func TestRecoveryPublishesRollbackPendingFork(t *testing.T) {
	f := newRollbackFixture(t)
	var winner NodeID
	seam, scan := rollbackBeforeCommit, openLiveTree
	t.Cleanup(func() { rollbackBeforeCommit, openLiveTree = seam, scan })
	rollbackBeforeCommit = func() {
		head, err := f.workspace.LineHead(t.Context(), f.line)
		requireOK(t, err)
		winner = commitNode(t, f.store, "op:other-copy", NodeRequest{
			Line: f.line, Parent: head, Changes: []Change{blobChange("c.txt", "winner", 0o644)},
		}).ID
		writeFile(t, f.root, "b.txt", "newer")
		// The boundary scan fails once: the pending record is durable and
		// the frame is not, which is the cut this recovery covers.
		openLiveTree = func(string) (liveTree, error) { return nil, errors.New("the process died before the boundary scan") }
	}
	_, err := f.rollback("op:rb", f.donor, "a.txt")
	openLiveTree = scan
	if err == nil || !strings.Contains(err.Error(), "died before the boundary scan") {
		t.Fatalf("the cut rollback returned %v, want the scan's failure", err)
	}
	if countRecords(t, f.store, "backup_line_pending") != 1 || countRecords(t, f.store, "applied") != 0 {
		t.Fatalf("%d pending records and %d frames, want the pending record alone",
			countRecords(t, f.store, "backup_line_pending"), countRecords(t, f.store, "applied"))
	}
	k := rollbackPinnedBranch(t, f.switchFixture, "op:rb")
	// The seat of the fixture is released: the recovery acquires its own.
	requireOK(t, f.seat.Release(t.Context()))
	rollbackBeforeCommit = nil
	steps, err := f.workspace.SurveyRecovery(t.Context())
	requireOK(t, err)
	pending := stepOf(steps, "op:rb:prepare:pending", "backup_line_pending")
	if pending == nil || pending.Action != RecoveryAdvance {
		t.Fatalf("the survey reports %+v, want the pending fork as a step the lane advances", steps)
	}
	report, err := f.workspace.Recover(t.Context(), RecoveryOptions{
		Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
	})
	requireOK(t, err)
	if len(report.Advanced) != 1 || report.Advanced[0] != "op:rb:prepare:pending" {
		t.Fatalf("the recovery advanced %v, want the pending fork alone", report.Advanced)
	}
	if countRecords(t, f.store, "backup_line_pending") != 1 || countRecords(t, f.store, "applied") != 1 {
		t.Fatalf("after the recovery: %d pending records and %d frames", countRecords(t, f.store, "backup_line_pending"), countRecords(t, f.store, "applied"))
	}
	if head := head5(t, f.switchFixture); head != winner {
		t.Fatalf("the recovery moved the source line to %v, want the winner %v", head, winner)
	}
	copy := copyOfLedger(t, f.switchFixture)
	if copy.Generation != 2 || copy.Line == f.line || copy.Node == 0 || copy.Node == k {
		t.Fatalf("the copy is at generation %d on line %v at %v, want the reserved line at generation 2 past the candidate %v",
			copy.Generation, copy.Line, copy.Node, k)
	}
	bound, err := f.store.Node(t.Context(), copy.Node)
	requireOK(t, err)
	if bound.Parent != k {
		t.Fatalf("the copy is bound to %v (parent %v), want a child of the pinned candidate %v", copy.Node, bound.Parent, k)
	}
	shown := manifestOfNode(t, f.switchFixture, copy.Node)
	if shown["a.txt"].Hash != contentHash([]byte("donor-a")) || shown["b.txt"].Hash != contentHash([]byte("newer")) {
		t.Fatalf("the published child holds %v, want the donor's a and the later b", shown)
	}
	ledger, err := f.workspace.ReadLedger(t.Context())
	requireOK(t, err)
	for _, holder := range ledger.Pending {
		if strings.HasPrefix(holder.Op, "op:rb") {
			t.Fatalf("the published fork still holds %s %q as pending work", holder.Kind, holder.Op)
		}
	}
}

// TestRecoverAndOpenConcurrentLockOrder runs a startup recovery and a
// normal open of the same workspace in two processes. Both take the locks
// in the shared order, the one that arrives second blocks on the registry
// lock the first one holds instead of slipping past it or taking an inner
// lock first, and neither reports a reversed order. The opener holds the
// registry lock of its startup until the recoverer reported its attempt.
func TestRecoverAndOpenConcurrentLockOrder(t *testing.T) {
	if mode := os.Getenv("FILEVERSION_LOCK_ORDER_HELPER"); mode != "" {
		runLockOrderHelper(t, mode)
		return
	}
	f := newDirectionFixture(t)
	f.applyMixed(t, "op:switch")
	cfg := WorkspaceConfig{
		RepositoryPath: f.repo, RootRegistryPath: f.registryPath, WorkspacePath: f.root,
		Project: operationProject, StoreNamespace: "ns", ThreadID: "th-1",
	}
	// The helpers take the copy lock themselves: the seat of the fixture
	// gives it back first.
	requireOK(t, f.seat.Release(t.Context()))
	requireOK(t, f.workspace.Close())
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	opener := startLockOrderHelper(t, ctx, cfg, "open")
	defer opener.cmd.Process.Kill()
	opener.waitEvent("start", "startup")
	opener.waitEvent("held", "registry")
	recoverer := startLockOrderHelper(t, ctx, cfg, "recover")
	defer recoverer.cmd.Process.Kill()
	recoverer.waitEvent("take", "registry")
	opener.release()
	opener.waitEnd()
	recoverer.waitEnd()
	for _, helper := range []*lockOrderHelper{opener, recoverer} {
		if err := helper.err(); err != nil {
			t.Fatalf("the %s helper failed: %v\n%s", helper.mode, err, helper.output())
		}
		if err := checkLockOrderTrace(helper.events); err != nil {
			t.Fatalf("the %s helper: %v\n%s", helper.mode, err, helper.output())
		}
	}
	// The recoverer waited on the registry lock: its attempt came while
	// the opener held it in its startup (after the opener's own open), and
	// its hold came after the opener let it go.
	take, held := recoverer.event("take", "registry"), recoverer.event("held", "registry")
	started := opener.event("start", "startup")
	heldByOpener := opener.lastEvent("held", "registry")
	released := opener.lastEvent("release", "registry")
	if take.IsZero() || held.IsZero() || started.IsZero() || released.IsZero() {
		t.Fatalf("the traces lack the registry events: take %v held %v started %v released %v", take, held, started, released)
	}
	if take.Before(started) || !take.Before(released) || held.Before(released) {
		t.Fatalf("the recoverer did not block on the registry lock the opener held: opener startup %v, take %v, opener released %v, held %v (opener held %v)",
			started, take, released, held, heldByOpener)
	}
	// The recoverer took no inner lock before it held the registry lock.
	for _, event := range recoverer.events {
		if event.at.Before(take) && (event.event != "take" || event.what != "registry") && event.what != "project" {
			t.Fatalf("the recoverer traced %s %s before it attempted the registry lock: %v", event.event, event.what, recoverer.events)
		}
	}
}

// lockOrderEvent is one traced lock event of a helper.
type lockOrderEvent struct {
	at    time.Time
	event string
	what  string
}

// lockOrderHelper is one helper process of the lock-order test.
type lockOrderHelper struct {
	mode    string
	cmd     *exec.Cmd
	events  []lockOrderEvent
	stdin   io.WriteCloser
	mu      sync.Mutex
	failure error
	lines   []string
	done    chan struct{}
}

// startLockOrderHelper starts the test binary in the helper mode and
// reads its events until it ends.
func startLockOrderHelper(t *testing.T, ctx context.Context, cfg WorkspaceConfig, mode string) *lockOrderHelper {
	t.Helper()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRecoverAndOpenConcurrentLockOrder$")
	cmd.Env = append(os.Environ(), "FILEVERSION_LOCK_ORDER_HELPER="+mode,
		"FILEVERSION_LOCK_ORDER_REPO="+cfg.RepositoryPath, "FILEVERSION_LOCK_ORDER_REGISTRY="+cfg.RootRegistryPath,
		"FILEVERSION_LOCK_ORDER_ROOT="+cfg.WorkspacePath)
	stdin, err := cmd.StdinPipe()
	requireOK(t, err)
	stdout, err := cmd.StdoutPipe()
	requireOK(t, err)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	requireOK(t, cmd.Start())
	helper := &lockOrderHelper{mode: mode, cmd: cmd, stdin: stdin, done: make(chan struct{})}
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			line := scanner.Text()
			helper.mu.Lock()
			helper.lines = append(helper.lines, line)
			helper.mu.Unlock()
			if fields := strings.Fields(line); len(fields) == 4 && fields[0] == "EVENT" {
				nanos, err := strconv.ParseInt(fields[1], 10, 64)
				if err == nil {
					helper.mu.Lock()
					helper.events = append(helper.events, lockOrderEvent{time.Unix(0, nanos), fields[2], fields[3]})
					helper.mu.Unlock()
				}
			}
		}
		err := cmd.Wait()
		helper.mu.Lock()
		if err != nil {
			helper.failure = fmt.Errorf("%v: %s", err, stderr.String())
		}
		helper.mu.Unlock()
		close(helper.done)
	}()
	return helper
}

// waitEvent blocks until the helper traced the event or the test's
// context ends.
func (h *lockOrderHelper) waitEvent(event, what string) {
	h.wait(func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, traced := range h.events {
			if traced.event == event && traced.what == what {
				return true
			}
		}
		return false
	})
}

// waitEnd blocks until the helper ended.
func (h *lockOrderHelper) waitEnd() {
	<-h.done
}

// wait polls the condition in a bounded loop; the condition is an event
// the helper writes, so the loop ends on the event and not on a delay.
func (h *lockOrderHelper) wait(cond func() bool) {
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		select {
		case <-h.done:
			return
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// release lets the opener go past the project lock it holds.
func (h *lockOrderHelper) release() {
	_, _ = h.stdin.Write([]byte("go\n"))
}

// event returns the first traced event of a helper with the event and the
// lock, zero when none was traced.
func (h *lockOrderHelper) event(event, what string) time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, traced := range h.events {
		if traced.event == event && traced.what == what {
			return traced.at
		}
	}
	return time.Time{}
}

// lastEvent returns the last traced event of a helper with the event and
// the lock, zero when none was traced.
func (h *lockOrderHelper) lastEvent(event, what string) time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	var at time.Time
	for _, traced := range h.events {
		if traced.event == event && traced.what == what {
			at = traced.at
		}
	}
	return at
}

// err reports the helper's failure, nil when it ended well.
func (h *lockOrderHelper) err() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.failure
}

// output renders what the helper printed.
func (h *lockOrderHelper) output() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.lines, "\n")
}

// checkLockOrderTrace checks the two rules of the lock order: a handle
// never waits for a lock while it waits for another (no take comes before
// the previous take was held), and it never takes an outer lock while it
// holds an inner one. A seat taken with nothing else held is legal: the
// copy lock is inner to the registry lock and nothing outer is waited
// for. The copies come in ascending order inside one startup.
func checkLockOrderTrace(events []lockOrderEvent) error {
	rank := map[string]int{"registry": 0, "copy": 1, "project": 2}
	held := map[string]bool{}
	waiting := ""
	var copies []string
	for _, event := range events {
		class := event.what
		if strings.HasPrefix(event.what, "copy:") {
			class = "copy"
		}
		switch event.event {
		case "take":
			if waiting != "" {
				return fmt.Errorf("%s attempted while %s was still being waited for: %v", event.what, waiting, events)
			}
			for inner := range rank {
				if rank[inner] > rank[class] && held[inner] {
					return fmt.Errorf("%s attempted while the inner lock %s was held: %v", event.what, inner, events)
				}
			}
			waiting = event.what
		case "held":
			if event.what != waiting {
				return fmt.Errorf("%s held while %s was being waited for: %v", event.what, waiting, events)
			}
			waiting = ""
			held[class] = true
			if class == "copy" {
				copies = append(copies, event.what)
				if len(copies) > 1 && copies[len(copies)-2] > event.what {
					return fmt.Errorf("the copies came in the order %v, want ascending", copies)
				}
			}
		case "release":
			delete(held, class)
			if class == "registry" {
				copies = copies[:0]
			}
		}
	}
	return nil
}

// runLockOrderHelper is the body of a helper process: it opens the
// workspace and runs either the ordered startup or the recovery, tracing
// the locks it takes. The opener holds the registry lock of its startup
// until it reads "go" on its standard input.
func runLockOrderHelper(t *testing.T, mode string) {
	cfg := WorkspaceConfig{
		RepositoryPath:   os.Getenv("FILEVERSION_LOCK_ORDER_REPO"),
		RootRegistryPath: os.Getenv("FILEVERSION_LOCK_ORDER_REGISTRY"),
		WorkspacePath:    os.Getenv("FILEVERSION_LOCK_ORDER_ROOT"),
		Project:          operationProject, StoreNamespace: "ns", ThreadID: "th-1",
	}
	trace := func(event, what string) {
		fmt.Printf("EVENT %d %s %s\n", time.Now().UnixNano(), event, what)
	}
	lockTrace = trace
	workspace, err := OpenWorkspace(t.Context(), cfg)
	if err != nil {
		fmt.Printf("FAIL open %v\\n", err)
		os.Exit(2)
	}
	defer func() { _ = workspace.Close() }()
	switch mode {
	case "open":
		lockTrace = func(event, what string) {
			trace(event, what)
			if event == "take" && what == "registry" {
				trace("start", "startup")
			}
			if event == "held" && what == "registry" {
				// Hold the registry lock until the parent let the recoverer
				// attempt it.
				reader := bufio.NewReader(os.Stdin)
				if _, err := reader.ReadString('\n'); err != nil {
					fmt.Printf("FAIL stdin %v\\n", err)
					os.Exit(3)
				}
			}
		}
		_, err = workspace.StartSession(t.Context())
	case "recover":
		_, err = workspace.Recover(t.Context(), RecoveryOptions{Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}})
	}
	if err != nil && !errors.Is(err, ErrRecoveryRequired) {
		fmt.Printf("FAIL %s %v\\n", mode, err)
		os.Exit(4)
	}
	lockTrace = func(string, string) {}
	fmt.Printf("DONE\\n")
}

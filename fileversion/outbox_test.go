package fileversion

// The tests of the notification outbox.
//
// The tests below cover the pending queue of a copy and its order, the
// delivery step under the project lock, the three pause reasons, the
// refusal to overtake a paused or frozen head, the records of the lane
// against foreign frames, the survival of the delivery state through a
// reopen, the notice renderer's bounds and the queue order that survives a
// binding that moved on.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
)

// queuedNotice commits a UI switch of the fixture and returns the notice
// its frame queued.
func queuedNotice(t *testing.T, f *switchFixture, op OperationID) *OutboxItem {
	t.Helper()
	plan, outcome, apply := appliedSwitch(t, f, op, switchRouteHistory, f.target, "ui")
	result, err := f.seat.CommitSwitch(t.Context(), commitRequest(f, plan, outcome, apply))
	requireOK(t, err)
	if result.Notice == nil {
		t.Fatal("the UI switch queued no notice")
	}
	return result.Notice
}

// secondNotice queues a notice for another thread of the fixture's copy: a
// bind record moves the copy to a second line, grows its generation and
// carries the notice in the same frame.
func secondNotice(t *testing.T, f *switchFixture, op OperationID, thread ThreadRef) *OutboxItem {
	t.Helper()
	dev := commitNode(t, f.store, string(op)+":node", NodeRequest{
		NewLine: "dev", Parent: f.node, Changes: []Change{blobChange("b.txt", "bee", 0o644)},
	})
	copy := copyOfLedger(t, f)
	registration := f.workspace.Registration()
	id := string(ChildOperationID(op, "ui-notice", 0))
	item := &OutboxItem{
		NotificationID: id, OperationID: op, Thread: thread, CopyID: copy.CopyID,
		Generation: copy.Generation + 1, OldLine: copy.Line, NewLine: dev.Line, TargetNode: dev.ID,
		ChangedCount: 1, TemplateVersion: switchNoticeTemplate,
		IdempotencyKey: switchNoticeKey(operationProject, thread, id),
	}
	text, err := RenderSwitchNotice(operationProject, copy.Code, *item)
	requireOK(t, err)
	item.ExactText = text
	oldGeneration := copy.Generation
	appendRecord(t, f.store, string(op), &BindAsk{
		Project: operationProject,
		Effect: BindEffect{
			Reason: BindCauseLineSwitch, CopyID: copy.CopyID,
			OldR: &registration, NewR: registration,
			OldGeneration: &oldGeneration, NewGeneration: copy.Generation + 1,
			OldV:          &VersionRef{LineID: copy.Line, NodeID: copy.Node},
			NewV:          VersionRef{LineID: dev.Line, NodeID: dev.ID},
			Thread:        thread,
			ExpectedAfter: Expectation{CopyID: copy.CopyID, ExpectedLine: dev.Line, ExpectedGeneration: copy.Generation + 1, AnchorNode: dev.ID},
			Outbox:        item,
		},
	}, &BindOut{AtUTCns: 20, Generation: copy.Generation + 1})
	return item
}

// noticeReceipt builds the receipt of a delivered notice.
func noticeReceipt(item OutboxItem, queuedID string) DeliveryReceipt {
	return DeliveryReceipt{QueuedID: queuedID, SessionRef: SessionRef{
		Thread: item.Thread, Seq: 7, RecordID: queuedID, Kind: noticeQueuedKind, Schema: noticeQueuedSchema,
		PayloadSHA256: "digest-of-the-payload",
	}}
}

// outboxRecords returns the pause and the acknowledgement records of the
// log, each in log order.
func outboxRecords(t *testing.T, f *switchFixture) ([]OutboxPauseAsk, []OutboxAckAsk) {
	t.Helper()
	type ordered struct {
		seq   uint64
		pause *OutboxPauseAsk
		ack   *OutboxAckAsk
	}
	var rows []ordered
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		for key, stored := range idx.receipts {
			switch stored.kind {
			case "outbox_pause":
				var ask OutboxPauseAsk
				if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
					return err
				}
				rows = append(rows, ordered{seq: stored.seq, pause: &ask})
			case "outbox_ack":
				var ask OutboxAckAsk
				if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
					return err
				}
				rows = append(rows, ordered{seq: stored.seq, ack: &ask})
			}
			_ = key
		}
		return nil
	}))
	slices.SortFunc(rows, func(a, b ordered) int { return int(a.seq) - int(b.seq) })
	var pauses []OutboxPauseAsk
	var acks []OutboxAckAsk
	for _, row := range rows {
		if row.pause != nil {
			pauses = append(pauses, *row.pause)
		}
		if row.ack != nil {
			acks = append(acks, *row.ack)
		}
	}
	return pauses, acks
}

// noticeHeld reports whether the pins of a notification are still held.
func noticeHeld(t *testing.T, f *switchFixture, notificationID string) bool {
	t.Helper()
	var held bool
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		held = idx.ext.holderKeys[outboxHolderKey(notificationID)]
		return nil
	}))
	return held
}

// noticeIDs lists the notification IDs of a page in its order.
func noticeIDs(page NoticePage) []string {
	var out []string
	for _, state := range page.Notices {
		out = append(out, state.Notice.NotificationID)
	}
	return out
}

// TestOutboxDeliversHeadUnderLockAndAcksOnce checks the happy path: the
// notice of a UI switch is the one pending notice, the delivery step hands
// the stored destination, key and bytes to the callback, the confirmation
// of the callback precedes the acknowledgement, the acknowledgement
// releases only the pins of the notice, and the queue stays empty through a
// reopen. A second step enters the thread API no more.
func TestOutboxDeliversHeadUnderLockAndAcksOnce(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	notice := queuedNotice(t, f, "op:switch")
	page, err := f.workspace.Notifications(ctx, NoticeQuery{CopyID: "copy-1"})
	requireOK(t, err)
	if !slices.Equal(noticeIDs(page), []string{notice.NotificationID}) || page.Notices[0].Pause != nil ||
		page.Notices[0].BindRef.Step != "switch_commit" || page.Notices[0].Notice != *notice {
		t.Fatalf("the queue holds %+v, want the notice of the switch alone", page.Notices)
	}
	if !noticeHeld(t, f, notice.NotificationID) {
		t.Fatal("the pins of the pending notice are not held")
	}
	calls := 0
	deliver := func(ctx context.Context, item OutboxItem) (DeliveryReceipt, error) {
		calls++
		if item != *notice {
			t.Fatalf("the callback received %+v, want the stored notice", item)
		}
		// The confirmation of this receipt precedes the acknowledgement:
		// while the callback runs, no acknowledgement is in the log. The
		// projection is read in place: the callback holds the project lock
		// and must not reenter the package. The projection is the one the
		// workspace refreshed for this step.
		if _, ok := f.workspace.store.idx.receipts[receiptKey{string(ChildOperationID(item.OperationID, noticeAckPurpose, 0)), "outbox_ack"}]; ok {
			t.Error("the acknowledgement landed before the callback confirmed the record")
		}
		return noticeReceipt(item, "q-1"), nil
	}
	result, err := f.workspace.DeliverNext(ctx, DeliveryRequest{CopyID: "copy-1"}, deliver)
	requireOK(t, err)
	if result.Outcome != DeliveryDone || result.Head == nil || result.Head.Notice.NotificationID != notice.NotificationID ||
		result.Receipt.QueuedID != "q-1" {
		t.Fatalf("the step returned %+v, want the delivered head", result)
	}
	_, acks := outboxRecords(t, f)
	if len(acks) != 1 || acks[0].QueuedID != "q-1" || acks[0].NotificationID != notice.NotificationID ||
		acks[0].BindRef != page.Notices[0].BindRef || acks[0].SessionRef != result.Receipt.SessionRef {
		t.Fatalf("the log holds %+v, want the acknowledgement of the notice with the returned ID", acks)
	}
	if noticeHeld(t, f, notice.NotificationID) {
		t.Fatal("the acknowledgement did not release the pins of the notice")
	}
	page, err = f.workspace.Notifications(ctx, NoticeQuery{CopyID: "copy-1"})
	requireOK(t, err)
	if len(page.Notices) != 0 {
		t.Fatalf("the queue still holds %+v after the acknowledgement", page.Notices)
	}
	again, err := f.workspace.DeliverNext(ctx, DeliveryRequest{CopyID: "copy-1"}, deliver)
	requireOK(t, err)
	if again.Outcome != DeliveryEmpty || calls != 1 {
		t.Fatalf("the second step returned %+v after %d calls, want an empty queue and one call", again, calls)
	}
	// The delivery state survives a reopen: a fresh handle folds the log
	// and finds the acknowledgement and no holder key of the notice.
	reopened, err := Open(ctx, f.repo)
	requireOK(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	requireOK(t, reopened.withReadIndex(ctx, func(idx *index) error {
		for key := range idx.ext.holderKeys {
			if strings.HasPrefix(key, "outbox:") {
				t.Errorf("the reopened ledger still holds the holder key %q", key)
			}
		}
		if _, ok := idx.receipts[receiptKey{string(ChildOperationID(notice.OperationID, noticeAckPurpose, 0)), "outbox_ack"}]; !ok {
			t.Error("the acknowledgement is not in the folded log")
		}
		return nil
	}))
}

// TestOutboxPauseReasonsAndNoOvertaking checks the queue of one copy with
// notices for two threads: the pause reasons, the pause that holds the head,
// the refusal to overtake it, the retry of the same head and the order of
// the deliveries across the two threads.
func TestOutboxPauseReasonsAndNoOvertaking(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	g := queuedNotice(t, f, "op:switch")
	other := ThreadRef{StoreNamespace: "ns", ThreadID: "th-2"}
	h := secondNotice(t, f, "op:bind-h", other)
	page, err := f.workspace.Notifications(ctx, NoticeQuery{CopyID: "copy-1"})
	requireOK(t, err)
	if !slices.Equal(noticeIDs(page), []string{g.NotificationID, h.NotificationID}) || page.Notices[1].Notice.Thread != other {
		t.Fatalf("the queue holds %+v, want g then h for the other thread", page.Notices)
	}
	var delivered []string
	deliver := func(ctx context.Context, item OutboxItem) (DeliveryReceipt, error) {
		delivered = append(delivered, item.NotificationID)
		switch item.NotificationID {
		case g.NotificationID:
			if len(delivered) == 1 {
				return DeliveryReceipt{}, fmt.Errorf("the store is unreachable: %w", ErrNotificationEnqueueUncertain)
			}
			if len(delivered) == 2 {
				return DeliveryReceipt{}, fmt.Errorf("agent: steering input costs 120 serialized runes, admission bound 52: %w", ErrNotificationBudgetRefused)
			}
			return noticeReceipt(item, "q-th-1"), nil
		default:
			return noticeReceipt(item, "q-"+item.Thread.ThreadID), nil
		}
	}
	// The first attempt of g is inconclusive: its pause names the reason
	// and the attempt, and h stays behind it.
	result, err := f.workspace.DeliverNext(ctx, DeliveryRequest{CopyID: "copy-1"}, deliver)
	requireOK(t, err)
	if result.Outcome != DeliveryPaused || result.Reason != PauseEnqueueUncertain || result.Pause == nil ||
		result.Pause.AttemptNo != 1 || result.Pause.Ref.Step != "outbox_pause" || !errors.Is(result.Cause, ErrNotificationEnqueueUncertain) {
		t.Fatalf("the step returned %+v, want a pause for the inconclusive enqueue", result)
	}
	if !slices.Equal(delivered, []string{g.NotificationID}) {
		t.Fatalf("the callback saw %v, want g alone", delivered)
	}
	page, err = f.workspace.Notifications(ctx, NoticeQuery{CopyID: "copy-1"})
	requireOK(t, err)
	if !slices.Equal(noticeIDs(page), []string{g.NotificationID, h.NotificationID}) || page.Notices[0].Pause == nil ||
		page.Notices[0].Pause.Reason != PauseEnqueueUncertain || page.Notices[1].Pause != nil {
		t.Fatalf("the queue holds %+v, want g paused and h waiting", page.Notices)
	}
	if !noticeHeld(t, f, g.NotificationID) {
		t.Fatal("the pause released the pins of the notice")
	}
	// A plain step does not retry the paused head and does not reach h.
	blocked, err := f.workspace.DeliverNext(ctx, DeliveryRequest{CopyID: "copy-1"}, deliver)
	requireOK(t, err)
	if blocked.Outcome != DeliveryBlocked || blocked.Reason != BlockPaused || !errors.Is(blocked.Cause, ErrNotificationPaused) ||
		!slices.Equal(delivered, []string{g.NotificationID}) {
		t.Fatalf("the plain step returned %+v after %v, want the paused head to block it", blocked, delivered)
	}
	// A retry reaches the same head; the budget refuses it and the pause
	// says so on its own.
	retried, err := f.workspace.DeliverNext(ctx, DeliveryRequest{CopyID: "copy-1", RetryPaused: true}, deliver)
	requireOK(t, err)
	if retried.Outcome != DeliveryPaused || retried.Reason != PauseBudgetRefused || retried.Pause.AttemptNo != 2 ||
		!errors.Is(retried.Cause, ErrNotificationBudgetRefused) || !slices.Equal(delivered, []string{g.NotificationID, g.NotificationID}) {
		t.Fatalf("the retry returned %+v after %v, want the budget refusal of the same head", retried, delivered)
	}
	pauses, _ := outboxRecords(t, f)
	if len(pauses) != 2 || pauses[0].Reason != PauseEnqueueUncertain || pauses[1].Reason != PauseBudgetRefused ||
		pauses[1].AttemptNo != 2 || pauses[1].Error.Code != PauseBudgetRefused || pauses[1].BindRef.Step != "switch_commit" {
		t.Fatalf("the log holds %+v, want the two pauses of g in order", pauses)
	}
	// The next retry delivers g, then h with its stored destination, key
	// and bytes, and the queue drains.
	done, err := f.workspace.DeliverNext(ctx, DeliveryRequest{CopyID: "copy-1", RetryPaused: true}, deliver)
	requireOK(t, err)
	next, err := f.workspace.DeliverNext(ctx, DeliveryRequest{CopyID: "copy-1", RetryPaused: true}, deliver)
	requireOK(t, err)
	empty, err := f.workspace.DeliverNext(ctx, DeliveryRequest{CopyID: "copy-1", RetryPaused: true}, deliver)
	requireOK(t, err)
	if done.Outcome != DeliveryDone || done.Receipt.QueuedID != "q-th-1" || next.Outcome != DeliveryDone ||
		next.Receipt.QueuedID != "q-th-2" || next.Head.Notice != *h || empty.Outcome != DeliveryEmpty {
		t.Fatalf("the steps returned %+v, %+v and %+v, want g, h with the stored notice, then empty", done, next, empty)
	}
	if !slices.Equal(delivered, []string{g.NotificationID, g.NotificationID, g.NotificationID, h.NotificationID}) {
		t.Fatalf("the callback saw %v, want g three times and h once after the acknowledgement of g", delivered)
	}
	_, acks := outboxRecords(t, f)
	if len(acks) != 2 || acks[0].NotificationID != g.NotificationID || acks[1].NotificationID != h.NotificationID ||
		acks[1].BindRef.Step != "bind" {
		t.Fatalf("the log holds %+v, want the acknowledgements of g and h in order", acks)
	}
}

// TestDeliveryOrderSurvivesChangingBindings checks that a notice keeps the
// destination, key and bytes its frame stored while the binding of the copy
// moves on, and that the older generation is still delivered first.
func TestDeliveryOrderSurvivesChangingBindings(t *testing.T) {
	ctx := t.Context()
	f := newSwitchFixture(t)
	g := queuedNotice(t, f, "op:switch")
	other := ThreadRef{StoreNamespace: "ns", ThreadID: "th-2"}
	h := secondNotice(t, f, "op:bind-h", other)
	// The copy moves on again, to the head of its first line, without a
	// notice: the two pending notices now name older generations.
	copy := copyOfLedger(t, f)
	registration := f.workspace.Registration()
	oldGeneration := copy.Generation
	appendRecord(t, f.store, "op:bind-on", &BindAsk{
		Project: operationProject,
		Effect: BindEffect{
			Reason: BindCauseLineSwitch, CopyID: copy.CopyID,
			OldR: &registration, NewR: registration,
			OldGeneration: &oldGeneration, NewGeneration: copy.Generation + 1,
			OldV:          &VersionRef{LineID: copy.Line, NodeID: copy.Node},
			NewV:          VersionRef{LineID: f.line, NodeID: f.node},
			Thread:        ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
			ExpectedAfter: Expectation{CopyID: copy.CopyID, ExpectedLine: f.line, ExpectedGeneration: copy.Generation + 1, AnchorNode: f.node},
		},
	}, &BindOut{AtUTCns: 30, Generation: copy.Generation + 1})
	page, err := f.workspace.Notifications(ctx, NoticeQuery{})
	requireOK(t, err)
	if !slices.Equal(noticeIDs(page), []string{g.NotificationID, h.NotificationID}) ||
		page.Notices[0].Notice != *g || page.Notices[1].Notice != *h || page.Notices[1].Notice.Generation != copy.Generation {
		t.Fatalf("the queue holds %+v, want the stored notices of the older generations", page.Notices)
	}
	var seen []OutboxItem
	deliver := func(ctx context.Context, item OutboxItem) (DeliveryReceipt, error) {
		seen = append(seen, item)
		return noticeReceipt(item, "q-"+item.NotificationID[:8]), nil
	}
	for range 3 {
		_, err := f.workspace.DeliverNext(ctx, DeliveryRequest{CopyID: "copy-1"}, deliver)
		requireOK(t, err)
	}
	if len(seen) != 2 || seen[0] != *g || seen[1] != *h {
		t.Fatalf("the callback saw %+v, want g then h exactly as stored", seen)
	}
}

// TestFreezeExcludesDelivery checks that a frozen thread, or one whose open
// duty holds an opening conflict, receives no delivery: the callback is not
// entered for that thread, the notices stay pending without a pause, and
// the notice of another thread behind the frozen head does not overtake it.
func TestFreezeExcludesDelivery(t *testing.T) {
	ctx := t.Context()
	newNotices := func(t *testing.T) (*switchFixture, *OutboxItem, *OutboxItem) {
		t.Helper()
		f := newSwitchFixture(t)
		g := queuedNotice(t, f, "op:switch")
		h := secondNotice(t, f, "op:bind-h", ThreadRef{StoreNamespace: "ns", ThreadID: "th-2"})
		return f, g, h
	}
	t.Run("a frozen thread receives nothing and holds the queue", func(t *testing.T) {
		f, g, h := newNotices(t)
		appendRecord(t, f.store, "op:redirect", &RedirectFreezeAsk{
			Project: operationProject, RedirectID: "redirect-1", Obligation: f.obligation,
			HostRunNo: 1, Thread: g.Thread, Owner: f.owner, SourceC: f.state, SourceV: f.base,
			OpeningOp: "op:switch-duty", SaveOp: "op:save", Stage: "W", Frozen: true,
		}, &RedirectFreezeOut{AtUTCns: 40})
		calls := 0
		deliver := func(ctx context.Context, item OutboxItem) (DeliveryReceipt, error) {
			calls++
			return noticeReceipt(item, "q"), nil
		}
		for _, retry := range []bool{false, true} {
			result, err := f.workspace.DeliverNext(ctx, DeliveryRequest{CopyID: "copy-1", RetryPaused: retry}, deliver)
			requireOK(t, err)
			if result.Outcome != DeliveryBlocked || result.Reason != BlockFrozen || !errors.Is(result.Cause, ErrFrozen) ||
				result.Head.Notice.NotificationID != g.NotificationID {
				t.Fatalf("the step returned %+v, want the frozen head to block it", result)
			}
		}
		if calls != 0 {
			t.Fatalf("the thread API was entered %d times for a frozen thread", calls)
		}
		pauses, acks := outboxRecords(t, f)
		if len(pauses) != 0 || len(acks) != 0 {
			t.Fatalf("the log holds %d pauses and %d acknowledgements, want none", len(pauses), len(acks))
		}
		page, err := f.workspace.Notifications(ctx, NoticeQuery{CopyID: "copy-1"})
		requireOK(t, err)
		if !slices.Equal(noticeIDs(page), []string{g.NotificationID, h.NotificationID}) || page.Notices[0].Pause != nil {
			t.Fatalf("the queue holds %+v, want both notices pending without a pause", page.Notices)
		}
	})
	t.Run("an opening conflict of the thread bars the delivery until the duty finishes", func(t *testing.T) {
		f, g, _ := newNotices(t)
		// The duty of the thread is a managed one: it is established and
		// records an opening conflict, and the thread waits for the decision
		// on it.
		appendRecord(t, f.store, "op:conflict-duty", &ObligationOpenAsk{
			Project: operationProject, Obligation: "ob-conflict", Thread: g.Thread, Copy: f.state,
			Version: VersionRef{LineID: f.line, NodeID: f.node}, Owner: f.owner, Mode: "managed",
			ThreadHeadBefore: VersionRef{LineID: f.line, NodeID: f.node},
			PrepareOp:        "op:conflict-prepare", SaveOp: "op:conflict-save", InputPrefix: "hello",
		}, &ObligationOpenOut{AtUTCns: 42, NewRunNos: []uint64{2}, HostRunNo: 2, Node: f.node})
		appendRecord(t, f.store, "op:switch-established", &RunEstablishedAsk{
			Project: operationProject, Obligation: "ob-conflict",
			StartRef: RecordRef{Op: "op:conflict-duty", Step: "obligation_open"}, Witness: "directRequest", KernelRunID: "run-1",
		}, &RunEstablishedOut{AtUTCns: 43})
		parent := f.parentNode(t)
		appendRecord(t, f.store, "op:switch-conflict", &HeadConflictAsk{
			Project: operationProject, Obligation: "ob-conflict", ConflictID: "conflict-1",
			Copy: f.state, OriginalV: f.base, ObservedHead: parent, ScanOp: "op:conflict-duty",
			RetainedImage: &NodeImage{Kind: "existing", NodeID: parent, Tree: nodeTreeHash(t, f.store, parent)},
			Observation: &Observation{
				BaseTree: f.tree, ResultTree: f.tree, ClassificationTree: f.tree,
				Window: ScanWindow{Attempt: 1, StartUTCns: 10, EndUTCns: 11, ElapsedNS: 1},
			},
		}, &HeadConflictOut{AtUTCns: 44})
		calls := 0
		deliver := func(ctx context.Context, item OutboxItem) (DeliveryReceipt, error) {
			calls++
			return noticeReceipt(item, "q"), nil
		}
		result, err := f.workspace.DeliverNext(ctx, DeliveryRequest{CopyID: "copy-1", RetryPaused: true}, deliver)
		requireOK(t, err)
		if result.Outcome != DeliveryBlocked || result.Reason != BlockOpeningConflict || !errors.Is(result.Cause, ErrStartConflict) || calls != 0 {
			t.Fatalf("the step returned %+v after %d calls, want the conflict to block the delivery", result, calls)
		}
		if pauses, _ := outboxRecords(t, f); len(pauses) != 0 {
			t.Fatalf("the log holds %d pauses, want none", len(pauses))
		}
	})
}

// TestOutboxRecordsRefuseForeignFrames checks the two records of the lane
// against the log: a pause with a reason outside the three, a pause or an
// acknowledgement that names a notice other than the head, an
// acknowledgement of a notice that is not confirmed as the returned queue
// record, and a second acknowledgement are all refused, and a refused
// record changes nothing.
func TestOutboxRecordsRefuseForeignFrames(t *testing.T) {
	f := newSwitchFixture(t)
	g := queuedNotice(t, f, "op:switch")
	h := secondNotice(t, f, "op:bind-h", ThreadRef{StoreNamespace: "ns", ThreadID: "th-2"})
	gRef := holderRef(t, f.store, "op:switch:commit", "switch_commit")
	hRef := holderRef(t, f.store, "op:bind-h", "bind")
	pause := func(op string, ref RecordRef, item *OutboxItem, reason string, attempt uint64) error {
		_, _, err := f.store.AppendOperation(t.Context(), op, &OutboxPauseAsk{
			Project: operationProject, NotificationID: item.NotificationID, BindRef: ref,
			Thread: item.Thread, CopyID: item.CopyID, Generation: item.Generation,
			AttemptNo: attempt, Reason: reason, Error: ErrDetail{Code: reason, Phase: "notify"},
		}, &OutboxPauseOut{AtUTCns: 50})
		return err
	}
	ack := func(op string, ref RecordRef, item *OutboxItem, receipt DeliveryReceipt) error {
		_, _, err := f.store.AppendOperation(t.Context(), op, &OutboxAckAsk{
			Project: operationProject, NotificationID: item.NotificationID, BindRef: ref,
			Thread: item.Thread, CopyID: item.CopyID, Generation: item.Generation,
			QueuedID: receipt.QueuedID, SessionRef: receipt.SessionRef,
		}, &OutboxAckOut{AtUTCns: 51})
		return err
	}
	if err := pause("op:pause-reason", gRef, g, "offline", 1); err == nil {
		t.Fatal("a pause with a reason outside the three landed")
	}
	if err := pause("op:pause-attempt", gRef, g, PauseConfirmationFailed, 0); err == nil {
		t.Fatal("a pause with the attempt zero landed")
	}
	if err := pause("op:pause-other", gRef, h, PauseConfirmationFailed, 1); err == nil {
		t.Fatal("a pause naming another notice than its frame landed")
	}
	if err := ack("op:ack-late", hRef, h, noticeReceipt(*h, "q-h")); err == nil {
		t.Fatal("the acknowledgement of the notice behind the head landed")
	}
	foreign := noticeReceipt(*g, "q-g")
	foreign.SessionRef.Kind = "tool_call"
	if err := ack("op:ack-foreign", gRef, g, foreign); err == nil {
		t.Fatal("an acknowledgement of a record that is not the queued input landed")
	}
	if err := ack("op:ack-first", gRef, g, noticeReceipt(*g, "q-g")); err != nil {
		t.Fatalf("the acknowledgement of the head was refused: %v", err)
	}
	if err := ack("op:ack-again", gRef, g, noticeReceipt(*g, "q-g")); err == nil {
		t.Fatal("a second acknowledgement of the same notice landed")
	}
	if err := pause("op:pause-acked", gRef, g, PauseConfirmationFailed, 1); err == nil {
		t.Fatal("a pause of an acknowledged notice landed")
	}
	if pauses, acks := outboxRecords(t, f); len(pauses) != 0 || len(acks) != 1 {
		t.Fatalf("the log holds %d pauses and %d acknowledgements, want 0 and 1", len(pauses), len(acks))
	}
	page, err := f.workspace.Notifications(t.Context(), NoticeQuery{CopyID: "copy-1"})
	requireOK(t, err)
	if !slices.Equal(noticeIDs(page), []string{h.NotificationID}) {
		t.Fatalf("the queue holds %+v, want h alone", page.Notices)
	}
}

// TestNotificationTextBoundedAt187Bytes checks the renderer of the notice
// against its bounds: the largest facts render to exactly 187 UTF-8 bytes,
// a value that does not fit six digits is refused and never truncated, and
// a count past the bound of a uint32 is refused.
func TestNotificationTextBoundedAt187Bytes(t *testing.T) {
	if maxSwitchNoticeBytes != 187 {
		t.Fatalf("the bound of the notice is %d bytes, want 187", maxSwitchNoticeBytes)
	}
	largest := OutboxItem{
		OperationID: "op:switch", TemplateVersion: switchNoticeTemplate,
		Generation: noticeCodeMax, OldLine: LineID(noticeCodeMax), NewLine: LineID(noticeCodeMax),
		TargetNode: NodeID(noticeCodeMax), ChangedCount: math.MaxUint32,
	}
	text, err := RenderSwitchNotice(operationProject, noticeCodeMax, largest)
	requireOK(t, err)
	if len(text) != maxSwitchNoticeBytes {
		t.Fatalf("the largest notice renders to %d bytes, want exactly the bound of %d", len(text), maxSwitchNoticeBytes)
	}
	if want := "，变更 4294967295 项。"; len(text) < len(want) || text[len(text)-len(want):] != want {
		t.Fatalf("the largest notice is %q, want the decimal count of a uint32", text)
	}
	overflow := largest
	overflow.Generation = noticeCodeMax + 1
	if _, err := RenderSwitchNotice(operationProject, 1, overflow); !errors.Is(err, ErrShortIDExhausted) {
		t.Fatalf("a generation past six digits rendered as %v, want a refusal", err)
	}
	overflow = largest
	overflow.ChangedCount = math.MaxUint32 + 1
	if _, err := RenderSwitchNotice(operationProject, 1, overflow); !errors.Is(err, ErrOutputLimit) {
		t.Fatalf("a count past a uint32 rendered as %v, want a refusal", err)
	}
	overflow = largest
	overflow.TemplateVersion = 2
	if _, err := RenderSwitchNotice(operationProject, 1, overflow); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("a notice of another template version rendered as %v, want a refusal", err)
	}
}

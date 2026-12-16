package host

// The tests of the notice delivery of the session.
//
// The fixture is the real surface: a real repository, a real copy bound to
// two threads, a real session store and the real kernel enqueue. The tests
// below cover the order of the deliveries across the two threads of one
// copy, the freeze that excludes every interface call for its thread, the
// pause of a queue record that was not confirmed, the budget refusal that
// is reported on its own, the exact record the confirmation hands to the
// sync, the record behind a checkpoint, the returned identifier and the
// single logical record of a retried delivery.

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/store"
)

// proofStore wraps the durable store of a session: it records the records
// the confirmation synced and can refuse the sync.
type proofStore struct {
	DurableStore

	// synced holds the records SyncThreadRecord was asked to confirm.
	synced []store.Record

	// syncErr makes SyncThreadRecord fail with this error after the file
	// sync, as a directory chain that cannot be synced would.
	syncErr error
}

func (p *proofStore) SyncThreadRecord(ctx context.Context, thread string, rec store.Record) error {
	if p.syncErr != nil {
		return p.syncErr
	}
	if err := p.DurableStore.SyncThreadRecord(ctx, thread, rec); err != nil {
		return err
	}
	p.synced = append(p.synced, rec)
	return nil
}

// enqueueCall is one call that reached the kernel enqueue.
type enqueueCall struct {
	thread, key, text string
}

// noticeFixture is a run fixture whose copy carries two pending notices:
// g of generation 2 for the first thread and h of generation 3 for the
// second one, each stored in the bind frame that queued it.
type noticeFixture struct {
	*runFixture

	// handle is a second handle on the repository of the fixture.
	handle *fileversion.Store

	// g and h are the two pending notices.
	g, h fileversion.OutboxItem

	// calls records the enqueue calls of the fixture, in order.
	calls []enqueueCall
}

// newNoticeFixture builds the fixture with the agent options the caller
// hands in.
func newNoticeFixture(t *testing.T, options ...agent.Option) *noticeFixture {
	t.Helper()
	f := newRunFixtureWith(t, options...)
	handle, err := fileversion.Open(t.Context(), f.repo)
	if err != nil {
		t.Fatalf("fileversion.Open: %v", err)
	}
	t.Cleanup(func() { _ = handle.Close() })
	n := &noticeFixture{runFixture: f, handle: handle}
	registration := f.session.registration
	first := fileversion.VersionRef{LineID: f.line, NodeID: f.node}
	dev := qaCommitNode(t, t.Context(), handle, "notice:dev-node", fileversion.NodeRequest{
		NewLine: "dev", Parent: f.node,
		Changes: []fileversion.Change{{Path: "b.txt", Src: fileversion.Source{Data: []byte("bee")}}},
	})
	second := fileversion.VersionRef{LineID: dev.Line, NodeID: dev.ID}
	th1 := fileversion.ThreadRef{StoreNamespace: f.owned.Namespace, ThreadID: "th-1"}
	th2 := fileversion.ThreadRef{StoreNamespace: f.owned.Namespace, ThreadID: "th-2"}
	n.g = queueNotice(t, f.session, handle, registration, "notice:g", th1, first, second, 2)
	n.h = queueNotice(t, f.session, handle, registration, "notice:h", th2, second, first, 3)
	previous := enqueueInput
	enqueueInput = func(ctx context.Context, a *agent.Agent, thread, key, text string) (agent.QueuedInputID, error) {
		n.calls = append(n.calls, enqueueCall{thread: thread, key: key, text: text})
		return previous(ctx, a, thread, key, text)
	}
	t.Cleanup(func() { enqueueInput = previous })
	return n
}

// queueNotice appends the bind that moves the copy of the session to a
// version on another line and queues a notice for a thread in the same
// frame, and returns the notice.
func queueNotice(t *testing.T, s *Session, handle *fileversion.Store, registration fileversion.Registration,
	op string, thread fileversion.ThreadRef, from, to fileversion.VersionRef, generation uint64) fileversion.OutboxItem {
	t.Helper()
	notice := fileversion.OutboxItem{
		NotificationID: string(fileversion.ChildOperationID(fileversion.OperationID(op), "ui-notice", 0)),
		OperationID:    fileversion.OperationID(op), Thread: thread, CopyID: s.copyID,
		Generation: generation, OldLine: from.LineID, NewLine: to.LineID, TargetNode: to.NodeID,
		ChangedCount: 1, TemplateVersion: 1, IdempotencyKey: noticeKey(s.project, thread, string(fileversion.ChildOperationID(fileversion.OperationID(op), "ui-notice", 0))),
	}
	text, err := fileversion.RenderSwitchNotice(s.project, 1, notice)
	if err != nil {
		t.Fatalf("RenderSwitchNotice: %v", err)
	}
	notice.ExactText = text
	oldGeneration := generation - 1
	qaAppend(t, t.Context(), handle, op, &fileversion.BindAsk{
		Project: s.project,
		Effect: fileversion.BindEffect{
			Reason: fileversion.BindCauseLineSwitch, CopyID: s.copyID,
			OldR: &registration, NewR: registration,
			OldGeneration: &oldGeneration, NewGeneration: generation,
			OldV: &from, NewV: to, Thread: thread,
			ExpectedAfter: fileversion.Expectation{CopyID: s.copyID, ExpectedLine: to.LineID, ExpectedGeneration: generation, AnchorNode: to.NodeID},
			Outbox:        &notice,
		},
	}, &fileversion.BindOut{AtUTCns: 50, Generation: generation})
	return notice
}

// noticeKey derives the idempotency key of a notice the way the lane does:
// "fv1:" and the hex SHA-256 of the length-prefixed project, namespace,
// thread and notification identifiers.
func noticeKey(project string, thread fileversion.ThreadRef, notificationID string) string {
	digest := sha256.New()
	for _, part := range []string{project, thread.StoreNamespace, thread.ThreadID, notificationID} {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(part)))
		digest.Write(length[:])
		digest.Write([]byte(part))
	}
	return "fv1:" + hex.EncodeToString(digest.Sum(nil))
}

// freezeThread records an open duty of the first thread and freezes it
// under a redirect.
func (n *noticeFixture) freezeThread(t *testing.T) {
	t.Helper()
	s := n.session
	thread := fileversion.ThreadRef{StoreNamespace: n.owned.Namespace, ThreadID: "th-1"}
	qaAppend(t, t.Context(), n.handle, "notice:duty", &fileversion.ObligationOpenAsk{
		Project: s.project, Obligation: "ob-notice", Thread: thread,
		Copy:             fileversion.CopyState{CopyID: s.copyID, RegistrationID: s.registration.RegistrationID, Generation: 3},
		Version:          fileversion.VersionRef{LineID: n.line, NodeID: n.node},
		Owner:            fileversion.Owner{HolderID: n.session.holderID, ClaimEpoch: 1},
		Mode:             "managed",
		ThreadHeadBefore: fileversion.VersionRef{LineID: n.line, NodeID: n.node},
		PrepareOp:        "notice:prepare", SaveOp: "notice:save", InputPrefix: "hello",
	}, &fileversion.ObligationOpenOut{AtUTCns: 60, NewRunNos: []uint64{1}, HostRunNo: 1, Node: n.node})
	qaAppend(t, t.Context(), n.handle, "notice:freeze", &fileversion.RedirectFreezeAsk{
		Project: s.project, RedirectID: "redirect-notice", Obligation: "ob-notice", HostRunNo: 1,
		Thread: thread, Owner: fileversion.Owner{HolderID: n.session.holderID, ClaimEpoch: 1},
		SourceC:   fileversion.CopyState{CopyID: s.copyID, RegistrationID: s.registration.RegistrationID, Generation: 3},
		SourceV:   fileversion.VersionRef{LineID: n.line, NodeID: n.node},
		OpeningOp: "notice:duty", SaveOp: "notice:save", Stage: "W", Frozen: true,
	}, &fileversion.RedirectFreezeOut{AtUTCns: 61})
}

// pending lists the notification IDs the ledger waits on.
func (n *noticeFixture) pending(t *testing.T) []string {
	t.Helper()
	status, err := n.session.Status(t.Context())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	return status.Notifications
}

// sameIDs reports whether the ledger waits on exactly these notifications;
// the ledger lists them sorted, so the comparison is order-free.
func sameIDs(got []string, want ...string) bool {
	slices.Sort(got)
	slices.Sort(want)
	return slices.Equal(got, want)
}

// threadsOf lists the threads of the enqueue calls so far.
func (n *noticeFixture) threadsOf() []string {
	var out []string
	for _, call := range n.calls {
		out = append(out, call.thread)
	}
	return out
}

// TestCopyOutboxTwoThreadsFreezeFailureAndBudget checks the queue of one
// copy with notices for two threads: the deliveries follow the
// generations and not the threads, a frozen thread receives no interface
// call and holds the notice of the other thread behind it, a queue record
// that is not confirmed pauses the queue on the same head, and a budget
// refusal is reported as an admission failure and never as a sync failure.
func TestCopyOutboxTwoThreadsFreezeFailureAndBudget(t *testing.T) {
	ctx := t.Context()
	t.Run("two threads receive their notices in generation order", func(t *testing.T) {
		n := newNoticeFixture(t)
		if !sameIDs(n.pending(t), n.g.NotificationID, n.h.NotificationID) {
			t.Fatalf("the ledger waits on %v, want g then h", n.pending(t))
		}
		proof := &proofStore{DurableStore: n.session.store.Store}
		n.session.store.Store = proof
		report, err := n.session.DeliverPending(ctx)
		if err != nil {
			t.Fatalf("DeliverPending: %v", err)
		}
		if report.Blocked != nil || len(report.Delivered) != 2 {
			t.Fatalf("the report holds %+v, want two deliveries and no block", report)
		}
		first, second := report.Delivered[0], report.Delivered[1]
		if first.NotificationID != n.g.NotificationID || first.Thread.ThreadID != "th-1" || first.Generation != 2 ||
			second.NotificationID != n.h.NotificationID || second.Thread.ThreadID != "th-2" || second.Generation != 3 {
			t.Fatalf("the deliveries are %+v and %+v, want g for th-1 then h for th-2", first, second)
		}
		for _, fact := range report.Delivered {
			if !fact.SwitchCommitted || !fact.QueueRecordDurable || fact.ConsumedIntoHistory ||
				fact.SessionRef.Kind != store.KindInputQueued || fact.SessionRef.Schema != 2 || fact.SessionRef.RecordID != fact.QueuedID {
				t.Fatalf("the facts of %q are %+v, want the switch committed, the record durable and nothing consumed",
					fact.NotificationID, fact)
			}
		}
		if !slices.Equal(n.threadsOf(), []string{"th-1", "th-2"}) ||
			n.calls[0].key != n.g.IdempotencyKey || n.calls[0].text != n.g.ExactText ||
			n.calls[1].key != n.h.IdempotencyKey || n.calls[1].text != n.h.ExactText {
			t.Fatalf("the enqueue calls are %+v, want the stored keys and bytes of g and h", n.calls)
		}
		// The confirmation handed the actual records to the sync, and the
		// references hash their raw payloads.
		if len(proof.synced) != 2 {
			t.Fatalf("%d records were synced, want 2", len(proof.synced))
		}
		for i, fact := range report.Delivered {
			record := proof.synced[i]
			sum := sha256.Sum256(record.Payload)
			if record.ID != fact.QueuedID || record.Kind != store.KindInputQueued || uint64(record.Seq) != fact.SessionRef.Seq ||
				hex.EncodeToString(sum[:]) != fact.SessionRef.PayloadSHA256 || fact.SessionRef.Thread != fact.Thread {
				t.Fatalf("the synced record %+v does not match the reference %+v", record, fact.SessionRef)
			}
		}
		// Each thread holds exactly one queue record, and the ledger waits
		// on nothing.
		for _, fact := range report.Delivered {
			records, err := n.session.store.Store.History(ctx, fact.Thread.ThreadID, 0)
			if err != nil {
				t.Fatalf("History: %v", err)
			}
			queued := 0
			for _, record := range records {
				if record.Kind == store.KindInputQueued {
					queued++
				}
			}
			if queued != 1 {
				t.Fatalf("thread %q holds %d queue records, want one", fact.Thread.ThreadID, queued)
			}
		}
		if pending := n.pending(t); len(pending) != 0 {
			t.Fatalf("the ledger still waits on %v", pending)
		}
	})
	t.Run("a frozen thread receives no interface call and holds the queue", func(t *testing.T) {
		n := newNoticeFixture(t)
		n.freezeThread(t)
		for name, drain := range map[string]func(context.Context) (DeliveryReport, error){
			"DeliverPending": n.session.DeliverPending, "RetryNotifications": n.session.RetryNotifications,
		} {
			report, err := drain(ctx)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if len(n.calls) != 0 || report.Blocked == nil || report.Blocked.Reason != fileversion.BlockFrozen ||
				!errors.Is(report.Blocked.Cause, fileversion.ErrFrozen) || report.Blocked.NotificationID != n.g.NotificationID {
				t.Fatalf("%s made %d calls and reported %+v, want no call and the frozen head", name, len(n.calls), report.Blocked)
			}
		}
		if !sameIDs(n.pending(t), n.g.NotificationID, n.h.NotificationID) {
			t.Fatalf("the ledger waits on %v, want both notices", n.pending(t))
		}
	})
	t.Run("a queue record that is not confirmed pauses the queue on the same head", func(t *testing.T) {
		n := newNoticeFixture(t)
		proof := &proofStore{DurableStore: n.session.store.Store, syncErr: errors.New("sync dir: input/output error")}
		n.session.store.Store = proof
		report, err := n.session.DeliverPending(ctx)
		if err != nil {
			t.Fatalf("DeliverPending: %v", err)
		}
		if !slices.Equal(n.threadsOf(), []string{"th-1"}) || report.Blocked == nil || len(report.Delivered) != 0 {
			t.Fatalf("the drain made %v and reported %+v, want one call for th-1 and a block", n.threadsOf(), report)
		}
		blocked := report.Blocked
		if blocked.Reason != fileversion.PauseConfirmationFailed || !errors.Is(blocked.Cause, ErrThreadRecordUnconfirmed) ||
			!strings.Contains(blocked.Cause.Error(), noticeMessageUnconfirmed) || blocked.Pause == nil || blocked.Pause.AttemptNo != 1 {
			t.Fatalf("the block is %+v, want the unconfirmed queue record of g", blocked)
		}
		// The plain drain does not reach the paused head again; the retry
		// reaches the same head and pauses it a second time.
		again, err := n.session.DeliverPending(ctx)
		if err != nil {
			t.Fatalf("DeliverPending: %v", err)
		}
		retried, err := n.session.RetryNotifications(ctx)
		if err != nil {
			t.Fatalf("RetryNotifications: %v", err)
		}
		if !slices.Equal(n.threadsOf(), []string{"th-1", "th-1"}) || again.Blocked.Reason != fileversion.BlockPaused ||
			!errors.Is(again.Blocked.Cause, fileversion.ErrNotificationPaused) || retried.Blocked.Pause.AttemptNo != 2 {
			t.Fatalf("the drains made %v and reported %+v and %+v, want the paused head alone", n.threadsOf(), again.Blocked, retried.Blocked)
		}
	})
	t.Run("a budget refusal is an admission failure on its own", func(t *testing.T) {
		// A window of 64 tokens leaves the notice of about 120 runes past
		// the admission bound of the thread.
		n := newNoticeFixture(t, agent.WithContextWindowTokens(64))
		report, err := n.session.DeliverPending(ctx)
		if err != nil {
			t.Fatalf("DeliverPending: %v", err)
		}
		if !slices.Equal(n.threadsOf(), []string{"th-1"}) || report.Blocked == nil {
			t.Fatalf("the drain made %v and reported %+v, want one call and a block", n.threadsOf(), report)
		}
		blocked := report.Blocked
		if blocked.Reason != fileversion.PauseBudgetRefused || !errors.Is(blocked.Admission, agent.ErrInputTooLarge) ||
			errors.Is(blocked.Cause, ErrThreadRecordUnconfirmed) || strings.Contains(blocked.Cause.Error(), noticeMessageUnconfirmed) {
			t.Fatalf("the block is %+v, want the budget refusal of g reported as an admission failure", blocked)
		}
		if !sameIDs(n.pending(t), n.g.NotificationID, n.h.NotificationID) {
			t.Fatalf("the ledger waits on %v, want both notices", n.pending(t))
		}
	})
}

// TestDeliveryUsesReturnedIDNotReconstructed checks that the confirmation
// looks up the identifier the enqueue returned and never one it rebuilds
// from the key: a thread whose queue record carries another identifier is
// confirmed through that identifier alone.
func TestDeliveryUsesReturnedIDNotReconstructed(t *testing.T) {
	ctx := t.Context()
	n := newNoticeFixture(t)
	// The thread already holds the queue record of g under an identifier
	// of its own; the enqueue returns that identifier.
	payload, err := json.Marshal(struct {
		Input string `json:"input"`
	}{Input: n.g.ExactText})
	if err != nil {
		t.Fatal(err)
	}
	head, err := n.session.store.Store.Latest(ctx, "th-1")
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	const returned = "q-returned-by-the-kernel"
	if _, err := n.session.store.Store.Append(ctx, "th-1", head.Head, store.Record{
		Kind: store.KindInputQueued, Schema: store.SchemaV2, ID: returned, Payload: payload,
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	previous := enqueueInput
	enqueueInput = func(ctx context.Context, a *agent.Agent, thread, key, text string) (agent.QueuedInputID, error) {
		n.calls = append(n.calls, enqueueCall{thread: thread, key: key, text: text})
		return agent.QueuedInputID(returned), nil
	}
	t.Cleanup(func() { enqueueInput = previous })
	report, err := n.session.DeliverPending(ctx)
	if err != nil {
		t.Fatalf("DeliverPending: %v", err)
	}
	if len(n.calls) != 2 || len(report.Delivered) != 1 || report.Blocked == nil || report.Blocked.Reason != fileversion.PauseConfirmationFailed {
		t.Fatalf("the drain made %v and reported %+v, want g delivered through the returned ID and h unconfirmed", n.calls, report)
	}
	fact := report.Delivered[0]
	if fact.NotificationID != n.g.NotificationID || fact.QueuedID != returned || fact.SessionRef.RecordID != returned || fact.SessionRef.Seq != uint64(head.Head) {
		t.Fatalf("the delivery is %+v, want the record %q at seq %d", fact, returned, head.Head)
	}
	if !sameIDs(n.pending(t), n.h.NotificationID) {
		t.Fatalf("the ledger waits on %v, want h alone", n.pending(t))
	}
}

// TestNoticeBeforeCheckpointConfirmedOnce checks the confirmation against
// the whole log of the thread: a queue record a checkpoint hides is still
// found by its returned identifier, a drain that consumed it does not turn
// the consumed record into the confirmation, a second delivery of the same
// notice is a second call and never a second logical record, a changed text
// is refused, and every call uses the key the frame stored.
func TestNoticeBeforeCheckpointConfirmedOnce(t *testing.T) {
	ctx := t.Context()
	n := newNoticeFixture(t)
	proof := &proofStore{DurableStore: n.session.store.Store}
	n.session.store.Store = proof
	report, err := n.session.DeliverPending(ctx)
	if err != nil {
		t.Fatalf("DeliverPending: %v", err)
	}
	if len(report.Delivered) != 2 || len(proof.synced) != 2 {
		t.Fatalf("the drain delivered %+v and synced %d records, want two and two", report.Delivered, len(proof.synced))
	}
	g := report.Delivered[0]
	thread := n.g.Thread
	// A checkpoint lands after the queue record of g: the tail of the
	// thread no longer shows it.
	head, err := n.session.store.Store.Latest(ctx, thread.ThreadID)
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	if _, err := n.session.store.Store.Append(ctx, thread.ThreadID, head.Head, store.Record{
		Kind: store.KindCheckpoint, Schema: store.SchemaV1, ID: "cp-notice", Payload: json.RawMessage(`{"history":[]}`),
	}); err != nil {
		t.Fatalf("Append the checkpoint: %v", err)
	}
	tail, err := n.session.store.Store.Latest(ctx, thread.ThreadID)
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	for _, record := range tail.Tail {
		if record.ID == g.QueuedID {
			t.Fatal("the tail of the thread still shows the queue record")
		}
	}
	// The crash between the confirmation and the acknowledgement costs a
	// second call; the record is still the one record of the thread.
	receipt, err := n.session.deliverNotice(ctx, n.g)
	if err != nil {
		t.Fatalf("deliverNotice again: %v", err)
	}
	if receipt.QueuedID != g.QueuedID || receipt.SessionRef != g.SessionRef || len(n.calls) != 3 {
		t.Fatalf("the second delivery returned %+v after %d calls, want the same record and a second call", receipt, len(n.calls))
	}
	// A drain of the thread consumed the record; the confirmation still
	// names the queue record and never the consumed one.
	consumed, err := json.Marshal(map[string][]map[string]string{
		"inputs": {{"id": g.QueuedID, "input": n.g.ExactText}},
	})
	if err != nil {
		t.Fatal(err)
	}
	head, err = n.session.store.Store.Latest(ctx, thread.ThreadID)
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	if _, err := n.session.store.Store.Append(ctx, thread.ThreadID, head.Head, store.Record{
		Kind: store.KindInputConsumed, Schema: store.SchemaV2, ID: "consumed-notice", Payload: consumed,
	}); err != nil {
		t.Fatalf("Append the consumption: %v", err)
	}
	receipt, err = n.session.deliverNotice(ctx, n.g)
	if err != nil {
		t.Fatalf("deliverNotice after the consumption: %v", err)
	}
	if receipt.SessionRef.Kind != store.KindInputQueued || receipt.SessionRef.Seq != g.SessionRef.Seq || receipt.SessionRef.RecordID != g.QueuedID {
		t.Fatalf("the confirmation after the consumption is %+v, want the queue record of g", receipt.SessionRef)
	}
	if taken, err := consumedIntoHistory(ctx, n.session.store.Store, thread.ThreadID, g.QueuedID); err != nil || !taken {
		t.Fatalf("the record counts as consumed: %v, %v", taken, err)
	}
	records, err := n.session.store.Store.History(ctx, thread.ThreadID, 0)
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	queued := 0
	for _, record := range records {
		if record.Kind == store.KindInputQueued && record.ID == g.QueuedID {
			queued++
		}
	}
	if queued != 1 || len(n.calls) != 4 {
		t.Fatalf("the thread holds %d queue records of g after %d calls, want one after four", queued, len(n.calls))
	}
	// A changed text is refused, and every call used the stored key.
	if _, err := confirmQueuedRecord(ctx, n.session.store.Store, thread, g.QueuedID, n.g.ExactText+" "); !errors.Is(err, ErrThreadRecordUnconfirmed) {
		t.Fatalf("a changed text confirmed as %v, want a refusal", err)
	}
	for _, call := range n.calls {
		if call.thread == thread.ThreadID && call.key != n.g.IdempotencyKey {
			t.Fatalf("the call used the key %q, want the stored key %q", call.key, n.g.IdempotencyKey)
		}
	}
	// The queue of the copy is empty: the acknowledged notice is delivered
	// once and no later drain reaches the thread again.
	report, err = n.session.DeliverPending(ctx)
	if err != nil {
		t.Fatalf("DeliverPending: %v", err)
	}
	if len(report.Delivered) != 0 || report.Blocked != nil || len(n.calls) != 4 {
		t.Fatalf("the drain delivered %+v with the block %+v after %d calls, want an empty queue", report.Delivered, report.Blocked, len(n.calls))
	}
}

// TestDeliveryRefusesANoticeUnderAnotherNamespace is the reviewer's input
// for O3: a notice whose thread lives in another session store namespace is
// the head of the queue of the copy. The drain makes no interface call,
// writes nothing into the store the session owns, acknowledges nothing and
// reports the head as blocked; the notice behind it stays behind it. The
// callback itself refuses such a notice before it touches the store.
func TestDeliveryRefusesANoticeUnderAnotherNamespace(t *testing.T) {
	ctx := t.Context()
	n := newRunFixture(t)
	s := n.session
	handle, err := fileversion.Open(ctx, n.repo)
	if err != nil {
		t.Fatalf("fileversion.Open: %v", err)
	}
	t.Cleanup(func() { _ = handle.Close() })
	v := fileversion.VersionRef{LineID: n.line, NodeID: n.node}
	dev := qaCommitNode(t, ctx, handle, "gate:dev", fileversion.NodeRequest{
		NewLine: "dev", Parent: n.node, Changes: []fileversion.Change{{Path: "z", Src: fileversion.Source{Data: []byte("zz")}}},
	})
	next := fileversion.VersionRef{LineID: dev.Line, NodeID: dev.ID}
	foreign := fileversion.ThreadRef{StoreNamespace: "foreign", ThreadID: "th-1"}
	g := queueNotice(t, s, handle, s.registration, "gate:other", foreign, v, next, 2)
	h := queueNotice(t, s, handle, s.registration, "gate:own", fileversion.ThreadRef{StoreNamespace: s.store.Namespace, ThreadID: "th-2"}, next, v, 3)
	calls := 0
	previous := enqueueInput
	enqueueInput = func(ctx context.Context, a *agent.Agent, thread, key, text string) (agent.QueuedInputID, error) {
		calls++
		return previous(ctx, a, thread, key, text)
	}
	t.Cleanup(func() { enqueueInput = previous })
	report, err := s.DeliverPending(ctx)
	if err != nil {
		t.Fatalf("DeliverPending: %v", err)
	}
	retried, err := s.RetryNotifications(ctx)
	if err != nil {
		t.Fatalf("RetryNotifications: %v", err)
	}
	queuedHere := queuedRecords(t, s.store.Store, "th-1")
	status, err := s.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	for _, drain := range []DeliveryReport{report, retried} {
		if len(drain.Delivered) != 0 || drain.Blocked == nil || drain.Blocked.NotificationID != g.NotificationID ||
			drain.Blocked.Reason != fileversion.BlockForeignNamespace || !errors.Is(drain.Blocked.Cause, fileversion.ErrNoticeNamespace) ||
			drain.Blocked.Pause != nil {
			t.Fatalf("the drain delivered %+v and blocked %+v, want the foreign head blocked without a pause", drain.Delivered, drain.Blocked)
		}
	}
	if calls != 0 || queuedHere != 0 ||
		!sameIDs(status.Notifications, g.NotificationID, h.NotificationID) {
		t.Fatalf("the drains made %d calls and queued %d records into the owned store under th-1; pending=%v",
			calls, queuedHere, status.Notifications)
	}
	// The callback refuses the notice of another namespace before it
	// reaches the kernel, whatever path calls it.
	if _, err := s.deliverNotice(ctx, g); !errors.Is(err, fileversion.ErrNoticeNamespace) || calls != 0 {
		t.Fatalf("the callback returned %v after %d calls for a notice of another namespace", err, calls)
	}
}

// queuedRecords counts the input_queued records of a thread of a store.
func queuedRecords(t *testing.T, durable DurableStore, thread string) int {
	t.Helper()
	records, err := durable.History(t.Context(), thread, 0)
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	count := 0
	for _, record := range records {
		if record.Kind == store.KindInputQueued {
			count++
		}
	}
	return count
}

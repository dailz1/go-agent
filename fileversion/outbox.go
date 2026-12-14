package fileversion

// The notification outbox.
//
// A notice is queued inside the binding frame that caused it (Bind.outbox)
// and never on its own: the pending queue of a copy is the set of notices
// whose frames are in the log and whose acknowledgement is not, ordered by
// generation, with at most one notice per generation. There is no separate
// notification store.
//
// Delivery is one step at a time under the project lock. The step selects
// the head of the queue of the copy, checks the freeze and the opening
// conflict of the thread the notice names, runs the delivery callback with
// the destination, the key and the bytes the frame stored, and appends and
// syncs the acknowledgement or the pause before it returns. The callback
// runs under the project lock and never reenters this package. The lock is
// never held while a copy lock is waited for: the step takes no copy lock.

import (
	"context"
	"errors"
	"fmt"
)

// The reasons of an outbox pause.
const (
	// PauseBudgetRefused: the admission budget of the thread refused the
	// notice. The budget is reported on its own and waits for a correction.
	PauseBudgetRefused = "budgetRefused"

	// PauseEnqueueUncertain: the enqueue call failed without a verdict, so
	// the input may or may not have landed.
	PauseEnqueueUncertain = "enqueueUncertain"

	// PauseConfirmationFailed: the queue record was not found as the exact
	// input_queued record, or its durability was not confirmed.
	PauseConfirmationFailed = "confirmationFailed"
)

// noticeQueuedKind and noticeQueuedSchema name the session record an
// acknowledgement confirms: the input_queued record of schema 2 the kernel
// writes for an enqueued input.
const (
	noticeQueuedKind   = "input_queued"
	noticeQueuedSchema = 2
)

// The purposes of the child operation IDs of the lane.
const (
	noticeAckPurpose   = "ui-notice-ack"
	noticePausePurpose = "ui-notice-pause"
)

var (
	// ErrNotificationPaused is returned when the head of a queue is paused
	// and the step did not ask to retry it.
	ErrNotificationPaused = errors.New("fileversion: notification delivery paused")

	// ErrNotificationBudgetRefused is wrapped by a delivery callback whose
	// enqueue the admission budget refused; the step pauses the head with
	// PauseBudgetRefused.
	ErrNotificationBudgetRefused = errors.New("fileversion: notice refused by the admission budget")

	// ErrNotificationEnqueueUncertain is wrapped by a delivery callback
	// whose enqueue failed without a verdict; the step pauses the head with
	// PauseEnqueueUncertain.
	ErrNotificationEnqueueUncertain = errors.New("fileversion: notice enqueue inconclusive")

	// ErrNoticeNamespace is returned when the head of a queue names a thread
	// of a session store namespace the request does not serve.
	ErrNoticeNamespace = errors.New("fileversion: notice names another session store namespace")
)

// NoticePause is the pause that holds one notice.
type NoticePause struct {
	// Ref identifies the outbox_pause record.
	Ref RecordRef

	// AttemptNo is the delivery attempt that paused.
	AttemptNo uint64

	// Reason is one of the three pause reasons.
	Reason string

	// Error is the bounded diagnostic of the attempt.
	Error ErrDetail
}

// NoticeState is the durable delivery state of one notice.
type NoticeState struct {
	// Notice is the notice as its frame stores it: the original destination,
	// key and bytes.
	Notice OutboxItem

	// BindRef identifies the frame that queued the notice.
	BindRef RecordRef

	// Pause is the pause that holds the notice, nil while none does.
	Pause *NoticePause
}

// NoticeQuery selects the notices to list.
type NoticeQuery struct {
	// CopyID names the copy whose queue is listed. Empty lists every copy.
	CopyID string
}

// NoticePage is one listing of pending notices.
type NoticePage struct {
	// Notices are the pending notices, in copy and generation order.
	Notices []NoticeState
}

// Notifications lists the durable pending notices of the log.
//
// The listing states what the log holds: a notice is listed from its frame
// until its acknowledgement lands, with the pause that holds it when one
// does. It never states that the model received anything; consumption into
// the history of the thread is a fact of the session store.
func (w *Workspace) Notifications(ctx context.Context, q NoticeQuery) (NoticePage, error) {
	var page NoticePage
	err := w.withProject(ctx, func(idx *index) error {
		page.Notices = idx.outboxStateOf().pending(q.CopyID)
		return nil
	})
	if err != nil {
		return NoticePage{}, err
	}
	return page, nil
}

// DeliveryFunc delivers one notice into its thread. It receives the notice
// as its frame stores it: the destination, the operation, the generation,
// the idempotency key and the exact bytes. It returns the receipt of the
// queue record only after that record was confirmed durable.
//
// The lane reads the class of a failure from the error it wraps: an error
// matching ErrNotificationBudgetRefused is a budget refusal, one matching
// ErrNotificationEnqueueUncertain an enqueue without a verdict, and every
// other error a failed confirmation. The callback runs under the project
// lock and must not reenter this package.
type DeliveryFunc func(ctx context.Context, notice OutboxItem) (DeliveryReceipt, error)

// DeliveryReceipt is the exact-record receipt of one delivered notice.
type DeliveryReceipt struct {
	// QueuedID is the identifier the enqueue returned.
	QueuedID string

	// SessionRef identifies the confirmed input_queued record.
	SessionRef SessionRef
}

// DeliveryRequest selects the queue one delivery step works on.
type DeliveryRequest struct {
	// CopyID names the copy whose queue is delivered.
	CopyID string

	// Namespace is the session store namespace the callback serves. A head
	// whose thread lives in another namespace blocks the step before the
	// thread API is entered: the destination of a notice is resolved as it
	// was stored, never replaced by the store at hand.
	Namespace string

	// RetryPaused allows a paused head to be attempted again. Without it a
	// paused head blocks the step and every notice behind it.
	RetryPaused bool
}

// The outcomes of one delivery step.
const (
	// DeliveryEmpty: the copy has no pending notice.
	DeliveryEmpty = "empty"

	// DeliveryDone: the head was delivered, confirmed and acknowledged.
	DeliveryDone = "delivered"

	// DeliveryPaused: the delivery of the head failed and its pause landed.
	DeliveryPaused = "paused"

	// DeliveryBlocked: the head is paused, frozen or held by an opening
	// conflict; nothing was written and the thread API was not entered.
	DeliveryBlocked = "blocked"
)

// The reasons of a blocked step.
const (
	// BlockPaused: the head is paused and the step did not ask to retry it.
	BlockPaused = "paused"

	// BlockFrozen: the thread of the head is frozen; the freeze is a wait,
	// not an interface call.
	BlockFrozen = "frozen"

	// BlockOpeningConflict: an open duty of the thread holds a recorded
	// opening conflict.
	BlockOpeningConflict = "openingConflict"

	// BlockForeignNamespace: the thread of the head lives in a session store
	// namespace other than the one the request serves.
	BlockForeignNamespace = "foreignNamespace"
)

// DeliveryResult is what one delivery step did.
type DeliveryResult struct {
	// Outcome is one of the Delivery outcomes.
	Outcome string

	// Head is the notice the step selected, nil when the queue is empty.
	Head *NoticeState

	// Reason qualifies a pause with the pause reason and a block with one
	// of the Block reasons.
	Reason string

	// Cause is the delivery error of a pause, or the refusal of a block.
	Cause error

	// Pause is the pause the step wrote, nil when it wrote none.
	Pause *NoticePause

	// Receipt is the receipt of the delivery, set when the outcome is
	// DeliveryDone.
	Receipt DeliveryReceipt
}

// DeliverNext delivers the head of the queue of a copy.
//
// The step runs under the project lock, from the inspection of the freeze
// to the acknowledgement. The head is the pending notice of the copy with
// the lowest generation; a generation without a notice is a gap and no
// obstacle. Its destination, key and bytes are the ones its frame stored:
// nothing is recomputed from the binding of today, so a notice of an older
// generation stays the historical fact it is while the copy has moved on.
//
// A paused head blocks the step unless the request asks to retry it; a
// frozen thread, one whose open duty holds an opening conflict, or one of
// a session store namespace the request does not serve blocks the step
// without entering the thread API. In both cases the head and every later
// notice stay untouched.
//
// The callback then delivers the head. On success the step appends and
// syncs the acknowledgement and only then is the head removed. On failure
// it appends and syncs the pause; when the pause itself cannot be written
// the error is returned and the pending head still holds the queue, so
// nothing overtakes it. A crash between the confirmation and the
// acknowledgement costs a second call on the next step, never a second
// logical record: the key of the notice is the one the frame stored.
func (w *Workspace) DeliverNext(ctx context.Context, req DeliveryRequest, deliver DeliveryFunc) (DeliveryResult, error) {
	if req.CopyID == "" {
		return DeliveryResult{}, fmt.Errorf("fileversion: the delivery names no copy: %w", ErrInvalid)
	}
	if req.Namespace == "" {
		return DeliveryResult{}, fmt.Errorf("fileversion: the delivery names no session store namespace: %w", ErrInvalid)
	}
	if deliver == nil {
		return DeliveryResult{}, fmt.Errorf("fileversion: the delivery names no callback: %w", ErrInvalid)
	}
	var result DeliveryResult
	err := w.withProject(ctx, func(idx *index) error {
		state := idx.outboxStateOf()
		head, ok := state.head(req.CopyID)
		if !ok {
			result = DeliveryResult{Outcome: DeliveryEmpty}
			return nil
		}
		result = DeliveryResult{Outcome: DeliveryBlocked, Head: &head}
		switch {
		case head.Pause != nil && !req.RetryPaused:
			result.Reason = BlockPaused
			result.Cause = fmt.Errorf("fileversion: the notice %q is paused (%s): %w",
				head.Notice.NotificationID, head.Pause.Reason, ErrNotificationPaused)
			return nil
		case head.Notice.Thread.StoreNamespace != req.Namespace:
			result.Reason = BlockForeignNamespace
			result.Cause = fmt.Errorf("fileversion: the notice %q names the thread %q of the namespace %q, not the namespace %q the delivery serves: %w",
				head.Notice.NotificationID, head.Notice.Thread.ThreadID, head.Notice.Thread.StoreNamespace, req.Namespace, ErrNoticeNamespace)
			return nil
		case switchThreadFrozen(idx, head.Notice.Thread):
			result.Reason = BlockFrozen
			result.Cause = fmt.Errorf("fileversion: the thread %q of the notice %q is frozen: %w",
				head.Notice.Thread.ThreadID, head.Notice.NotificationID, ErrFrozen)
			return nil
		case openingConflictBars(idx, head.Notice.Thread):
			result.Reason = BlockOpeningConflict
			result.Cause = fmt.Errorf("fileversion: an opening conflict of the thread %q bars the notice %q: %w",
				head.Notice.Thread.ThreadID, head.Notice.NotificationID, ErrStartConflict)
			return nil
		}
		receipt, err := deliver(ctx, head.Notice)
		if err == nil {
			err = checkQueuedConfirmation(head.Notice, receipt.QueuedID, receipt.SessionRef)
			if err != nil {
				err = fmt.Errorf("fileversion: the receipt of the notice %q: %w", head.Notice.NotificationID, err)
			}
		}
		if err != nil {
			pause, perr := w.pauseHead(idx, head, pauseReasonOf(err), err)
			if perr != nil {
				return perr
			}
			result = DeliveryResult{Outcome: DeliveryPaused, Head: &head, Reason: pause.Reason, Cause: err, Pause: pause}
			return nil
		}
		if err := w.acknowledgeHead(idx, head, receipt); err != nil {
			return err
		}
		result = DeliveryResult{Outcome: DeliveryDone, Head: &head, Receipt: receipt}
		return nil
	})
	if err != nil {
		return DeliveryResult{}, err
	}
	return result, nil
}

// pauseReasonOf reads the pause reason from the class of a delivery error.
func pauseReasonOf(err error) string {
	switch {
	case errors.Is(err, ErrNotificationBudgetRefused):
		return PauseBudgetRefused
	case errors.Is(err, ErrNotificationEnqueueUncertain):
		return PauseEnqueueUncertain
	default:
		return PauseConfirmationFailed
	}
}

// pauseHead appends and syncs the pause of one failed attempt. The attempt
// number follows the attempts the notice already holds, so the step after a
// crash never reuses the operation ID of an earlier attempt.
func (w *Workspace) pauseHead(idx *index, head NoticeState, reason string, cause error) (*NoticePause, error) {
	attempt := idx.outboxStateOf().attempts(head.Notice.NotificationID) + 1
	op := ChildOperationID(head.Notice.OperationID, noticePausePurpose, attempt)
	detail := ErrDetail{Code: reason, Phase: "notify", BoundedDetail: boundDetail(cause.Error())}
	ask := &OutboxPauseAsk{
		Project: w.project, NotificationID: head.Notice.NotificationID, BindRef: head.BindRef,
		Thread: head.Notice.Thread, CopyID: head.Notice.CopyID, Generation: head.Notice.Generation,
		AttemptNo: attempt, Reason: reason, Error: detail,
	}
	if err := w.store.appendRecord(op, "outbox_pause", ask, &OutboxPauseOut{AtUTCns: timeNow().UnixNano()}); err != nil {
		return nil, fmt.Errorf("fileversion: pause the notice %q: %w", head.Notice.NotificationID, err)
	}
	stored := idx.receipts[receiptKey{string(op), "outbox_pause"}]
	return &NoticePause{Ref: RecordRef{Seq: stored.seq, Op: string(op), Step: "outbox_pause"},
		AttemptNo: attempt, Reason: reason, Error: detail}, nil
}

// acknowledgeHead appends and syncs the acknowledgement of the head. The
// acknowledgement removes the head and its pause and releases only the pins
// the notice held under its own holder key.
func (w *Workspace) acknowledgeHead(idx *index, head NoticeState, receipt DeliveryReceipt) error {
	op := ChildOperationID(head.Notice.OperationID, noticeAckPurpose, 0)
	ask := &OutboxAckAsk{
		Project: w.project, NotificationID: head.Notice.NotificationID, BindRef: head.BindRef,
		Thread: head.Notice.Thread, CopyID: head.Notice.CopyID, Generation: head.Notice.Generation,
		QueuedID: receipt.QueuedID, SessionRef: receipt.SessionRef,
	}
	if err := w.store.appendRecord(op, "outbox_ack", ask, &OutboxAckOut{AtUTCns: timeNow().UnixNano()}); err != nil {
		return fmt.Errorf("fileversion: acknowledge the notice %q: %w", head.Notice.NotificationID, err)
	}
	return nil
}

// openingConflictBars reports whether an open duty of the thread holds a
// recorded opening conflict: the thread then waits for the decision on that
// conflict and nothing is delivered to it.
func openingConflictBars(idx *index, thread ThreadRef) bool {
	for id, duty := range idx.ext.obligations {
		if duty.Finished || duty.Thread != thread {
			continue
		}
		if _, _, has := latestOpeningConflict(idx, ObligationID(id)); has {
			return true
		}
	}
	return false
}

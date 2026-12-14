package host

// The delivery of the notice queue of the session.
//
// The queue belongs to the copy the session drives and is ordered by
// generation; its head is the only notice a step delivers, and a step
// never reaches past a head that is paused, frozen or held by an opening
// conflict. The host supplies the delivery: it enqueues the bytes the
// frame stored under the key the frame stored, finds the record the
// enqueue returned in the whole log of the thread, confirms that record
// durable and hands the receipt to the lane, which acknowledges the notice
// before the head is removed. The callback runs under the project lock of
// the version layer and never reenters it.
//
// The report separates the facts: the switch is committed, the queue
// record is durable, and the record is consumed into the history of the
// thread or is not yet. Consumption precedes the request of a model, so
// no report ever says that the model read the notice.

import (
	"context"
	"errors"
	"fmt"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
)

// enqueueInput is the kernel seam of the delivery: the idempotent enqueue
// of one input on a durable thread. A test observes the calls that reach a
// thread and substitutes the identifier the kernel returns.
var enqueueInput = func(ctx context.Context, a *agent.Agent, thread, key, text string) (agent.QueuedInputID, error) {
	return a.EnqueueInputWithID(ctx, thread, key, text)
}

// noticeMessageUnconfirmed is the report of a pause for a queue record that
// was not confirmed durable.
const noticeMessageUnconfirmed = "通知入队未确认落盘"

// DeliveredNotice is one notice whose queue record was confirmed and
// acknowledged.
type DeliveredNotice struct {
	// NotificationID names the notice.
	NotificationID string

	// Generation is the generation of the copy the notice states.
	Generation uint64

	// Thread is the thread the notice entered.
	Thread fileversion.ThreadRef

	// Text is the notice as the thread received it.
	Text string

	// SwitchCommitted reports that the frame that queued the notice, the
	// switch, is in the ledger.
	SwitchCommitted bool

	// QueueRecordDurable reports that the input_queued record was confirmed
	// through SyncThreadRecord and that the acknowledgement landed.
	QueueRecordDurable bool

	// ConsumedIntoHistory reports that a drain of the thread took the record
	// into its history. It is read from the log after the delivery.
	ConsumedIntoHistory bool

	// QueuedID is the identifier the enqueue returned.
	QueuedID string

	// SessionRef identifies the confirmed input_queued record.
	SessionRef fileversion.SessionRef
}

// BlockedNotice is the head that stopped a drain.
type BlockedNotice struct {
	// NotificationID names the head.
	NotificationID string

	// Generation is the generation of the copy the notice states.
	Generation uint64

	// Thread is the thread the notice names.
	Thread fileversion.ThreadRef

	// Reason is a pause reason when the drain paused the head itself, or
	// "paused", "frozen", "openingConflict" or "foreignNamespace" when the
	// head blocked it.
	Reason string

	// Cause is the delivery failure of the pause, or the refusal of the
	// block.
	Cause error

	// Admission is the admission refusal of the kernel when the head was
	// paused for its budget: errors.Is(err, agent.ErrInputTooLarge) holds.
	// It is reported on its own and is never relabeled as a sync failure.
	Admission error

	// Pause is the pause record the drain wrote, or the one it found.
	Pause *fileversion.NoticePause
}

// DeliveryReport is the outcome of one drain of the notice queue.
type DeliveryReport struct {
	// Delivered are the notices the drain delivered, in delivery order.
	Delivered []DeliveredNotice

	// Blocked is the head that stopped the drain, nil when the queue
	// drained.
	Blocked *BlockedNotice
}

// DeliverPending drains the notice queue of the copy of the session in
// generation order until the queue is empty or the first head that blocks:
// a paused head, a frozen thread or an opening conflict.
func (s *Session) DeliverPending(ctx context.Context) (DeliveryReport, error) {
	return s.drainNotices(ctx, false)
}

// RetryNotifications resumes the queue after an explicit retry request: a
// paused head is attempted again, and the drain goes on until the queue is
// empty or a head blocks it.
func (s *Session) RetryNotifications(ctx context.Context) (DeliveryReport, error) {
	return s.drainNotices(ctx, true)
}

// drainNotices runs the delivery steps of one drain. Each step runs under
// the lock of the session, so the version layer never sees two calls of
// this host at the same time; the callback runs inside the step and
// touches the session store alone.
func (s *Session) drainNotices(ctx context.Context, retryPaused bool) (DeliveryReport, error) {
	if err := s.checkOpen(); err != nil {
		return DeliveryReport{}, err
	}
	var report DeliveryReport
	for {
		var step fileversion.DeliveryResult
		err := s.withProject(func() error {
			var err error
			step, err = s.workspace.DeliverNext(ctx,
				fileversion.DeliveryRequest{CopyID: s.copyID, Namespace: s.store.Namespace, RetryPaused: retryPaused}, s.deliverNotice)
			return err
		})
		if err != nil {
			return report, err
		}
		if step.Head == nil {
			return report, nil
		}
		head := step.Head.Notice
		if step.Outcome == fileversion.DeliveryDone {
			consumed, err := consumedIntoHistory(ctx, s.store.Store, head.Thread.ThreadID, step.Receipt.QueuedID)
			if err != nil {
				return report, fmt.Errorf("fileversion/host: read the history of thread %q: %w", head.Thread.ThreadID, err)
			}
			report.Delivered = append(report.Delivered, DeliveredNotice{
				NotificationID: head.NotificationID, Generation: head.Generation, Thread: head.Thread, Text: head.ExactText,
				SwitchCommitted: true, QueueRecordDurable: true, ConsumedIntoHistory: consumed,
				QueuedID: step.Receipt.QueuedID, SessionRef: step.Receipt.SessionRef,
			})
			continue
		}
		pause := step.Pause
		if pause == nil {
			pause = step.Head.Pause
		}
		blocked := &BlockedNotice{
			NotificationID: head.NotificationID, Generation: head.Generation, Thread: head.Thread,
			Reason: step.Reason, Cause: step.Cause, Pause: pause,
		}
		if step.Reason == fileversion.PauseBudgetRefused {
			blocked.Admission = step.Cause
		}
		report.Blocked = blocked
		return report, nil
	}
}

// deliverNotice is the delivery callback of the session: it enqueues the
// stored bytes under the stored key, then finds the record the enqueue
// returned and confirms it durable.
//
// The notice must name a thread of the session store the session owns: a
// notice of another namespace is refused before the store at hand is
// touched, because a record of this store would never confirm a notice
// that was stored for another. The lane blocks such a head before the
// callback runs; the check here holds for a caller that reaches the
// callback on another path.
//
// A refusal of the admission budget keeps the kernel's error and carries
// the budget class of the lane. Every other failure of the enqueue ended
// without a verdict and carries the uncertain class. A failure after the
// enqueue, a missing or mismatched record or a failed sync, is an
// unconfirmed queue record.
func (s *Session) deliverNotice(ctx context.Context, notice fileversion.OutboxItem) (fileversion.DeliveryReceipt, error) {
	if notice.Thread.StoreNamespace != s.store.Namespace {
		return fileversion.DeliveryReceipt{}, fmt.Errorf("fileversion/host: the notice names the thread %q of the namespace %q, the session owns %q: %w",
			notice.Thread.ThreadID, notice.Thread.StoreNamespace, s.store.Namespace, fileversion.ErrNoticeNamespace)
	}
	queued, err := enqueueInput(ctx, s.managed, notice.Thread.ThreadID, notice.IdempotencyKey, notice.ExactText)
	if err != nil {
		if errors.Is(err, agent.ErrInputTooLarge) {
			return fileversion.DeliveryReceipt{}, &budgetRefusal{cause: err}
		}
		return fileversion.DeliveryReceipt{}, &uncertainEnqueue{cause: err}
	}
	ref, err := confirmQueuedRecord(ctx, s.store.Store, notice.Thread, string(queued), notice.ExactText)
	if err != nil {
		return fileversion.DeliveryReceipt{}, fmt.Errorf("%s: %w", noticeMessageUnconfirmed, err)
	}
	return fileversion.DeliveryReceipt{QueuedID: string(queued), SessionRef: ref}, nil
}

// budgetRefusal is the admission refusal of a notice. The pause class of
// the lane and the kernel's own refusal are both discoverable through it.
type budgetRefusal struct {
	cause error
}

func (e *budgetRefusal) Error() string {
	return "fileversion/host: the admission budget of the thread refused the notice: " + e.cause.Error()
}

// Unwrap returns the pause class of the lane and the refusal of the kernel.
func (e *budgetRefusal) Unwrap() []error {
	return []error{fileversion.ErrNotificationBudgetRefused, e.cause}
}

// uncertainEnqueue is an enqueue that ended without a verdict.
type uncertainEnqueue struct {
	cause error
}

func (e *uncertainEnqueue) Error() string {
	return "fileversion/host: the enqueue of the notice ended without a verdict: " + e.cause.Error()
}

// Unwrap returns the pause class of the lane and the failure of the enqueue.
func (e *uncertainEnqueue) Unwrap() []error {
	return []error{fileversion.ErrNotificationEnqueueUncertain, e.cause}
}

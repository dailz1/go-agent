package fileversion

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
)

// The outbox lane holds the delivery state of a notification. A
// notification itself is embedded in the binding frame that queued it
// (a bind record or the binding of a switch_commit record); there is no
// separate record for a queued notification. The two records of the lane
// are the pause of one failed delivery attempt and the acknowledgement of
// one confirmed delivery.

// outboxRecordPlanners maps the kinds of the outbox lane to their
// validation.
var outboxRecordPlanners = map[string]operationPlanner{
	"outbox_pause": planOperation((*index).planOutboxPause),
	"outbox_ack":   planOperation((*index).planOutboxAck),
}

// noticeFrame is one frame that queued a notice.
type noticeFrame struct {
	ref  RecordRef
	seq  uint64
	item OutboxItem
}

// noticePauseState is one outbox_pause record of a notification.
type noticePauseState struct {
	ref     RecordRef
	attempt uint64
	reason  string
	detail  ErrDetail
}

// outboxState is the delivery state the log holds: the frames that queued
// a notice, the pauses and the acknowledgements. The frames are in log
// order and the pauses of one notification are in log order too.
type outboxState struct {
	frames []noticeFrame
	pauses map[string][]noticePauseState
	acked  map[string]RecordRef
}

// outboxStateOf folds the delivery state from the receipts alone.
func (idx *index) outboxStateOf() outboxState {
	state := outboxState{pauses: map[string][]noticePauseState{}, acked: map[string]RecordRef{}}
	for key, stored := range idx.receipts {
		ref := RecordRef{Seq: stored.seq, Op: key.op, Step: key.step}
		switch stored.kind {
		case "bind":
			var ask BindAsk
			if err := decodeCanonicalShape(stored.ask, &ask); err != nil || ask.Effect.Outbox == nil {
				continue
			}
			state.frames = append(state.frames, noticeFrame{ref: ref, seq: stored.seq, item: *ask.Effect.Outbox})
		case "switch_commit":
			var ask SwitchCommitAsk
			if err := decodeCanonicalShape(stored.ask, &ask); err != nil || ask.Bind.Outbox == nil {
				continue
			}
			state.frames = append(state.frames, noticeFrame{ref: ref, seq: stored.seq, item: *ask.Bind.Outbox})
		case "outbox_pause":
			var ask OutboxPauseAsk
			if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
				continue
			}
			state.pauses[ask.NotificationID] = append(state.pauses[ask.NotificationID], noticePauseState{
				ref: ref, attempt: ask.AttemptNo, reason: ask.Reason, detail: ask.Error,
			})
		case "outbox_ack":
			var ask OutboxAckAsk
			if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
				continue
			}
			state.acked[ask.NotificationID] = ref
		}
	}
	slices.SortFunc(state.frames, func(a, b noticeFrame) int { return cmp.Compare(a.seq, b.seq) })
	for id, pauses := range state.pauses {
		slices.SortFunc(pauses, func(a, b noticePauseState) int { return cmp.Compare(a.ref.Seq, b.ref.Seq) })
		state.pauses[id] = pauses
	}
	return state
}

// pending lists the notices of a copy that wait for their delivery, in
// generation order. An empty copy ID lists the queues of every copy, each
// in generation order and the copies in copy-ID order. A notice waits from
// its frame until its acknowledgement; the latest pause recorded for it is
// the pause that holds it.
func (s outboxState) pending(copyID string) []NoticeState {
	var out []NoticeState
	for _, frame := range s.frames {
		if _, done := s.acked[frame.item.NotificationID]; done {
			continue
		}
		if copyID != "" && frame.item.CopyID != copyID {
			continue
		}
		state := NoticeState{Notice: frame.item, BindRef: frame.ref}
		if pauses := s.pauses[frame.item.NotificationID]; len(pauses) > 0 {
			last := pauses[len(pauses)-1]
			state.Pause = &NoticePause{Ref: last.ref, AttemptNo: last.attempt, Reason: last.reason, Error: last.detail}
		}
		out = append(out, state)
	}
	// The frames are in log order, so equal generations keep that order.
	slices.SortStableFunc(out, func(a, b NoticeState) int {
		if c := strings.Compare(a.Notice.CopyID, b.Notice.CopyID); c != 0 {
			return c
		}
		return cmp.Compare(a.Notice.Generation, b.Notice.Generation)
	})
	return out
}

// head returns the first pending notice of a copy, the one every delivery
// step selects and no later notice may overtake.
func (s outboxState) head(copyID string) (NoticeState, bool) {
	pending := s.pending(copyID)
	if len(pending) == 0 {
		return NoticeState{}, false
	}
	return pending[0], true
}

// attempts reports how many delivery attempts of a notification paused.
func (s outboxState) attempts(notificationID string) uint64 {
	return uint64(len(s.pauses[notificationID]))
}

// noticeFrameOf resolves the frame a reference names and returns the
// notice it queued.
func (idx *index) noticeFrameOf(ref RecordRef) (noticeFrame, error) {
	info, err := idx.resolveRef(ref)
	if err != nil {
		return noticeFrame{}, err
	}
	stored, ok := idx.receipts[receiptKey{ref.Op, ref.Step}]
	if !ok {
		return noticeFrame{}, fmt.Errorf("reference to operation %q step %q is unknown", ref.Op, ref.Step)
	}
	var item *OutboxItem
	switch info.Kind {
	case "bind":
		var ask BindAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			return noticeFrame{}, err
		}
		item = ask.Effect.Outbox
	case "switch_commit":
		var ask SwitchCommitAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			return noticeFrame{}, err
		}
		item = ask.Bind.Outbox
	default:
		return noticeFrame{}, fmt.Errorf("the notification owner is a %s record", info.Kind)
	}
	if item == nil {
		return noticeFrame{}, fmt.Errorf("the %s record queued no notice", info.Kind)
	}
	return noticeFrame{ref: RecordRef{Seq: stored.seq, Op: ref.Op, Step: ref.Step}, seq: stored.seq, item: *item}, nil
}

// noticeNamedBy checks that a record of the lane names the notice its
// frame queued: the identifier, the thread, the copy and the generation.
func noticeNamedBy(frame noticeFrame, notificationID string, thread ThreadRef, copyID string, generation uint64) error {
	item := frame.item
	if item.NotificationID != notificationID || item.Thread != thread || item.CopyID != copyID || item.Generation != generation {
		return fmt.Errorf("the record names the notice %q of copy %q at generation %d for thread %q, "+
			"while its frame queued the notice %q of copy %q at generation %d for thread %q",
			notificationID, copyID, generation, thread.ThreadID,
			item.NotificationID, item.CopyID, item.Generation, item.Thread.ThreadID)
	}
	return nil
}

// checkQueuedConfirmation checks that a receipt confirms the queue record
// of a notice: the identifier the enqueue returned, and an input_queued
// record of schema 2 whose record ID is that identifier, in the thread the
// notice names. The payload digest is the host's statement about the bytes
// it confirmed; the lane only requires that it is stated.
func checkQueuedConfirmation(item OutboxItem, queuedID string, ref SessionRef) error {
	if queuedID == "" || ref.RecordID == "" || ref.PayloadSHA256 == "" {
		return fmt.Errorf("the confirmation names no queue record")
	}
	if ref.Thread != item.Thread || ref.RecordID != queuedID ||
		ref.Kind != noticeQueuedKind || ref.Schema != noticeQueuedSchema {
		return fmt.Errorf("the confirmation names the %s record %q of schema %d in thread %q, "+
			"not the returned queue record %q of the notice in thread %q",
			ref.Kind, ref.RecordID, ref.Schema, ref.Thread.ThreadID, queuedID, item.Thread.ThreadID)
	}
	return nil
}

// planOutboxPause records why the delivery of the head of a copy's queue
// stopped. The pause names the notice its frame queued, the reason is one
// of the three pause reasons and the attempt number follows the attempts
// already recorded, so a retried step never reuses the operation ID of an
// earlier attempt. It changes no state and never clears a pending notice.
func (idx *index) planOutboxPause(_ record, ask *OutboxPauseAsk, _ *OutboxPauseOut) (recordRefs, func(), error) {
	frame, err := idx.noticeFrameOf(ask.BindRef)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if err := noticeNamedBy(frame, ask.NotificationID, ask.Thread, ask.CopyID, ask.Generation); err != nil {
		return recordRefs{}, nil, err
	}
	switch ask.Reason {
	case PauseBudgetRefused, PauseEnqueueUncertain, PauseConfirmationFailed:
	default:
		return recordRefs{}, nil, fmt.Errorf("the pause reason %q is not one of the three pause reasons", ask.Reason)
	}
	state := idx.outboxStateOf()
	head, ok := state.head(frame.item.CopyID)
	if !ok || head.Notice.NotificationID != frame.item.NotificationID {
		return recordRefs{}, nil, fmt.Errorf("the pause does not name the head of the queue of copy %q", frame.item.CopyID)
	}
	if recorded := state.attempts(ask.NotificationID); ask.AttemptNo <= recorded {
		return recordRefs{}, nil, fmt.Errorf("the pause attempt %d does not follow the %d attempts already recorded",
			ask.AttemptNo, recorded)
	}
	return recordRefs{}, func() {}, nil
}

// planOutboxAck acknowledges one delivery. The acknowledgement names the
// notice its frame queued, the identifier the enqueue returned and the
// exact confirmed input_queued record, and the notice must be the head of
// its copy's queue. It removes only this head and its pause: the pins the
// notice held under its own holder key are released and nothing else.
func (idx *index) planOutboxAck(_ record, ask *OutboxAckAsk, _ *OutboxAckOut) (recordRefs, func(), error) {
	frame, err := idx.noticeFrameOf(ask.BindRef)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if err := noticeNamedBy(frame, ask.NotificationID, ask.Thread, ask.CopyID, ask.Generation); err != nil {
		return recordRefs{}, nil, err
	}
	if err := checkQueuedConfirmation(frame.item, ask.QueuedID, ask.SessionRef); err != nil {
		return recordRefs{}, nil, err
	}
	state := idx.outboxStateOf()
	if _, done := state.acked[ask.NotificationID]; done {
		return recordRefs{}, nil, fmt.Errorf("the notice %q is acknowledged already", ask.NotificationID)
	}
	head, ok := state.head(frame.item.CopyID)
	if !ok || head.Notice.NotificationID != frame.item.NotificationID {
		return recordRefs{}, nil, fmt.Errorf("the acknowledgement does not name the head of the queue of copy %q", frame.item.CopyID)
	}
	return recordRefs{}, func() {
		key := outboxHolderKey(ask.NotificationID)
		idx.ext.releaseRefsUnder(key)
		// The holder key goes with its pins: the ledger lists the pending
		// notices by the holder keys the frames registered.
		delete(idx.ext.holderKeys, key)
	}, nil
}

// outboxHolderKey is the holder key of the pins one notification holds.
func outboxHolderKey(notificationID string) string {
	return "outbox:" + notificationID
}

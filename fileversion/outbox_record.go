package fileversion

import "fmt"

// The outbox lane holds the delivery state of a notification. A
// notification itself is embedded in the binding record; there is no
// separate record for a queued notification.

// outboxRecordPlanners maps the kinds of the outbox lane to their
// validation.
var outboxRecordPlanners = map[string]operationPlanner{
	"outbox_pause": planOperation((*index).planOutboxPause),
	"outbox_ack":   planOperation((*index).planOutboxAck),
}

// planOutboxPause records why a delivery stopped. It changes no state and
// never clears a pending notification.
func (idx *index) planOutboxPause(_ record, ask *OutboxPauseAsk, _ *OutboxPauseOut) (recordRefs, func(), error) {
	bind, err := idx.resolveRef(ask.BindRef)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if bind.Kind != "bind" {
		return recordRefs{}, nil, fmt.Errorf("the notification owner is a %s record", bind.Kind)
	}
	if ask.NotificationID == "" {
		return recordRefs{}, nil, fmt.Errorf("the pause names no notification")
	}
	if ask.Reason == "" {
		return recordRefs{}, nil, fmt.Errorf("the pause names no reason")
	}
	return recordRefs{}, func() {}, nil
}

// planOutboxAck acknowledges one delivery. It removes the pause and the
// extra pins the notification held.
func (idx *index) planOutboxAck(_ record, ask *OutboxAckAsk, _ *OutboxAckOut) (recordRefs, func(), error) {
	if _, err := idx.resolveRef(ask.BindRef); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.NotificationID == "" || ask.QueuedID == "" {
		return recordRefs{}, nil, fmt.Errorf("the acknowledgement is incomplete")
	}
	return recordRefs{}, func() {
		idx.ext.releaseRefsUnder(outboxHolderKey(ask.NotificationID))
	}, nil
}

// outboxHolderKey is the holder key of the pins one notification holds.
func outboxHolderKey(notificationID string) string {
	return "outbox:" + notificationID
}

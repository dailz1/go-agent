package host

// The types of the managed entry points of a session.
//
// The request and result types name what the entry points carry. The
// switch lane, the redirect lane and the outbox lane fill them in; the
// checks that hold for every managed entry point are in the session
// itself.

import "github.com/dailz1/go-agent/fileversion"

// SessionStatus is the committed status of a session.
type SessionStatus struct {
	// Namespace is the session store namespace the session borrows.
	Namespace string

	// Thread is the durable thread the session serves.
	Thread string

	// Project is the control project of the session.
	Project string

	// Copy is the physical copy the session drives.
	Copy string

	// Generation is the generation the copy is at.
	Generation uint64

	// Line is the line the copy shows.
	Line fileversion.LineID

	// Registration is the durable identity of the physical root.
	Registration fileversion.Registration

	// Closed reports whether the session is closed.
	Closed bool

	// Obligations are the outstanding obligations of the ledger.
	Obligations []fileversion.ObligationSummary

	// Conflicts are the open start conflicts of the ledger.
	Conflicts []fileversion.ConflictSummary

	// Pending are the operations that need a recovery.
	Pending []fileversion.PendingSummary

	// Notifications are the notifications that wait for their delivery.
	Notifications []string
}

// RedirectRequest is one request to cancel the current run of a thread and
// to move the thread to another version.
type RedirectRequest struct {
	// Thread names the durable thread the redirect belongs to.
	Thread string

	// Target is the version the thread is moved to.
	Target fileversion.VersionRef

	// Reason is the bounded reason of the redirect.
	Reason string
}

// ConflictDecision is one decision about a recorded start conflict.
type ConflictDecision struct {
	// Thread names the durable thread the conflict belongs to.
	Thread string

	// ConflictID names the recorded conflict.
	ConflictID string

	// Choice is one of the three permitted choices.
	Choice string
}

// OperationStatus is the state of one recorded operation.
type OperationStatus struct {
	// ID names the operation.
	ID fileversion.OperationID

	// Kind names the record kind of the operation.
	Kind string

	// Done reports whether the operation reached a terminal state.
	Done bool

	// Err is the failure of the operation, if it failed.
	Err error
}

// RecoveryReport is what a recovery found and what it still needs.
type RecoveryReport struct {
	// Recovered names the operations the recovery settled.
	Recovered []string

	// Decisions names the decisions the recovery still needs.
	Decisions []string
}

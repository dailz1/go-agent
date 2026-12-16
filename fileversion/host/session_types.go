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
//
// The decision restates the conflict as the owner saw it in the status
// of the session: the conflict, the copy and generation, the original
// version and the observed head. The selection is the exact one the
// decision authorizes; a changed selection is a new decision that names
// the one it supersedes, and Expected is the decision the caller believes
// the conflict holds, so a retry that arrives after the state moved on
// authorizes nothing.
type ConflictDecision struct {
	// Thread names the durable thread the conflict belongs to.
	Thread string

	// ConflictID names the recorded conflict.
	ConflictID string

	// Choice is one of the three permitted choices: adoptObserved,
	// returnOriginal or newDirectory.
	Choice string

	// Operation is the host-issued operation ID the decision is recorded
	// under.
	Operation fileversion.OperationID

	// DecisionID is the immutable identifier of the decision.
	DecisionID string

	// Copy is the copy, its root and its generation the owner saw.
	Copy fileversion.CopyState

	// OriginalV is the version the run opened at, as the owner saw it.
	OriginalV fileversion.VersionRef

	// ObservedHead is the competing head the owner saw.
	ObservedHead fileversion.NodeID

	// Selection is the exact selection the decision authorizes.
	Selection fileversion.Selection

	// Supersedes names the decision this one replaces, when the selection
	// changed.
	Supersedes string

	// Expected is the decision the caller believes the conflict holds,
	// empty when none was made.
	Expected string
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

	// Text is the rendered fact line of a committed switch or rollback:
	// the same facts the notice of the owner carries and the same format
	// the model reads as its tool result.
	Text string
}

// RecoveryReport is what a recovery found and what it still needs.
type RecoveryReport struct {
	// Recovered names the operations the recovery settled.
	Recovered []string

	// Decisions are the decisions the recovery still needs, each with its
	// immutable identifier and the state it restates.
	Decisions []RecoveryDecision

	// Notices are the steps that stay pending under their own lane or wait
	// for a prerequisite: a notification whose delivery is unconfirmed, a
	// program load, a branch or a relocation that resumes through its lane.
	Notices []RecoveryNotice

	// Steps are the steps that remain in prerequisite order, as the lane
	// listed them.
	Steps []fileversion.RecoveryStep

	// Blocking reports that the session stays recovery-only: ordinary work
	// may not start while a step is outstanding.
	Blocking bool
}

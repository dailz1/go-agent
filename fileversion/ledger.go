package fileversion

// The ledger is the folded state of the project ledger: the registered
// copies, the thread expectations, the open obligations, the open start
// conflicts and the operations that still hold references. It is a
// projection of the log, rebuilt from the records alone.

import (
	"sort"
	"strings"
)

// LedgerState is the folded state of the project ledger.
type LedgerState struct {
	// Project is the project the ledger belongs to.
	Project string

	// Open reports whether the capture ledger was initialized.
	Open bool

	// Copies are the registered copies, in copy-ID order.
	Copies []CopySummary

	// Threads are the thread expectations, in namespace and thread order.
	Threads []ThreadSummary

	// Obligations are the open obligations, in obligation-ID order.
	Obligations []ObligationSummary

	// Conflicts are the open start conflicts, in conflict-ID order.
	Conflicts []ConflictSummary

	// Programs are the resident programs, in instance-ID order.
	Programs []ProgramSummary

	// Pending are the operations that need a recovery before ordinary
	// work may start.
	Pending []PendingSummary

	// Notifications are the notifications that wait for their delivery.
	Notifications []string
}

// CopySummary is one registered copy of a root.
type CopySummary struct {
	// CopyID names the copy.
	CopyID string

	// Registration is the root the copy belongs to.
	Registration Registration

	// Generation is the generation the copy is at.
	Generation uint64

	// Line is the line the copy shows.
	Line LineID

	// Node is the node the copy shows.
	Node NodeID

	// Visibility is the visibility of the copy.
	Visibility string

	// Code is the short code of the copy.
	Code uint64
}

// ThreadSummary is one thread expectation of the ledger.
type ThreadSummary struct {
	// Namespace is the session store namespace of the thread.
	Namespace string

	// ThreadID names the thread.
	ThreadID string

	// Expectation is the copy, line and generation the thread expects.
	Expectation Expectation
}

// ObligationSummary is one open obligation of the ledger.
type ObligationSummary struct {
	// Obligation names the duty.
	Obligation ObligationID

	// Op is the operation ID of the record that opened the duty.
	Op OperationID

	// Copy is the copy the duty runs on.
	Copy CopyState

	// Owner is the holder of the seat.
	Owner Owner

	// Thread is the thread the duty belongs to.
	Thread ThreadRef

	// Version is the admitted version of the duty.
	Version VersionRef

	// Mode is what the duty does with the copy.
	Mode string

	// Established reports whether the run of the duty was established.
	Established bool

	// Exited reports whether the run of the duty has exited.
	Exited bool

	// RunNo is the host run number of the duty.
	RunNo uint64
}

// ConflictSummary is one open start conflict of the ledger.
//
// The copy, the original version and the observed head are the facts a
// decision restates; a caller that decides hands back what it saw here.
type ConflictSummary struct {
	// ConflictID names the conflict.
	ConflictID string

	// Obligation is the duty the conflict belongs to.
	Obligation ObligationID

	// Decision is the recorded decision, empty while none was made.
	Decision string

	// Target is the node the conflict holds.
	Target NodeID

	// Copy is the copy and generation the conflict is on.
	Copy CopyState

	// OriginalV is the version the run opened at.
	OriginalV VersionRef

	// ObservedHead is the competing head the opening saw.
	ObservedHead NodeID
}

// PendingSummary is one operation that needs a recovery.
type PendingSummary struct {
	// Kind is the kind of the record that holds the operation open.
	Kind string

	// Op names the operation.
	Op string

	// Seq is the sequence of the record.
	Seq uint64

	// Reason is the bounded reason the holder gives.
	Reason string
}

// ledgerStateOf builds the ledger state from the projection.
func ledgerStateOf(idx *index, project string) LedgerState {
	state := LedgerState{Project: project, Open: idx.ext.projectOpen}
	for _, copy := range idx.ext.copies {
		state.Copies = append(state.Copies, CopySummary{
			CopyID:       copy.CopyID,
			Registration: copy.Registration,
			Generation:   copy.Generation,
			Line:         copy.Line,
			Node:         copy.Node,
			Visibility:   copy.Visibility,
			Code:         copy.Code,
		})
	}
	sort.Slice(state.Copies, func(i, j int) bool {
		return state.Copies[i].CopyID < state.Copies[j].CopyID
	})
	for key, expectation := range idx.ext.threads {
		namespace, thread, _ := strings.Cut(key, "\x00")
		state.Threads = append(state.Threads, ThreadSummary{
			Namespace: namespace, ThreadID: thread, Expectation: expectation,
		})
	}
	sort.Slice(state.Threads, func(i, j int) bool {
		if state.Threads[i].Namespace != state.Threads[j].Namespace {
			return state.Threads[i].Namespace < state.Threads[j].Namespace
		}
		return state.Threads[i].ThreadID < state.Threads[j].ThreadID
	})
	for id, obligation := range idx.ext.obligations {
		if obligation.Finished {
			continue
		}
		state.Obligations = append(state.Obligations, ObligationSummary{
			Obligation:  ObligationID(id),
			Op:          OperationID(obligation.Op),
			Copy:        CopyState{CopyID: obligation.Copy.CopyID, Generation: obligation.Copy.Generation},
			Owner:       obligation.Owner,
			Thread:      obligation.Thread,
			Version:     obligation.Version,
			Mode:        obligation.Mode,
			Established: obligation.Established,
			Exited:      obligation.Exited,
			RunNo:       obligation.RunNo,
		})
	}
	sort.Slice(state.Obligations, func(i, j int) bool {
		return state.Obligations[i].Obligation < state.Obligations[j].Obligation
	})
	for id, conflict := range idx.ext.conflicts {
		state.Conflicts = append(state.Conflicts, ConflictSummary{
			ConflictID: id, Obligation: conflict.Obligation,
			Decision: conflict.Decision, Target: conflict.Target,
			Copy: conflict.Copy, OriginalV: conflict.Original, ObservedHead: conflict.Observed,
		})
	}
	sort.Slice(state.Conflicts, func(i, j int) bool {
		return state.Conflicts[i].ConflictID < state.Conflicts[j].ConflictID
	})
	state.Pending = pendingWorkOf(idx)
	state.Notifications = notificationsOf(idx)
	state.Programs = programSummariesOf(idx)
	return state
}

// pendingWorkOf lists the operations that need a recovery.
//
// The holder of a terminal record keeps the retained state of a finished
// operation, and the holder of an obligation is released together with
// the obligation; neither is pending work. The live duties are the open
// obligations, which the ledger reports on their own.
func pendingWorkOf(idx *index) []PendingSummary {
	var out []PendingSummary
	for _, holder := range idx.pendingHolders() {
		if terminalKindIsTerminal(holder.Kind) || holder.Kind == "obligation_open" {
			continue
		}
		out = append(out, PendingSummary{
			Kind: holder.Kind, Op: holder.Op, Seq: holder.Seq, Reason: holder.Reason,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Op < out[j].Op })
	return out
}

// notificationsOf lists the notifications that wait for their delivery.
//
// A notification is embedded in the binding record that queued it, and its
// pins are held under its own holder key until the delivery is confirmed.
func notificationsOf(idx *index) []string {
	var out []string
	for key := range idx.ext.holderKeys {
		if id, ok := strings.CutPrefix(key, "outbox:"); ok {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

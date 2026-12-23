package fileversion

// The recorded start conflict and the handoff of the current seat.
//
// The opening scan of a run that finds the head of its line moved records
// a head conflict: the ordinary admission of the duty closes, the
// original node and the observed head stay pinned, and nothing executes
// until the user decides. This file is the entry that records that
// decision and the handoff that carries a recorded decision into the lane
// that executes it.
//
// The decision is recorded before anything executes. Only the holder that
// holds the duty decides; the record names the duty, the conflict, the
// copy, the observed head, the selected target and the digest of the
// exact selection it authorizes, and the caller restates what it saw so a
// decision about another state is refused. A repeated decision ID is a
// status query; a changed selection is a new decision that names the one
// it replaces; a request whose expected state no longer holds authorizes
// nothing.
//
// The handoff waits for the exit of the original run, refuses while a
// writer of the copy still holds a credential, and starts exactly one
// child lane: the switch for an adoption or a return, the directory
// branch for a new directory. The child saves and retains the opening
// node without advancing the competing head. A cancelled run that chose a
// new directory first records that the files of its source are finished
// while the directory decision waits: that record allows the physical
// handoff and keeps the logical freeze until the directory completes.
// This entry executes nothing else: it writes no managed file, delivers
// no queue and admits no prompt.

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
)

// The statuses a conflict resolution ends in.
const (
	// ConflictRecorded says this call wrote the decision.
	ConflictRecorded = "recorded"
	// ConflictKnown says the same decision was recorded before; the call
	// wrote nothing.
	ConflictKnown = "known"
	// ConflictSuperseded says the decision was recorded and a later
	// decision replaced it; it authorizes nothing.
	ConflictSuperseded = "superseded"
	// ConflictCompleted says the lane of the decision finished and the
	// conflict closed.
	ConflictCompleted = "completed"
)

// ConflictResolution is one request to record a decision about a
// recorded start conflict.
//
// The request restates the conflict as the caller saw it: the duty, the
// conflict, the copy with its root and generation, the original version
// and the observed head. The record is written only when every one of
// them still holds, so a decision about a state that changed underneath
// the caller is refused instead of recorded.
type ConflictResolution struct {
	// Operation is the host-issued operation ID the decision record is
	// written under. A retry of the operation answers with what it
	// committed.
	Operation OperationID

	// Seat is the live seat of the copy the conflict is on.
	Seat *Seat

	// Owner is the holder that accepts the decision. It must be the
	// holder of the duty: the decision of another holder is refused.
	Owner Owner

	// Obligation names the duty whose opening met the conflict.
	Obligation ObligationID

	// ConflictRef names the head_conflict record. An empty reference
	// lets ConflictID name the latest record that holds it.
	ConflictRef RecordRef

	// ConflictID is the conflict the decision is about.
	ConflictID string

	// Copy is the copy, its root and its generation as the caller saw
	// them.
	Copy CopyState

	// OriginalV is the version the run opened at, as the caller saw it.
	OriginalV VersionRef

	// ObservedHead is the competing head the caller saw.
	ObservedHead NodeID

	// DecisionID is the immutable identifier of this decision.
	DecisionID string

	// Choice is adoptObserved, returnOriginal or newDirectory.
	Choice string

	// Selection is the exact selection the decision authorizes. Its
	// digest goes into the record, and the lane that executes the
	// decision has to name the same selection.
	Selection Selection

	// SupersedesDecisionID names the decision this one replaces, when
	// the selection changed. A changed selection without it is refused.
	SupersedesDecisionID string

	// ExpectedDecision is the decision the caller believes the conflict
	// holds: empty when none was made. A conflict that holds another
	// decision than the caller expected refuses the request, so a retry
	// that arrives after the state moved on authorizes nothing.
	ExpectedDecision string
}

// ConflictResolutionResult is what the ledger says about a decision
// after the call.
type ConflictResolutionResult struct {
	// Ref is the reference of the conflict_decision record.
	Ref RecordRef

	// DecisionID and Choice are the recorded decision.
	DecisionID string
	Choice     string

	// Status says how the call ended: recorded, known, superseded or
	// completed.
	Status string
}

// ResolveStartConflict records one decision about a recorded start
// conflict.
//
// The seat is checked where the record is written: a released seat, a
// read-only seat or a seat of another copy records nothing, and a status
// query needs no seat. Under the project lock the conflict record is
// compared with what the request restates, the latest conflict of the duty
// is the one decided, the holder of the duty is the one deciding, the copy
// is where the conflict saw it, the expected state holds and the selection
// fits the choice. Only then the decision is appended, before any
// execution.
//
// A repeated decision ID reports the recorded decision and writes
// nothing; the same operation with another content is a mismatch. A
// conflict that already closed reports the completed decision.
func (s *Seat) ResolveStartConflict(ctx context.Context, req ConflictResolution) (ConflictResolutionResult, error) {
	w := s.workspace
	if w == nil {
		return ConflictResolutionResult{}, fmt.Errorf("fileversion: the seat holds no workspace: %w", ErrInvalid)
	}
	if !req.Operation.Valid() {
		return ConflictResolutionResult{}, fmt.Errorf("fileversion: the decision names no operation: %w", ErrInvalid)
	}
	if req.ConflictID == "" {
		return ConflictResolutionResult{}, fmt.Errorf("fileversion: the decision names no conflict: %w", ErrInvalid)
	}
	if req.DecisionID == "" {
		return ConflictResolutionResult{}, fmt.Errorf("fileversion: the decision has no decision ID: %w", ErrInvalid)
	}
	switch req.Choice {
	case "adoptObserved", "returnOriginal", "newDirectory":
	default:
		return ConflictResolutionResult{}, fmt.Errorf("fileversion: the conflict choice %q is unknown: %w", req.Choice, ErrInvalid)
	}
	if err := checkSwitchSelectionShape(req.Selection); err != nil {
		return ConflictResolutionResult{}, err
	}
	var result ConflictResolutionResult
	err := w.withProject(ctx, func(idx *index) error {
		ask, known, done, err := checkConflictResolution(idx, w.project, req)
		if err != nil {
			return err
		}
		if done {
			result = known
			return nil
		}
		// The seat is checked where the record is written: a status query
		// reads the ledger and needs no seat, and a released seat, a
		// read-only seat or a seat of another copy records nothing.
		if err := s.checkLive(req.Seat, req.Copy.CopyID); err != nil {
			return err
		}
		out := &ConflictDecisionOut{AtUTCns: timeNow().UnixNano()}
		if _, err := w.appendSwitchRecord(req.Operation, ask, out, nil); err != nil {
			return err
		}
		result = ConflictResolutionResult{
			Ref:        foldedRef(idx, string(req.Operation), "conflict_decision"),
			DecisionID: req.DecisionID,
			Choice:     req.Choice,
			Status:     ConflictRecorded,
		}
		return nil
	})
	return result, err
}

// checkConflictResolution checks a decision against the recorded conflict
// and returns the record to write.
//
// done says the call writes nothing: the decision is already known,
// superseded or completed, and known says which.
func checkConflictResolution(idx *index, project string, req ConflictResolution) (*ConflictDecisionAsk, ConflictResolutionResult, bool, error) {
	var none ConflictResolutionResult
	// A retry of the operation answers with what it committed before any
	// mutable state is read: the same content is the same decision, and
	// another content under the same operation is a mismatch.
	if info, ok := idx.ext.records[recordKey(string(req.Operation), "conflict_decision")]; ok {
		result, err := knownConflictResolution(idx, RecordRef{Seq: info.Seq, Op: string(req.Operation), Step: "conflict_decision"}, req)
		return nil, result, true, err
	}
	// A decision identifier is immutable. An identifier the conflict
	// recorded before is a status query under any operation, whatever
	// expected state or supersession the request names: it reports what
	// became of that decision and writes nothing, so an identifier that was
	// superseded never becomes live again.
	if ref, used := conflictDecisionRef(idx, req.ConflictID, req.DecisionID); used {
		result, err := knownConflictResolution(idx, ref, req)
		return nil, result, true, err
	}
	conflict, ref, err := recordedConflict(idx, req.ConflictRef, req.ConflictID)
	if err != nil {
		return nil, none, false, err
	}
	// The conflict is compared with what the caller saw: the duty, the
	// copy with its root and generation, the original version and the
	// observed head.
	if conflict.Obligation != req.Obligation {
		return nil, none, false, fmt.Errorf("fileversion: the conflict %q belongs to the duty %q, the decision names %q: %w",
			req.ConflictID, conflict.Obligation, req.Obligation, ErrInvalid)
	}
	if err := sameConflictCopy(conflict.Copy, req.Copy); err != nil {
		return nil, none, false, err
	}
	if conflict.OriginalV != req.OriginalV || conflict.ObservedHead != req.ObservedHead {
		return nil, none, false, fmt.Errorf("fileversion: the conflict %q holds the original %v and the observed head %v, "+
			"the decision names %v and %v: %w", req.ConflictID,
			conflict.OriginalV, conflict.ObservedHead, req.OriginalV, req.ObservedHead, ErrApprovalStale)
	}
	// Only the latest conflict of the duty is decided.
	latestSeq, latestID, hasLatest := latestOpeningConflict(idx, req.Obligation)
	if !hasLatest {
		return nil, none, false, fmt.Errorf("fileversion: the duty %q has no recorded opening conflict: %w", req.Obligation, ErrNotFound)
	}
	if latestID != req.ConflictID || latestSeq != ref.Seq {
		if latest, exists := idx.ext.conflicts[latestID]; !exists || latest.Decision == "" {
			return nil, none, false, fmt.Errorf("fileversion: the conflict %q cannot bypass the pending conflict %q of the duty %q: %w",
				req.ConflictID, latestID, req.Obligation, ErrPendingWork)
		}
		return nil, none, false, fmt.Errorf("fileversion: the conflict %q is superseded by the conflict %q of the duty %q: %w",
			req.ConflictID, latestID, req.Obligation, ErrApprovalStale)
	}
	state, open := idx.ext.conflicts[req.ConflictID]
	if !open {
		// The conflict closed: the lane of a decision finished it.
		if decision, seq, ok := findConflictDecision(idx, req.ConflictID, req.DecisionID); ok {
			return nil, ConflictResolutionResult{DecisionID: req.DecisionID, Choice: req.Choice, Status: closedConflictStatus(idx, req.ConflictID, decision.Obligation, req.DecisionID, seq)}, true, nil
		}
		return nil, none, false, fmt.Errorf("fileversion: the conflict %q is not recorded: %w", req.ConflictID, ErrNotFound)
	}
	// Only the current holder of the seat decides.
	duty, ok := idx.ext.obligations[string(req.Obligation)]
	if !ok {
		return nil, none, false, fmt.Errorf("fileversion: the duty %q is not open: %w", req.Obligation, ErrNotFound)
	}
	if duty.Owner != req.Owner {
		return nil, none, false, fmt.Errorf("fileversion: the duty %q belongs to the holder %q at the epoch %d, "+
			"the decision comes from %q at the epoch %d: %w", req.Obligation,
			duty.Owner.HolderID, duty.Owner.ClaimEpoch, req.Owner.HolderID, req.Owner.ClaimEpoch, ErrInvalid)
	}
	// The copy is where the conflict saw it: another root or generation
	// needs a renewed confirmation.
	copyState, ok := idx.ext.copies[req.Copy.CopyID]
	if !ok {
		return nil, none, false, fmt.Errorf("fileversion: the copy %q is not registered: %w", req.Copy.CopyID, ErrNotFound)
	}
	if err := sameConflictCopy(CopyState{CopyID: copyState.CopyID, RegistrationID: copyState.Registration.RegistrationID,
		Generation: copyState.Generation}, req.Copy); err != nil {
		return nil, none, false, err
	}
	// The expected state has to hold: a request that expected another
	// decision than the one the conflict holds is stale.
	if state.Decision != req.ExpectedDecision {
		return nil, none, false, fmt.Errorf("fileversion: the conflict %q holds the decision %q, the request expected %q: %w",
			req.ConflictID, state.Decision, req.ExpectedDecision, ErrApprovalStale)
	}
	if state.Decision == req.DecisionID {
		// A repeated decision ID is a status query: the same content is
		// the known decision, another content is a mismatch.
		ref, ok := conflictDecisionRef(idx, req.ConflictID, req.DecisionID)
		if !ok {
			return nil, none, false, fmt.Errorf("fileversion: the decision %q of the conflict is not in the log: %w",
				req.DecisionID, ErrNotFound)
		}
		result, err := knownConflictResolution(idx, ref, req)
		return nil, result, true, err
	}
	if state.Decision != "" {
		// A changed selection is a new decision that has to name the
		// decision it supersedes, and a decision with a live lane cannot
		// be superseded.
		if req.SupersedesDecisionID != state.Decision {
			return nil, none, false, fmt.Errorf("fileversion: the conflict %q holds the decision %q; "+
				"a changed selection needs a new decision that supersedes it: %w", req.ConflictID, state.Decision, ErrApprovalStale)
		}
		if err := checkNoLiveChild(idx, ref, ""); err != nil {
			return nil, none, false, err
		}
	}
	if err := checkConflictChoice(idx, req); err != nil {
		return nil, none, false, err
	}
	digest, err := switchSelectionDigest(req.Selection)
	if err != nil {
		return nil, none, false, err
	}
	ask := &ConflictDecisionAsk{
		Project:              project,
		Obligation:           req.Obligation,
		ConflictID:           req.ConflictID,
		DecisionID:           req.DecisionID,
		Copy:                 req.Copy,
		Choice:               req.Choice,
		TargetV:              req.Selection.TargetV,
		TargetPath:           conflictTargetPath(req.Choice, req.Selection),
		ObservedHead:         req.ObservedHead,
		SupersedesDecisionID: req.SupersedesDecisionID,
		Extension: ConflictDecisionExt{
			Holder:          req.Owner,
			SelectionDigest: digest,
		},
	}
	return ask, ConflictResolutionResult{DecisionID: req.DecisionID, Choice: req.Choice, Status: ConflictRecorded}, false, nil
}

// knownConflictResolution reports the decision a record already holds
// against the request that repeats it.
//
// The repeated request has to name the same decision: another content
// under the same identifier is a mismatch. The status says whether the
// conflict still holds it, replaced it or closed.
func knownConflictResolution(idx *index, ref RecordRef, req ConflictResolution) (ConflictResolutionResult, error) {
	stored, ok := idx.receipts[receiptKey{ref.Op, ref.Step}]
	if !ok {
		return ConflictResolutionResult{}, fmt.Errorf("fileversion: the decision record %q is not in the log: %w", ref.Op, ErrNotFound)
	}
	var prior ConflictDecisionAsk
	if err := decodeCanonicalShape(stored.ask, &prior); err != nil {
		return ConflictResolutionResult{}, err
	}
	digest, err := switchSelectionDigest(req.Selection)
	if err != nil {
		return ConflictResolutionResult{}, err
	}
	// The identity of a decision is its identifier with the content it
	// recorded: the choice, the copy, the observed head, the target, the
	// holder and the selection digest. The expected state and the
	// supersession name the request's view, not the decision.
	if prior.ConflictID != req.ConflictID || prior.DecisionID != req.DecisionID || prior.Choice != req.Choice ||
		prior.Copy != req.Copy || prior.ObservedHead != req.ObservedHead || prior.TargetV != req.Selection.TargetV ||
		prior.Extension.Holder != req.Owner || prior.Extension.SelectionDigest != digest {
		return ConflictResolutionResult{}, fmt.Errorf("fileversion: the decision %q was already recorded with another content: %w",
			req.DecisionID, ErrOperationMismatch)
	}
	result := ConflictResolutionResult{
		Ref:        ref,
		DecisionID: prior.DecisionID,
		Choice:     prior.Choice,
		Status:     ConflictKnown,
	}
	state, open := idx.ext.conflicts[req.ConflictID]
	instance, known := conflictInstance(idx, req.ConflictID, prior.Obligation, ref.Seq)
	live, hasLive := conflictInstance(idx, req.ConflictID, "", 0)
	switch {
	case !open, known && (!hasLive || live != instance):
		result.Status = closedConflictStatus(idx, req.ConflictID, prior.Obligation, prior.DecisionID, ref.Seq)
	case state.Decision != prior.DecisionID:
		result.Status = ConflictSuperseded
	}
	return result, nil
}

func closedConflictStatus(idx *index, conflictID string, obligation ObligationID, decisionID string, decisionSeq uint64) string {
	if winner, ok := conflictWinner(idx, conflictID, obligation, decisionSeq); ok && winner != decisionID {
		return ConflictSuperseded
	}
	return ConflictCompleted
}

// conflictInstance returns the head_conflict record a decision was made
// on: the newest one with this ID, of this duty when one is named, that
// precedes the decision. Without a duty and a bound it is the newest
// record with this ID, whatever instance of it is open now.
func conflictInstance(idx *index, conflictID string, obligation ObligationID, beforeSeq uint64) (RecordRef, bool) {
	var newest RecordRef
	found := false
	for key, stored := range idx.receipts {
		if stored.kind != "head_conflict" || (beforeSeq != 0 && stored.seq >= beforeSeq) {
			continue
		}
		var ask HeadConflictAsk
		if decodeCanonicalShape(stored.ask, &ask) != nil || ask.ConflictID != conflictID ||
			(obligation != "" && ask.Obligation != obligation) {
			continue
		}
		if !found || stored.seq > newest.Seq {
			newest = RecordRef{Seq: stored.seq, Op: key.op, Step: key.step}
			found = true
		}
	}
	return newest, found
}

// Only the decision the terminal frame of the conflict finished is
// completed; every other recorded decision of that conflict was superseded.
// The frame is matched to the conflict record the decision was made on, so
// a reused conflict ID on another duty or a later conflict answers for
// itself, and a reference that names no sequence resolves like any other.
func conflictWinner(idx *index, conflictID string, obligation ObligationID, beforeSeq uint64) (string, bool) {
	conflict, found := conflictInstance(idx, conflictID, obligation, beforeSeq)
	if !found {
		return "", false
	}
	for _, stored := range idx.receipts {
		var finish *DecisionFinish
		switch stored.kind {
		case "switch_commit":
			var ask SwitchCommitAsk
			if decodeCanonicalShape(stored.ask, &ask) == nil {
				finish = ask.Bind.DecisionFinish
			}
		case "dir_complete":
			var ask DirCompleteAsk
			if decodeCanonicalShape(stored.ask, &ask) == nil {
				finish = ask.Bind.DecisionFinish
			}
		}
		if finish == nil {
			continue
		}
		if finish.ConflictRef != nil {
			info, err := idx.resolveRef(*finish.ConflictRef)
			if err != nil || info.Seq != conflict.Seq || info.Op != conflict.Op || info.Step != conflict.Step {
				continue
			}
			return finish.DecisionID, true
		}
		// A frame that names no conflict record finished the instance
		// that was open when it landed.
		if finish.ConflictID != conflictID || finish.Obligation == "" {
			continue
		}
		at, ok := conflictInstance(idx, finish.ConflictID, finish.Obligation, stored.seq)
		if !ok || at.Seq != conflict.Seq || at.Op != conflict.Op {
			continue
		}
		return finish.DecisionID, true
	}
	return "", false
}

// conflictDecisionRef returns the reference of the latest conflict_decision
// record that holds a conflict and decision ID.
func conflictDecisionRef(idx *index, conflictID, decisionID string) (RecordRef, bool) {
	_, seq, ok := findConflictDecision(idx, conflictID, decisionID)
	if !ok {
		return RecordRef{}, false
	}
	for key, stored := range idx.receipts {
		if stored.seq == seq && stored.kind == "conflict_decision" {
			return RecordRef{Seq: seq, Op: key.op, Step: key.step}, true
		}
	}
	return RecordRef{}, false
}

// sameDecisionFinish reports whether two completions name the same duty,
// conflict, decision and conflict record. A record travels through the
// log as bytes, so the pointers are never compared.
func sameDecisionFinish(a, b *DecisionFinish) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Obligation != b.Obligation || a.ConflictID != b.ConflictID || a.DecisionID != b.DecisionID {
		return false
	}
	if (a.ConflictRef == nil) != (b.ConflictRef == nil) {
		return false
	}
	return a.ConflictRef == nil || *a.ConflictRef == *b.ConflictRef
}

// decisionClosure is the conflict decision a terminal frame closes.
type decisionClosure struct {
	obligation  string
	conflictID  string
	decisionRef RecordRef
}

// checkDecisionCurrent refuses an approval or an intent whose decision is
// not the one the conflict holds now: a superseded decision authorizes no
// effect, and a closed conflict authorizes nothing either.
func checkDecisionCurrent(idx *index, conflictRef RecordRef, decisionID string) (ConflictDecisionAsk, error) {
	conflict, _, err := recordedConflict(idx, conflictRef, "")
	if err != nil {
		return ConflictDecisionAsk{}, err
	}
	state, open := idx.ext.conflicts[conflict.ConflictID]
	if !open {
		return ConflictDecisionAsk{}, fmt.Errorf("fileversion: the conflict %q holds no decision any more: %w", conflict.ConflictID, ErrApprovalStale)
	}
	if decisionID == "" || state.Decision != decisionID {
		return ConflictDecisionAsk{}, fmt.Errorf("fileversion: the conflict %q holds the decision %q, the approval names %q: %w",
			conflict.ConflictID, state.Decision, decisionID, ErrApprovalStale)
	}
	decision, _, ok := findConflictDecision(idx, conflict.ConflictID, decisionID)
	if !ok {
		return ConflictDecisionAsk{}, fmt.Errorf("fileversion: the decision %q of the conflict is not in the log: %w", decisionID, ErrNotFound)
	}
	return decision, nil
}

// checkDecisionClosure checks the decision a terminal frame claims to
// finish against the conflict it names: the conflict has to belong to the
// duty of the frame and still hold exactly that decision. The conflict is
// named by its record when the frame knows it, and by its ID otherwise.
func (idx *index) checkDecisionClosure(duty ObligationID, finish *DecisionFinish) (*decisionClosure, error) {
	if finish.Obligation != duty {
		return nil, fmt.Errorf("fileversion: the frame finishes the decision of the duty %q, the frame belongs to %q: %w",
			finish.Obligation, duty, ErrInvalid)
	}
	var ref RecordRef
	if finish.ConflictRef != nil {
		ref = *finish.ConflictRef
	}
	conflict, _, err := recordedConflict(idx, ref, finish.ConflictID)
	if err != nil {
		return nil, err
	}
	if conflict.Obligation != duty {
		return nil, fmt.Errorf("fileversion: the conflict %q belongs to the duty %q, not %q: %w",
			conflict.ConflictID, conflict.Obligation, duty, ErrInvalid)
	}
	state, open := idx.ext.conflicts[conflict.ConflictID]
	if !open {
		return nil, fmt.Errorf("fileversion: the conflict %q is not recorded: %w", conflict.ConflictID, ErrNotFound)
	}
	if state.Decision != finish.DecisionID {
		return nil, fmt.Errorf("fileversion: the conflict %q holds the decision %q, the frame finishes %q: %w",
			conflict.ConflictID, state.Decision, finish.DecisionID, ErrApprovalStale)
	}
	decisionRef, ok := conflictDecisionRef(idx, conflict.ConflictID, finish.DecisionID)
	if !ok {
		return nil, fmt.Errorf("fileversion: the decision %q of the conflict is not in the log: %w", finish.DecisionID, ErrNotFound)
	}
	return &decisionClosure{obligation: string(duty), conflictID: conflict.ConflictID, decisionRef: decisionRef}, nil
}

// close closes the conflict of a checked decision and releases the
// holder of the decision record.
func (idx *index) close(c *decisionClosure) {
	delete(idx.ext.conflicts, c.conflictID)
	idx.releaseHolder(c.decisionRef.Op)
}

// sameConflictCopy refuses a copy that is not the one the conflict saw.
func sameConflictCopy(held, named CopyState) error {
	switch {
	case held.CopyID != named.CopyID:
		return fmt.Errorf("fileversion: the conflict is on the copy %q, the decision names %q: %w", held.CopyID, named.CopyID, ErrInvalid)
	case held.RegistrationID != named.RegistrationID:
		return fmt.Errorf("fileversion: the copy %q belongs to the root %q, the decision names %q: %w",
			held.CopyID, held.RegistrationID, named.RegistrationID, ErrRootChanged)
	case held.Generation != named.Generation:
		return fmt.Errorf("fileversion: the copy %q is at generation %d, the decision names %d: %w",
			held.CopyID, held.Generation, named.Generation, ErrGenerationChanged)
	}
	return nil
}

// recordedConflict returns the head_conflict record a resolution names.
//
// A reference names the record by its position; an empty reference lets
// the conflict ID name the latest record that holds it.
func recordedConflict(idx *index, ref RecordRef, conflictID string) (HeadConflictAsk, recordInfo, error) {
	if ref == (RecordRef{}) {
		return conflictRefByID(idx, conflictID)
	}
	info, err := idx.resolveRef(ref)
	if err != nil {
		return HeadConflictAsk{}, recordInfo{}, fmt.Errorf("fileversion: the conflict %q does not resolve: %w", ref.Op, err)
	}
	if info.Kind != "head_conflict" {
		return HeadConflictAsk{}, recordInfo{}, fmt.Errorf("fileversion: the conflict reference is a %s record: %w", info.Kind, ErrInvalid)
	}
	stored, ok := idx.receipts[receiptKey{info.Op, info.Step}]
	if !ok {
		return HeadConflictAsk{}, recordInfo{}, fmt.Errorf("fileversion: the conflict %q is not in the log: %w", ref.Op, ErrNotFound)
	}
	var ask HeadConflictAsk
	if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
		return HeadConflictAsk{}, recordInfo{}, err
	}
	if conflictID != "" && ask.ConflictID != conflictID {
		return HeadConflictAsk{}, recordInfo{}, fmt.Errorf("fileversion: the conflict record holds the conflict %q, the decision names %q: %w",
			ask.ConflictID, conflictID, ErrInvalid)
	}
	return ask, info, nil
}

// conflictRefByID returns the latest head_conflict record that holds a
// conflict ID.
func conflictRefByID(idx *index, conflictID string) (HeadConflictAsk, recordInfo, error) {
	var ask HeadConflictAsk
	var info recordInfo
	found := false
	for key, stored := range idx.receipts {
		if stored.kind != "head_conflict" {
			continue
		}
		var candidate HeadConflictAsk
		if err := decodeCanonicalShape(stored.ask, &candidate); err != nil || candidate.ConflictID != conflictID {
			continue
		}
		if found && stored.seq < info.Seq {
			continue
		}
		ask, info, found = candidate, recordInfo{Kind: stored.kind, Seq: stored.seq, Op: key.op, Step: key.step}, true
	}
	if !found {
		return HeadConflictAsk{}, recordInfo{}, fmt.Errorf("fileversion: the conflict %q is not recorded: %w", conflictID, ErrNotFound)
	}
	return ask, info, nil
}

// checkConflictChoice checks that the selection fits the choice.
//
// Adopting the observed head selects exactly that head on its line, and
// the line still has to show it. Returning to the original selects the
// original version, inspected in history or on a new line the selection
// names. A new directory selects a whole branch on a new line with a
// destination and the thread of the new copy.
func checkConflictChoice(idx *index, req ConflictResolution) error {
	selection := req.Selection
	if selection.Action != switchActionWhole || selection.Path != "" {
		return fmt.Errorf("fileversion: the decision %q answers a whole selection without a path, "+
			"the selection is a %q one with the path %q: %w", req.DecisionID, selection.Action, selection.Path, ErrInvalid)
	}
	switch req.Choice {
	case "adoptObserved":
		if selection.Route != switchRouteHead {
			return fmt.Errorf("fileversion: adopting the observed head answers a %q switch and not a %q one: %w",
				switchRouteHead, selection.Route, ErrInvalid)
		}
		if selection.TargetV != (VersionRef{LineID: req.OriginalV.LineID, NodeID: req.ObservedHead}) {
			return fmt.Errorf("fileversion: adopting observes the head %v on the line %v, the selection names %v: %w",
				req.ObservedHead, req.OriginalV.LineID, selection.TargetV, ErrInvalid)
		}
		line, ok := idx.lines[req.OriginalV.LineID]
		if !ok {
			return fmt.Errorf("fileversion: the line %v does not exist: %w", req.OriginalV.LineID, ErrNotFound)
		}
		if line.Head != req.ObservedHead {
			return fmt.Errorf("fileversion: the line %v moved on to %v; the observed head %v is no longer its head "+
				"and needs a renewed confirmation: %w", req.OriginalV.LineID, line.Head, req.ObservedHead, ErrLineAdvanced)
		}
	case "returnOriginal":
		switch selection.Route {
		case switchRouteHistory, switchRouteNewLine:
		default:
			return fmt.Errorf("fileversion: returning to the original answers a %q or a %q switch and not a %q one: %w",
				switchRouteHistory, switchRouteNewLine, selection.Route, ErrInvalid)
		}
		if selection.TargetV != req.OriginalV {
			return fmt.Errorf("fileversion: returning to the original selects %v, the selection names %v: %w",
				req.OriginalV, selection.TargetV, ErrInvalid)
		}
	case "newDirectory":
		if selection.Route != switchRouteNewLine || selection.Destination == "" || selection.NewT == nil {
			return fmt.Errorf("fileversion: a new directory answers a %q branch with a destination and the thread "+
				"of the new copy, not a %q switch: %w", switchRouteNewLine, selection.Route, ErrInvalid)
		}
		if !idx.alive(selection.TargetV.NodeID) {
			return fmt.Errorf("fileversion: the node %v is not alive: %w", selection.TargetV.NodeID, ErrNotFound)
		}
	}
	return nil
}

// conflictTargetPath returns the path the decision records: the
// destination of a new directory, and nothing for a switch.
func conflictTargetPath(choice string, selection Selection) string {
	if choice == "newDirectory" {
		return selection.Destination
	}
	return ""
}

// checkNoLiveChild refuses a second lane over one conflict.
//
// A switch request or a directory intent that names the conflict and is
// neither committed nor cancelled is the lane of the conflict; its
// filesystem work is reconciled before anything replaces it, and a
// second child is never started. The operation the caller names is its
// own retry.
func checkNoLiveChild(idx *index, conflict recordInfo, own string) error {
	for key, stored := range idx.receipts {
		if stored.kind != "switch_request" || key.op == own {
			continue
		}
		var ask SwitchRequestAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil || ask.ConflictRef == nil {
			continue
		}
		if ask.ConflictRef.Op != conflict.Op || ask.ConflictRef.Step != conflict.Step {
			continue
		}
		if childSettled(idx, key.op) {
			continue
		}
		return fmt.Errorf("fileversion: the conflict already started the lane %q; reconcile its work before deciding again: %w",
			key.op, ErrPendingWork)
	}
	return nil
}

// childSettled reports whether the lane of an operation ended: its
// switch committed, its directory completed or it was cancelled.
func childSettled(idx *index, op string) bool {
	if operationCancelled(idx, OperationID(op)) {
		return idx.cancellationSettled(op)
	}
	return idx.committedFor(op) || idx.completedFor(op)
}

// cancellationSettled reports whether the cancellation of an operation
// settled its lane for a replacement. A lane that never armed left no
// work to reconcile; an armed one is settled once a recorded direction
// disposes of one of its preparations.
func (idx *index) cancellationSettled(op string) bool {
	if !idx.armedFor(op) {
		return true
	}
	for key, stored := range idx.receipts {
		if stored.kind != "restore_direction" {
			continue
		}
		if prepared, ok := idx.directionOwner(key.op); ok && idx.preparedIsChildOf(prepared, op) {
			return true
		}
	}
	return false
}

// ConflictHandoff is the request to carry a recorded decision into the
// lane that executes it.
//
// The request names the decision and the facts of the source the way a
// switch names them, restates the selection the decision authorized and
// carries the evidence that the original run and its writers exited.
type ConflictHandoff struct {
	// Operation is the operation of the child lane: the switch or the
	// branch.
	Operation OperationID

	// Seat is the live seat of the source copy.
	Seat *Seat

	// Owner is the current holder of the duty that hands it over.
	Owner Owner

	// Obligation names the duty.
	Obligation ObligationID

	// ConflictRef names the head_conflict record and DecisionID the
	// decision to carry out.
	ConflictRef RecordRef
	DecisionID  string

	// Copy is the copy the source was left at, Thread its durable
	// thread, Expect the expectation of that thread and Base the version
	// the copy shows.
	Copy   CopyState
	Thread ThreadRef
	Expect *Expectation
	Base   VersionRef

	// FrontEnd, Rules, Never, Program and SaveOp are the facts of the
	// source scan, as a switch names them.
	FrontEnd string
	Rules    Scope
	Never    []string
	Program  *ProgramComponent
	SaveOp   OperationID

	// Selection is the exact selection the decision authorized. Its
	// digest has to match the record.
	Selection Selection

	// ExitRef names the run_exit record of the original run, StopRef the
	// proof that its writers stopped, OpeningRef the opening of the
	// source, EndSaveRef the savepoint that saved its round, and
	// SessionTerminalRef the confirmation of the terminal state of a
	// cancelled session. The exit is required for every duty that
	// established a run; the session confirmation is required when that
	// run was cancelled.
	ExitRef, StopRef, OpeningRef, EndSaveRef, SessionTerminalRef *RecordRef

	// Approve shows the plan of a new directory and returns the consent
	// that approves it. Its decision ID is the conflict decision.
	Approve func(BranchPlan) (Consent, error)

	// NewLineName, NewCopyID, Leaf and BranchesDir are the parameters of
	// a new directory, as a branch request names them. The thread of the
	// new copy is the one the selection names.
	NewLineName string
	NewCopyID   string
	Leaf        string
	BranchesDir string
}

// ConflictHandoffResult is what the handoff started.
type ConflictHandoffResult struct {
	// Choice and DecisionID are the decision the handoff carried.
	Choice     string
	DecisionID string

	// Switch is the plan of an adoption or a return. The caller applies
	// and commits it under the same conflict; the commit finishes the
	// decision.
	Switch *SwitchPlan

	// Branch is the intent of a new directory.
	Branch *BranchIntent

	// Handoff is the reference of the dir_handoff record of a new
	// directory: the second phase may start.
	Handoff *RecordRef

	// SourceFinished is the reference of the record that finished the
	// files of a cancelled source while the directory decision waited.
	SourceFinished *RecordRef
}

// HandoffStartConflict carries a recorded decision into its lane once the
// original run and its writers exited.
//
// Under the project lock the decision has to be the one the conflict
// still holds, its holder the current holder of the duty, the selection
// the one it authorized, the run exited, no writer of the copy pending,
// the evidence of the exit in the log and the terminal state of a
// cancelled session confirmed; and the conflict has no live lane other
// than this operation. The seat is checked first.
//
// An adoption or a return then plans the switch against the exact
// confirmed head: the plan saves and retains the opening node on a
// private line, so the competing head stays where it is, and the switch
// names the conflict. A new directory plans the branch the same way and,
// when the cancelled run left no end save, records first that the files
// of the source are finished while the directory decision waits; then
// the handoff of the branch marks the intent ready and releases the
// source seat. The decision finishes in the commit of the switch or in
// the completion of the directory.
//
// A separate-directory choice leaves the original conversation where it
// is: no binding of the source thread changes here, and nothing of its
// queue is moved to the new copy.
func (w *Workspace) HandoffStartConflict(ctx context.Context, req ConflictHandoff) (ConflictHandoffResult, error) {
	if !req.Operation.Valid() {
		return ConflictHandoffResult{}, fmt.Errorf("fileversion: the handoff names no operation: %w", ErrInvalid)
	}
	if req.DecisionID == "" {
		return ConflictHandoffResult{}, fmt.Errorf("fileversion: the handoff names no decision: %w", ErrInvalid)
	}
	if req.Seat == nil || req.Seat.workspace != w {
		return ConflictHandoffResult{}, fmt.Errorf("fileversion: the seat belongs to another workspace: %w", ErrInvalid)
	}
	if err := req.Seat.checkLive(req.Seat, req.Copy.CopyID); err != nil {
		return ConflictHandoffResult{}, err
	}
	var plan conflictHandoffPlan
	if err := w.withProject(ctx, func(idx *index) error {
		var err error
		plan, err = checkConflictHandoff(idx, req)
		return err
	}); err != nil {
		return ConflictHandoffResult{}, err
	}
	result := ConflictHandoffResult{Choice: plan.choice, DecisionID: req.DecisionID}
	if plan.choice == "newDirectory" {
		intent, err := req.Seat.PlanBranch(ctx, BranchRequest{
			Operation:   req.Operation,
			Seat:        req.Seat,
			Obligation:  req.Obligation,
			Owner:       req.Owner,
			Copy:        req.Copy,
			Thread:      req.Thread,
			Expect:      req.Expect,
			Base:        req.Base,
			TargetV:     req.Selection.TargetV,
			NewLineName: req.NewLineName,
			NewThread:   *req.Selection.NewT,
			NewCopyID:   req.NewCopyID,
			Leaf:        req.Leaf,
			BranchesDir: req.BranchesDir,
			FrontEnd:    req.FrontEnd,
			Rules:       req.Rules,
			Never:       req.Never,
			Program:     req.Program,
			SaveOp:      req.SaveOp,
			ConflictRef: &req.ConflictRef,
			Approve:     req.Approve,
		})
		if err != nil {
			return ConflictHandoffResult{}, fmt.Errorf("fileversion: plan the new directory of the decision %q: %w", req.DecisionID, err)
		}
		result.Branch = &intent
		if plan.sourcePending {
			ref, err := w.finishConflictSource(ctx, req, intent.Plan.SourceV, plan.decisionRef)
			if err != nil {
				return ConflictHandoffResult{}, err
			}
			result.SourceFinished = &ref
		}
		handoff, err := w.HandoffBranch(ctx, BranchHandoff{
			Intent:             req.Operation,
			Seat:               req.Seat,
			Owner:              req.Owner,
			SourceC:            req.Copy,
			ExitRef:            req.ExitRef,
			StopRef:            req.StopRef,
			OpeningRef:         req.OpeningRef,
			EndSaveRef:         req.EndSaveRef,
			SessionTerminalRef: req.SessionTerminalRef,
		})
		if err != nil {
			return ConflictHandoffResult{}, fmt.Errorf("fileversion: hand the new directory of the decision %q over: %w", req.DecisionID, err)
		}
		result.Handoff = &handoff
		return result, nil
	}
	sw, err := req.Seat.PlanSwitch(ctx, SwitchRequest{
		Operation:   req.Operation,
		Seat:        req.Seat,
		Obligation:  req.Obligation,
		Owner:       req.Owner,
		Copy:        req.Copy,
		Thread:      req.Thread,
		Expect:      req.Expect,
		Base:        req.Base,
		Selection:   req.Selection,
		FrontEnd:    req.FrontEnd,
		Rules:       req.Rules,
		Never:       req.Never,
		Program:     req.Program,
		SaveOp:      req.SaveOp,
		ConflictRef: &req.ConflictRef,
	})
	if err != nil {
		return ConflictHandoffResult{}, fmt.Errorf("fileversion: plan the switch of the decision %q: %w", req.DecisionID, err)
	}
	result.Switch = &sw
	return result, nil
}

// conflictHandoffPlan is what the project lock checked for a handoff.
type conflictHandoffPlan struct {
	choice        string
	decisionRef   RecordRef
	sourcePending bool
}

// checkConflictHandoff checks a handoff against the projection.
func checkConflictHandoff(idx *index, req ConflictHandoff) (conflictHandoffPlan, error) {
	var none conflictHandoffPlan
	conflict, _, err := recordedConflict(idx, req.ConflictRef, "")
	if err != nil {
		return none, err
	}
	if conflict.Obligation != req.Obligation {
		return none, fmt.Errorf("fileversion: the conflict belongs to the duty %q, the handoff names %q: %w",
			conflict.Obligation, req.Obligation, ErrInvalid)
	}
	state, open := idx.ext.conflicts[conflict.ConflictID]
	if !open {
		return none, fmt.Errorf("fileversion: the conflict %q is not recorded: %w", conflict.ConflictID, ErrNotFound)
	}
	// Nothing executes before a decision is recorded, and a superseded
	// selection is not replayed: the conflict has to hold exactly this
	// decision.
	if state.Decision == "" {
		return none, fmt.Errorf("fileversion: the conflict %q holds no decision; nothing executes before one is recorded: %w",
			conflict.ConflictID, ErrPendingWork)
	}
	if state.Decision != req.DecisionID {
		return none, fmt.Errorf("fileversion: the conflict %q holds the decision %q, the handoff names %q: %w",
			conflict.ConflictID, state.Decision, req.DecisionID, ErrApprovalStale)
	}
	decisionRef, ok := conflictDecisionRef(idx, conflict.ConflictID, req.DecisionID)
	if !ok {
		return none, fmt.Errorf("fileversion: the decision %q of the conflict is not in the log: %w", req.DecisionID, ErrNotFound)
	}
	decision, _, _ := findConflictDecision(idx, conflict.ConflictID, req.DecisionID)
	if decision.Obligation != req.Obligation {
		return none, fmt.Errorf("fileversion: the decision %q belongs to the duty %q, the handoff names %q: %w",
			req.DecisionID, decision.Obligation, req.Obligation, ErrInvalid)
	}
	// The current holder of the duty hands it over.
	duty, ok := idx.ext.obligations[string(req.Obligation)]
	if !ok {
		return none, fmt.Errorf("fileversion: the duty %q is not open: %w", req.Obligation, ErrNotFound)
	}
	if duty.Owner != req.Owner {
		return none, fmt.Errorf("fileversion: the duty %q belongs to the holder %q at the epoch %d, "+
			"the handoff comes from %q at the epoch %d: %w", req.Obligation,
			duty.Owner.HolderID, duty.Owner.ClaimEpoch, req.Owner.HolderID, req.Owner.ClaimEpoch, ErrInvalid)
	}
	if err := sameConflictCopy(CopyState{CopyID: duty.Copy.CopyID, RegistrationID: duty.Copy.RegistrationID,
		Generation: duty.Copy.Generation}, req.Copy); err != nil {
		return none, err
	}
	// The selection is the one the decision authorized.
	digest, err := switchSelectionDigest(req.Selection)
	if err != nil {
		return none, err
	}
	if decision.Extension.SelectionDigest != digest || decision.TargetV != req.Selection.TargetV {
		return none, fmt.Errorf("fileversion: the decision %q authorized the selection %q, the handoff names %q: %w",
			req.DecisionID, decision.Extension.SelectionDigest, digest, ErrApprovalStale)
	}
	// Nothing executes before the exit: the run has exited and no writer
	// of the copy holds a credential.
	if !duty.Exited {
		return none, fmt.Errorf("fileversion: the run of the duty %q has not exited before executing the decision %q: %w",
			req.Obligation, req.DecisionID, ErrPendingWork)
	}
	if err := checkConflictWriters(idx, req.Copy.CopyID); err != nil {
		return none, err
	}
	// The exit of the run is in the log, and a cancelled run has its
	// terminal state confirmed by the settled redirect of its duty.
	if err := checkHandoffEvidence(idx, req); err != nil {
		return none, err
	}
	if decision.Choice == "newDirectory" && req.Selection.NewT == nil {
		return none, fmt.Errorf("fileversion: the new directory of the decision %q names no thread for the new copy: %w",
			req.DecisionID, ErrInvalid)
	}
	// Exactly one lane per conflict.
	if err := checkNoLiveChild(idx, recordInfo{Op: req.ConflictRef.Op, Step: req.ConflictRef.Step}, string(req.Operation)); err != nil {
		return none, err
	}
	return conflictHandoffPlan{
		choice:        decision.Choice,
		decisionRef:   decisionRef,
		sourcePending: decision.Choice == "newDirectory" && duty.Established && !duty.Finished && !duty.SourceDone,
	}, nil
}

// checkHandoffEvidence checks the records the handoff names against the
// log. The exit of the run is required and is the latest exit of its duty,
// at the copy the handoff names; a duty whose exits contradict one another
// is refused. A cancelled or interrupted run needs the settlement of its
// session: the settled redirect of the duty, whose terminal proof is that
// exit, and a confirmation the handoff names has to be that record. Any
// other record named in its place proves nothing.
func checkHandoffEvidence(idx *index, req ConflictHandoff) error {
	kinds := map[string]string{"stop": "stopped", "opening": "boundary_open", "end save": "obligation_finish"}
	for name, ref := range map[string]*RecordRef{
		"stop": req.StopRef, "opening": req.OpeningRef, "end save": req.EndSaveRef,
	} {
		if ref == nil {
			continue
		}
		info, err := idx.resolveRef(*ref)
		if err != nil {
			return fmt.Errorf("fileversion: the %s reference of the handoff does not resolve: %w", name, err)
		}
		if info.Kind != kinds[name] {
			return fmt.Errorf("fileversion: the %s reference of the handoff is a %s record, not %s: %w",
				name, info.Kind, kinds[name], ErrInvalid)
		}
	}
	if req.ExitRef == nil {
		return fmt.Errorf("fileversion: the handoff of the duty %q names no exit of its run: %w", req.Obligation, ErrSavePending)
	}
	info, err := idx.resolveRef(*req.ExitRef)
	if err != nil {
		return fmt.Errorf("fileversion: the exit reference of the handoff does not resolve: %w", err)
	}
	if info.Kind != "run_exit" {
		return fmt.Errorf("fileversion: the exit reference of the handoff is a %s record, not run_exit: %w", info.Kind, ErrInvalid)
	}
	latest, _, err := checkDutyExits(idx, req.Obligation)
	if err != nil {
		return err
	}
	if latest.ref != *req.ExitRef {
		return fmt.Errorf("fileversion: the latest exit of the duty %q is %v, the handoff names %v: %w",
			req.Obligation, latest.ref, *req.ExitRef, ErrApprovalStale)
	}
	if latest.ask.ExitClass == "" || latest.ask.LastC != req.Copy {
		return fmt.Errorf("fileversion: the exit of the duty %q records the class %q at the copy %q generation %d, "+
			"the handoff names %q generation %d: %w", req.Obligation, latest.ask.ExitClass,
			latest.ask.LastC.CopyID, latest.ask.LastC.Generation, req.Copy.CopyID, req.Copy.Generation, ErrInvalid)
	}
	return checkDutySessionSettled(idx, req.Obligation, req.SessionTerminalRef)
}

// exitClassCancelled says whether an exit class is the one of a run that
// was cancelled or interrupted before it completed.
func exitClassCancelled(class string) bool {
	return strings.HasPrefix(class, "cancel") || class == "interrupted"
}

// dutyExit is one recorded exit of a duty.
type dutyExit struct {
	ref RecordRef
	ask RunExitAsk
}

// dutyExitsOf returns the run_exit records of a duty in log order.
func dutyExitsOf(idx *index, duty ObligationID) []dutyExit {
	var exits []dutyExit
	for key, stored := range idx.receipts {
		if stored.kind != "run_exit" {
			continue
		}
		var ask RunExitAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil || ask.Obligation != duty {
			continue
		}
		exits = append(exits, dutyExit{
			ref: RecordRef{Seq: stored.seq, Op: key.op, Step: key.step}, ask: ask,
		})
	}
	slices.SortFunc(exits, func(a, b dutyExit) int { return cmp.Compare(a.ref.Seq, b.ref.Seq) })
	return exits
}

// checkDutyExits returns the latest exit of a duty and whether its run was
// cancelled or interrupted.
//
// The cancellation is a fact of the recorded run, not of the exit a caller
// picks: the exits of one duty either all record a cancellation or none
// does, and two exits of different kinds contradict each other.
func checkDutyExits(idx *index, duty ObligationID) (dutyExit, bool, error) {
	exits := dutyExitsOf(idx, duty)
	if len(exits) == 0 {
		return dutyExit{}, false, fmt.Errorf("fileversion: the duty %q records no exit of its run: %w", duty, ErrSavePending)
	}
	cancelled := exitClassCancelled(exits[0].ask.ExitClass)
	for _, exit := range exits[1:] {
		if exitClassCancelled(exit.ask.ExitClass) != cancelled {
			return dutyExit{}, false, fmt.Errorf("fileversion: the duty %q records the exit %v of class %q and the exit %v of class %q: %w",
				duty, exits[0].ref, exits[0].ask.ExitClass, exit.ref, exit.ask.ExitClass, ErrInvalid)
		}
	}
	return exits[len(exits)-1], cancelled, nil
}

// settledRedirectOf returns the settled redirect confirmation of a duty:
// the redirect_confirmed record of the duty in a settled stage whose
// terminal proof is the exit of its run.
func settledRedirectOf(idx *index, duty ObligationID, exit RecordRef) (RecordRef, error) {
	for key, stored := range idx.receipts {
		if stored.kind != "redirect_confirmed" {
			continue
		}
		var confirmed RedirectConfirmedAsk
		if err := decodeCanonicalShape(stored.ask, &confirmed); err != nil || confirmed.Obligation != duty {
			continue
		}
		if confirmed.Stage != "S" && confirmed.Stage != "D" {
			continue
		}
		if confirmed.TerminalRef == nil || *confirmed.TerminalRef != exit {
			continue
		}
		return RecordRef{Seq: stored.seq, Op: key.op, Step: key.step}, nil
	}
	return RecordRef{}, fmt.Errorf("fileversion: the cancelled run of the duty %q has no settled session: its redirect is not confirmed against the exit %v: %w",
		duty, exit, ErrSavePending)
}

// checkDutySessionSettled requires the settlement of a cancelled run from
// the log alone: the settled redirect of the duty whose terminal proof is
// its latest exit has to be recorded, whichever entry executes the
// decision. A confirmation the caller names has to be that record and is
// verified against the duty. A run that completed needs none of this.
func checkDutySessionSettled(idx *index, duty ObligationID, confirmation *RecordRef) error {
	latest, cancelled, err := checkDutyExits(idx, duty)
	if err != nil {
		return err
	}
	if confirmation == nil {
		if !cancelled {
			return nil
		}
		_, err := settledRedirectOf(idx, duty, latest.ref)
		return err
	}
	obligation := duty
	if err := checkBranchSessionConfirmation(idx, &DirIntentAsk{Obligation: &obligation}, BranchHandoff{SessionTerminalRef: confirmation}); err != nil {
		return err
	}
	info, err := idx.resolveRef(*confirmation)
	if err != nil {
		return fmt.Errorf("fileversion: the session confirmation does not resolve: %w", err)
	}
	var confirmed RedirectConfirmedAsk
	if err := idx.receiptInto(info.Op, info.Step, &confirmed, nil); err != nil {
		return err
	}
	if confirmed.TerminalRef == nil || *confirmed.TerminalRef != latest.ref {
		return fmt.Errorf("fileversion: the session confirmation %v proves another terminal state than the exit %v of the duty %q: %w",
			*confirmation, latest.ref, duty, ErrSavePending)
	}
	return nil
}

// checkConflictWriters refuses a handoff while a writer of the copy still
// holds a credential.
func checkConflictWriters(idx *index, copyID string) error {
	for _, program := range idx.ext.programs {
		if program.Copy.CopyID != copyID {
			continue
		}
		if credential, pending := idx.pendingProgramWriter(program.InstanceID); pending {
			return fmt.Errorf("fileversion: the program %q still holds the credential %q: %w", program.InstanceID, credential, ErrStopPending)
		}
	}
	return nil
}

// finishConflictSource records that the files of a cancelled source are
// finished while its directory decision waits.
//
// The plan of the branch saved the source, so the files are final; the
// record names that version and the decision it waits for. A retry
// answers with the record the operation committed.
func (w *Workspace) finishConflictSource(ctx context.Context, req ConflictHandoff, sourceV VersionRef, decisionRef RecordRef) (RecordRef, error) {
	op := OperationID(string(req.Operation) + ":source-finished")
	var ref RecordRef
	err := w.withProject(ctx, func(idx *index) error {
		if info, ok := idx.ext.records[recordKey(string(op), "source_finished_directory_pending")]; ok {
			ref = RecordRef{Seq: info.Seq, Op: string(op), Step: "source_finished_directory_pending"}
			return nil
		}
		ask := &SourceFinishedAsk{
			Project:     w.project,
			Obligation:  req.Obligation,
			Copy:        req.Copy,
			Owner:       req.Owner,
			SourceV:     sourceV,
			DecisionRef: decisionRef,
		}
		out := &SourceFinishedOut{AtUTCns: timeNow().UnixNano()}
		if _, err := w.appendSwitchRecord(op, ask, out, nil); err != nil {
			return fmt.Errorf("fileversion: record that the source of the duty %q is finished: %w", req.Obligation, err)
		}
		ref = foldedRef(idx, string(op), "source_finished_directory_pending")
		return nil
	})
	return ref, err
}

package fileversion

import (
	"fmt"
	"slices"
)

// The ownership of a record is read from the record itself: a record
// names the operation it belongs to through its own references, and no
// lookup derives an owner from the ID a record was filed under. The
// queries below return every record of a kind that belongs to an
// operation, whatever ID each was filed under.

// checkCancelLanded refuses the cancellation of an operation that landed:
// a commit of its request, an adoption that answers its request, or the
// completion of a directory lane that answers it, under any record ID.
func (idx *index) checkCancelLanded(op string) error {
	if idx.committedFor(op) {
		return fmt.Errorf("the switch %q landed: %w", op, ErrInvalid)
	}
	if idx.completedFor(op) {
		return fmt.Errorf("the branch %q is complete: %w", op, ErrInvalid)
	}
	if stored, ok := idx.receipts[receiptKey{op + ":adopt", "bind"}]; ok {
		var ask BindAsk
		var request SwitchRequestAsk
		if decodeCanonicalShape(stored.ask, &ask) == nil && idx.receiptInto(op, "switch_request", &request, nil) == nil &&
			ask.Effect.Reason == BindCauseAdopt && ask.Effect.CopyID == request.Base.Copy.CopyID &&
			ask.Effect.Thread == request.Base.Thread && ask.Effect.NewV == request.Selection.TargetV {
			return fmt.Errorf("the switch %q landed: %w", op, ErrInvalid)
		}
	}
	return nil
}

// committedFor reports whether a switch commit of the request of an
// operation is on record, under any record ID.
func (idx *index) committedFor(op string) bool {
	for _, stored := range idx.receipts {
		if stored.kind != "switch_commit" {
			continue
		}
		var ask SwitchCommitAsk
		if decodeCanonicalShape(stored.ask, &ask) != nil {
			continue
		}
		if records, err := idx.readSwitchCommitRecords(ask.PreparedRef); err == nil && records.requestOp == op {
			return true
		}
	}
	return false
}

// completedFor reports whether a directory completion of a lane that
// answers the request of an operation is on record, under any record ID.
func (idx *index) completedFor(op string) bool {
	for _, stored := range idx.receipts {
		if stored.kind != "dir_complete" {
			continue
		}
		var ask DirCompleteAsk
		if decodeCanonicalShape(stored.ask, &ask) == nil && idx.intentRefAnswers(ask.IntentRef, op) {
			return true
		}
	}
	return false
}

// armedFor reports whether a preparation of the request of an operation is
// on record, under any record ID.
func (idx *index) armedFor(op string) bool {
	for key, stored := range idx.receipts {
		if stored.kind == "restore_prepared" && idx.preparedIsChildOf(key.op, op) {
			return true
		}
	}
	return false
}

// intentsAnswering lists the directory intents that answer the request of
// an operation, whatever operation ID each was filed under.
func (idx *index) intentsAnswering(op string) []string {
	var intents []string
	for key, stored := range idx.receipts {
		if stored.kind == "dir_intent" && idx.intentAnswers(key.op, op) {
			intents = append(intents, key.op)
		}
	}
	return intents
}

// ownedDirLane returns the operation ID and the stage of the directory
// lane of an operation: the lane of an intent that answers its request.
func (idx *index) ownedDirLane(op string) (string, *stageState) {
	for _, intentOp := range idx.intentsAnswering(op) {
		if state := idx.ext.dirs[intentOp]; state != nil {
			return intentOp, state
		}
	}
	return "", nil
}

// preparedOwner returns the request operation a preparation belongs to:
// the request its source names, directly or through the saved source.
func (idx *index) preparedOwner(preparedOp string) (string, bool) {
	stored, ok := idx.receipts[receiptKey{preparedOp, "restore_prepared"}]
	if !ok {
		return "", false
	}
	var ask RestorePreparedAsk
	if decodeCanonicalShape(stored.ask, &ask) != nil {
		return "", false
	}
	source, err := idx.resolveRef(ask.SourceRef)
	if err != nil {
		return "", false
	}
	if source.Kind == "switch_request" {
		return source.Op, true
	}
	var saved BoundarySavedAsk
	if err := idx.receiptInto(source.Op, source.Step, &saved, nil); err != nil || saved.RequestRef == nil {
		return "", false
	}
	request, err := idx.resolveRef(*saved.RequestRef)
	if err != nil || request.Kind != "switch_request" {
		return "", false
	}
	return request.Op, true
}

// preparedIsChildOf reports whether the preparation filed under a record
// ID is a preparation of the owner operation.
func (idx *index) preparedIsChildOf(preparedOp, owner string) bool {
	request, ok := idx.preparedOwner(preparedOp)
	return ok && request == owner
}

// intentAnswers reports whether the directory intent filed under an
// operation ID answers the switch request of the owner operation.
func (idx *index) intentAnswers(intentOp, owner string) bool {
	stored, ok := idx.receipts[receiptKey{intentOp, "dir_intent"}]
	if !ok {
		return false
	}
	var ask DirIntentAsk
	if decodeCanonicalShape(stored.ask, &ask) != nil {
		return false
	}
	request, err := idx.resolveRef(ask.SourceRef)
	return err == nil && request.Kind == "switch_request" && request.Op == owner
}

// intentRefAnswers reports whether the intent a reference names answers
// the switch request of the owner operation.
func (idx *index) intentRefAnswers(ref RecordRef, owner string) bool {
	intent, err := idx.resolveRef(ref)
	return err == nil && intent.Kind == "dir_intent" && idx.intentAnswers(intent.Op, owner)
}

// holderIsChildOf reports whether the holder at a key is a child of the
// owner operation: the kind is one the lane writes under a child key, and
// the record the holder stands for names the owner as the request it
// answers.
func (idx *index) holderIsChildOf(key, kind, owner string) bool {
	stored, ok := idx.receipts[receiptKey{key, kind}]
	if !ok {
		return false
	}
	switch kind {
	case "restore_prepared":
		return idx.preparedIsChildOf(key, owner)
	case "dir_prepare":
		var ask DirPrepareAsk
		if decodeCanonicalShape(stored.ask, &ask) != nil {
			return false
		}
		return idx.intentRefAnswers(ask.IntentRef, owner)
	case "dir_handoff":
		var ask DirHandoffAsk
		if decodeCanonicalShape(stored.ask, &ask) != nil {
			return false
		}
		return idx.intentRefAnswers(ask.IntentRef, owner)
	case "dir_intent":
		return idx.intentAnswers(key, owner)
	}
	return false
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

// stopsOf lists the stop proofs whose owner is an operation, whatever
// record ID each was filed under.
func (idx *index) stopsOf(op string) []string {
	var stops []string
	for key, stored := range idx.receipts {
		if stored.kind != "stopped" {
			continue
		}
		var ask StoppedAsk
		if decodeCanonicalShape(stored.ask, &ask) == nil && string(ask.OwnerOp) == op {
			stops = append(stops, key.op)
		}
	}
	return stops
}

// savedSourceOf returns the boundary save of the request of an operation:
// the newest save that names the request, or the save filed under the
// request's own ID when that save names no request at all.
func (idx *index) savedSourceOf(op string) (RecordRef, receipt, bool) {
	var newest RecordRef
	var saved receipt
	found := false
	for key, stored := range idx.receipts {
		if stored.kind != "boundary_saved" {
			continue
		}
		var ask BoundarySavedAsk
		if decodeCanonicalShape(stored.ask, &ask) != nil || ask.RequestRef == nil {
			continue
		}
		request, err := idx.resolveRef(*ask.RequestRef)
		if err != nil || request.Kind != "switch_request" || request.Op != op {
			continue
		}
		if !found || stored.seq > newest.Seq {
			newest = RecordRef{Seq: stored.seq, Op: key.op, Step: key.step}
			saved = stored
			found = true
		}
	}
	if found {
		return newest, saved, true
	}
	stored, ok := idx.receipts[receiptKey{op + ":source", "boundary_saved"}]
	if !ok {
		return RecordRef{}, receipt{}, false
	}
	var ask BoundarySavedAsk
	if decodeCanonicalShape(stored.ask, &ask) != nil || ask.RequestRef != nil {
		return RecordRef{}, receipt{}, false
	}
	return RecordRef{Seq: stored.seq, Op: op + ":source", Step: "boundary_saved"}, stored, true
}

// planPartOf returns the reference and the receipt of the first part of a
// plan, whatever record ID it was filed under.
func (idx *index) planPartOf(ownerOp, planID string) (RecordRef, receipt, bool) {
	var first RecordRef
	var part receipt
	found := false
	for key, stored := range idx.receipts {
		if stored.kind != "plan_part" {
			continue
		}
		var ask PlanPartAsk
		if decodeCanonicalShape(stored.ask, &ask) != nil || string(ask.OwnerOp) != ownerOp || ask.PlanID != planID || ask.Index != 0 {
			continue
		}
		if !found || stored.seq < first.Seq {
			first = RecordRef{Seq: stored.seq, Op: key.op, Step: key.step}
			part = stored
			found = true
		}
	}
	return first, part, found
}

// preparationOf returns the newest preparation of the request of an
// operation, whatever ID it was filed under.
func (idx *index) preparationOf(request string) (recordInfo, bool) {
	var newest recordInfo
	found := false
	for _, info := range idx.ext.records {
		if info.Kind != "restore_prepared" || !idx.preparedIsChildOf(info.Op, request) {
			continue
		}
		if !found || info.Seq > newest.Seq {
			newest, found = info, true
		}
	}
	return newest, found
}

// writePlanOf returns the write plan of a capture, whatever ID it was
// filed under.
func (idx *index) writePlanOf(captureOp string) (recordInfo, bool) {
	for _, info := range idx.ext.records {
		if info.Kind != "write_plan" {
			continue
		}
		var ask WritePlanAsk
		if idx.receiptInto(info.Op, info.Step, &ask, nil) == nil && string(ask.CaptureOp) == captureOp {
			return info, true
		}
	}
	return recordInfo{}, false
}

// appliedOf returns the terminal frame of a capture, whatever ID it was
// filed under.
func (idx *index) appliedOf(captureOp string) (recordInfo, bool) {
	for _, info := range idx.ext.records {
		if info.Kind != "applied" {
			continue
		}
		var ask AppliedAsk
		if idx.receiptInto(info.Op, info.Step, &ask, nil) == nil && string(ask.CaptureOp) == captureOp {
			return info, true
		}
	}
	return recordInfo{}, false
}

// pendingForkAt returns the pending fork filed under an operation.
func (idx *index) pendingForkAt(op string) (pendingFork, bool) {
	stored, ok := idx.receipts[receiptKey{op, "backup_line_pending"}]
	if !ok {
		return pendingFork{}, false
	}
	var ask BackupLinePendingAsk
	if decodeCanonicalShape(stored.ask, &ask) != nil {
		return pendingFork{}, false
	}
	return pendingFork{
		Obligation: ask.Obligation,
		CaptureOp:  ask.CaptureOp,
		Copy:       ask.Copy,
		Head:       ask.Head,
		PreImage:   ask.PreImage,
		SpareLine:  ask.SpareLine,
		K:          ask.K,
		Observed:   ask.Observed,
		FactsTree:  ask.ToolFactsTree,
		SaveOp:     ask.SaveOp,
		PostWindow: ask.PostWindow,
	}, true
}

// startsOf lists the program starts of an attempt, whatever record ID
// each was filed under.
func (idx *index) startsOf(attemptOp string) []string {
	var starts []string
	for key, stored := range idx.receipts {
		if stored.kind != "program_start" {
			continue
		}
		var ask ProgramStartAsk
		if decodeCanonicalShape(stored.ask, &ask) == nil && string(ask.AttemptOp) == attemptOp {
			starts = append(starts, key.op)
		}
	}
	return starts
}

// directionsOfPreparation lists the restore directions that reference a
// preparation record, whatever record ID each was filed under.
func (idx *index) directionsOfPreparation(preparedOp string) []string {
	var directions []string
	for key, stored := range idx.receipts {
		if stored.kind != "restore_direction" {
			continue
		}
		if prepared, ok := idx.directionOwner(key.op); ok && prepared == preparedOp {
			directions = append(directions, key.op)
		}
	}
	return directions
}

// reservationIDsOf returns the IDs of every reservation the operation
// recorded, whatever record ID each of them was filed under.
func reservationIDsOf(idx *index, op OperationID) ([]string, error) {
	seen := map[string]bool{}
	var ids []string
	for _, stored := range idx.receipts {
		if stored.kind != "reserve" {
			continue
		}
		var ask ReserveAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			return nil, err
		}
		if ask.OwnerOp != op {
			continue
		}
		var out ReserveOut
		if err := decodeCanonicalShape(stored.out, &out); err != nil {
			return nil, err
		}
		for _, id := range out.ReservationIDs {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	slices.Sort(ids)
	return ids, nil
}

// cancelRecordAnswers reports whether the cancellation filed under a
// record ID is the cancellation this request asks for: the record names
// the request of the operation, with the same decision, owner, reason and
// disposition. The stage is not compared: it is read from the state the
// cancellation changed.
func (idx *index) cancelRecordAnswers(op OperationID, req BranchCancel) error {
	stored, ok := idx.receipts[receiptKey{string(op), "operation_cancel"}]
	if !ok {
		return fmt.Errorf("fileversion: the cancellation %q is not in the log: %w", op, ErrNotFound)
	}
	var prior OperationCancelAsk
	if err := decodeCanonicalShape(stored.ask, &prior); err != nil {
		return err
	}
	if prior.OwnerRef.Op != string(req.Intent) || prior.OwnerRef.Step != "switch_request" ||
		prior.DecisionID != req.DecisionID || prior.Owner != req.Owner || prior.Reason != req.Reason ||
		!sameRecordRef(prior.DispositionRef, req.DispositionRef) {
		return fmt.Errorf("fileversion: the cancellation %q was recorded for another request: %w", op, ErrOperationMismatch)
	}
	return nil
}

func sameRecordRef(a, b *RecordRef) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// cancelledOwner reports whether the record of a kind under an operation
// belongs to a cancelled request or to a cancelled directory lane. A
// request and a directory intent are cancelled by their own ID; every
// other record is read through its own references, never through the ID
// it was filed under.
func (idx *index) cancelledOwner(op, kind string) bool {
	switch kind {
	case "switch_request", "dir_intent":
		return operationCancelled(idx, OperationID(op))
	case "restore_prepared":
		if request, ok := idx.preparedOwner(op); ok {
			return operationCancelled(idx, OperationID(request))
		}
	case "boundary_saved":
		var ask BoundarySavedAsk
		if stored, ok := idx.receipts[receiptKey{op, kind}]; ok &&
			decodeCanonicalShape(stored.ask, &ask) == nil && ask.RequestRef != nil {
			return idx.cancelledRef(*ask.RequestRef)
		}
	case "dir_handoff":
		var ask DirHandoffAsk
		if stored, ok := idx.receipts[receiptKey{op, kind}]; ok && decodeCanonicalShape(stored.ask, &ask) == nil {
			return idx.cancelledRef(ask.IntentRef)
		}
	case "dir_prepare":
		var ask DirPrepareAsk
		if stored, ok := idx.receipts[receiptKey{op, kind}]; ok && decodeCanonicalShape(stored.ask, &ask) == nil {
			return idx.cancelledRef(ask.IntentRef)
		}
	case "dir_identity":
		var ask DirIdentityAsk
		if stored, ok := idx.receipts[receiptKey{op, kind}]; ok && decodeCanonicalShape(stored.ask, &ask) == nil {
			return idx.cancelledRef(ask.PrepareRef)
		}
	case "load_intent":
		var ask LoadIntentAsk
		if stored, ok := idx.receipts[receiptKey{op, kind}]; ok && decodeCanonicalShape(stored.ask, &ask) == nil {
			return idx.cancelledRef(ask.RestoreRef)
		}
	}
	return false
}

// cancelledRef reports whether the record a reference names belongs to a
// cancelled request or to a cancelled directory lane.
func (idx *index) cancelledRef(ref RecordRef) bool {
	info, err := idx.resolveRef(ref)
	return err == nil && idx.cancelledOwner(info.Op, info.Kind)
}

// checkOwnerRecordLive refuses a record whose owner record was cancelled.
func (idx *index) checkOwnerRecordLive(info recordInfo) error {
	if idx.cancelledOwner(info.Op, info.Kind) {
		return fmt.Errorf("the %s %q belongs to a cancelled request: %w", info.Kind, info.Op, ErrBranchCancelled)
	}
	return nil
}

// checkOwnerLive refuses a record whose owner was cancelled. The owner is
// the record of one of the kinds under the operation; its own references
// decide whether it belongs to a cancelled request.
func (idx *index) checkOwnerLive(op string, kinds ...string) error {
	for _, kind := range kinds {
		if _, ok := idx.ext.records[recordKey(op, kind)]; !ok {
			continue
		}
		return idx.checkOwnerRecordLive(recordInfo{Op: op, Kind: kind})
	}
	return nil
}

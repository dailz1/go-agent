package fileversion

import "fmt"

// The intent lane of the write service.
//
// The intent of one write is the record that holds its inputs: the path,
// the action, the expected state, the candidate, the credential, the grant
// and the copy. A replay compares with it, so a call that asks for another
// change under a spent ordinal is refused instead of answered with the
// receipt of the first one.

// intentAsk returns the intent of one ordinal of the write lane.
func intentAsk(idx *index, op OperationID, ordinal uint64) (*WriteIntentAsk, bool) {
	r, ok := idx.receipts[receiptKey{writeOpID(op, writePurposeIntent, ordinal), writePurposeIntent}]
	if !ok {
		return nil, false
	}
	var ask WriteIntentAsk
	if err := decodeCanonicalShape(r.ask, &ask); err != nil {
		return nil, false
	}
	return &ask, true
}

// sameIntent reports whether the stored intent of one write asks for the
// same change as the request. The intent holds the inputs of the write:
// the path, the action, the expected state, the candidate, the credential,
// the grant and the copy.
func sameIntent(stored *WriteIntentAsk, plan writePlan, req WriteRequest) bool {
	if stored.Path != plan.path || stored.Action != plan.action {
		return false
	}
	if stored.OwnerOp != req.Operation || stored.Ordinal != req.Ordinal {
		return false
	}
	if stored.Copy != plan.copy || stored.GrantID != req.Grant.GrantID {
		return false
	}
	if !sameFileState(stored.ExpectedOld, plan.old) {
		return false
	}
	if !sameFileState(stored.CandidateNew, plan.candidate) {
		return false
	}
	if stored.Read.ReadID != req.Read.ReadID || stored.Read.Path != req.Read.Path {
		return false
	}
	if stored.Read.HostRunNo != req.Read.HostRunNo || stored.Read.Copy != req.Read.Copy {
		return false
	}
	if !sameFileState(stored.Read.State, req.Read.State) {
		return false
	}
	if (stored.PreviousVerifiedOrdinal == nil) != (plan.previous == nil) {
		return false
	}
	if stored.PreviousVerifiedOrdinal != nil && *stored.PreviousVerifiedOrdinal != *plan.previous {
		return false
	}
	return true
}

// previousWrite returns the last verified write of the path before the
// ordinal and the state it left behind. A write that follows expects that
// state and a credential that stands for it. The ordinal itself is never
// the predecessor: a replay of it compares with the intent it already
// holds.
func previousWrite(idx *index, op OperationID, target string, ordinal uint64) (*uint64, FileState, error) {
	for prev := ordinal - 1; prev > 0; prev-- {
		state, ok := idx.ext.intents[intentKey(string(op), prev)]
		if !ok || state.Path != target || !state.Verified {
			continue
		}
		ask, ok := receiptOf(idx, op, prev)
		if !ok || ask.NewF == nil {
			return nil, FileState{}, fmt.Errorf(
				"fileversion: the verified write %d of %q has no receipt: %w", prev, target, ErrCorruptLog)
		}
		found := prev
		return &found, *ask.NewF, nil
	}
	return nil, FileState{}, nil
}

// blockedWrite reports whether an earlier write of the operation ended
// indeterminate. Such a write stops the writes that follow it.
func blockedWrite(idx *index, op OperationID, ordinal uint64) (bool, error) {
	for prev := ordinal; prev > 0; prev-- {
		ask, ok := receiptOf(idx, op, prev)
		if !ok {
			continue
		}
		if ask.Status == writeStatusIndeterminate {
			return true, nil
		}
	}
	return false, nil
}

// checkDesiredState compares the proposed state with the state the
// approval wanted. An absence carries no mode and no size, so only the
// kind of the entry is compared for it.
func checkDesiredState(req WriteRequest, plan *writePlan) error {
	desired := req.Row.DesiredF
	if desired == nil {
		return nil
	}
	if desired.Type != plan.proposed.Type {
		return fmt.Errorf("fileversion: the approval wants %q, the write proposes %q: %w",
			desired.Type, plan.proposed.Type, ErrApprovalStale)
	}
	if desired.Type == fileTypeAbsent {
		return nil
	}
	if desired.Blob != nil && (plan.candidate.Blob == nil || *desired.Blob != *plan.candidate.Blob) {
		return fmt.Errorf("fileversion: the approval wants the object %s, the write proposes %s: %w",
			*desired.Blob, blobName(plan.candidate.Blob), ErrApprovalStale)
	}
	if desired.Mode != plan.proposed.Mode {
		return fmt.Errorf("fileversion: the approval wants the mode %o, the write proposes %o: %w",
			desired.Mode, plan.proposed.Mode, ErrApprovalStale)
	}
	if desired.Size != plan.proposed.Size {
		return fmt.Errorf("fileversion: the approval wants %d bytes, the write proposes %d: %w",
			desired.Size, plan.proposed.Size, ErrApprovalStale)
	}
	return nil
}

// candidateState is the state the write proposes. The content object of a
// file write is the hash of the proposed bytes, so it is known before the
// bytes are staged.
func candidateState(action string, req WriteRequest) FileState {
	switch action {
	case writeActionDelete:
		return FileState{Type: fileTypeAbsent}
	case writeActionEnsureParent:
		return FileState{Type: fileTypeDirectory, Mode: req.Mode}
	default:
		digest := newObjectDigest(blobKind)
		digest.Write(req.Data)
		var hash Hash
		digest.Sum(hash[:0])
		blob := hash.String()
		return FileState{Type: fileTypeRegular, Blob: &blob, Size: uint64(len(req.Data)), Mode: req.Mode}
	}
}

// sameFileState reports whether two states describe the same entry. An
// absent state has no content object, and a regular file always has one.
func sameFileState(a, b FileState) bool {
	if a.Type != b.Type || a.Size != b.Size || a.Mode != b.Mode {
		return false
	}
	if (a.Blob == nil) != (b.Blob == nil) {
		return false
	}
	if a.Blob != nil && *a.Blob != *b.Blob {
		return false
	}
	return true
}

package fileversion

import "fmt"

// The authority of a switch lane, read again wherever an effect of the
// lane lands: the operation was not cancelled in the meantime, no other
// lane of the same conflict started, and the exits of the duty still
// prove what the plan was admitted under. Each check reads the
// projection, so it runs under the project lock of the transaction that
// lands the effect, or under the reader gate before the first reservation.

func operationCancelled(idx *index, op OperationID) bool {
	if state, live := idx.ext.switches[string(op)]; live && state.Stage == "cancelled" {
		return true
	}
	if state, live := idx.ext.dirs[string(op)]; live && state.Stage == "cancelled" {
		return true
	}
	return false
}

func checkOperationNotCancelled(idx *index, op OperationID) error {
	if operationCancelled(idx, op) {
		return fmt.Errorf("fileversion: the request of %q was cancelled: %w", op, ErrBranchCancelled)
	}
	return nil
}

func checkLaneFree(idx *index, conflictRef *RecordRef, own OperationID) error {
	if conflictRef == nil {
		return nil
	}
	info, err := idx.resolveRef(*conflictRef)
	if err != nil {
		return fmt.Errorf("fileversion: the conflict of %q does not resolve: %w", own, err)
	}
	return checkNoLiveChild(idx, info, string(own))
}

func checkConflictDutyExits(idx *index, duty ObligationID, sourceC CopyState) error {
	latest, _, err := checkDutyExits(idx, duty)
	if err != nil {
		return err
	}
	if latest.ask.ExitClass == "" || latest.ask.LastC != sourceC {
		return fmt.Errorf("fileversion: the exit of the duty %q records the class %q at the copy %q generation %d, "+
			"the lane names %q generation %d: %w", duty, latest.ask.ExitClass,
			latest.ask.LastC.CopyID, latest.ask.LastC.Generation, sourceC.CopyID, sourceC.Generation, ErrInvalid)
	}
	return checkDutySessionSettled(idx, duty, nil)
}

func checkSwitchLaneAuthority(idx *index, op OperationID, conflictRef *RecordRef, duty ObligationID, sourceC CopyState) error {
	if err := checkOperationNotCancelled(idx, op); err != nil {
		return err
	}
	if err := checkLaneFree(idx, conflictRef, op); err != nil {
		return err
	}
	if conflictRef == nil {
		return nil
	}
	return checkConflictDutyExits(idx, duty, sourceC)
}

func checkOperationCancellable(idx *index, op OperationID) error {
	for _, landed := range [][2]string{
		{string(switchCommitOp(op)), "switch_commit"},
		{string(op) + ":adopt", "bind"},
	} {
		if _, ok := idx.ext.records[recordKey(landed[0], landed[1])]; ok {
			return fmt.Errorf("fileversion: the switch %q landed: %w", op, ErrInvalid)
		}
	}
	if _, armed := idx.ext.records[recordKey(string(switchPrepareOp(op)), "restore_prepared")]; armed {
		return fmt.Errorf("fileversion: the switch %q is armed: reconcile its writes before cancelling it: %w", op, ErrRecoveryRequired)
	}
	return nil
}

func checkBranchDutyExits(idx *index, ask *DirIntentAsk) error {
	if ask.ConflictRef == nil || ask.Obligation == nil {
		return nil
	}
	return checkConflictDutyExits(idx, *ask.Obligation, ask.Copy)
}

func checkBranchIntentExits(idx *index, op OperationID) error {
	stored, ok := idx.receipts[receiptKey{string(op), "dir_intent"}]
	if !ok {
		return nil
	}
	var ask DirIntentAsk
	if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
		return err
	}
	return checkBranchDutyExits(idx, &ask)
}

package fileversion

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"unicode/utf8"
)

// The receipts of the write lane.
//
// The receipt of one write is the last thing that becomes durable. It
// names the operation and the ordinal, so the caller can ask for it again
// and get the same answer. The intent and the receipt of one write are
// two records under two derived operation IDs, so the second write of an
// operation never collides with the first.

// appendReceipt appends the terminal receipt of the write.
func (w *Workspace) appendReceipt(plan writePlan, req WriteRequest, receipt WriteReceipt) error {
	ask := &ActualWriteAsk{
		Project:           w.project,
		OwnerOp:           req.Operation,
		Copy:              plan.copy,
		Ordinal:           req.Ordinal,
		Path:              plan.path,
		Action:            plan.action,
		OldF:              receipt.Old,
		NewF:              receipt.New,
		OldIdentity:       receipt.OldIdentity,
		InstalledIdentity: receipt.InstalledIdentity,
		CheckOld:          receipt.CheckOld,
		MutationResult:    receipt.MutationResult,
		ReadbackResult:    receipt.ReadbackResult,
		DirSyncResult:     receipt.DirSyncResult,
		Status:            receipt.Status,
		Error:             receipt.Error,
	}
	out := &ActualWriteOut{AtUTCns: timeNow().UnixNano()}
	return w.appendWriteRecord(writePurposeReceipt, req.Operation, req.Ordinal, ask, out, stagedCandidate{})
}

// appendWriteRecord appends one write lane record under the derived
// operation ID of the write. The caller holds the project lock.
func (w *Workspace) appendWriteRecord(purpose string, owner OperationID, ordinal uint64, ask RecordAsk, out RecordOut, staged stagedCandidate) error {
	if err := emptyAssignmentArrays(out); err != nil {
		return err
	}
	askBytes, err := encodeCanonical(ask)
	if err != nil {
		return fmt.Errorf("fileversion: encode the %s ask: %w", purpose, err)
	}
	outBytes, err := encodeCanonical(out)
	if err != nil {
		return fmt.Errorf("fileversion: encode the %s result: %w", purpose, err)
	}
	prepared, err := prepareRecord(record{
		Seq: w.store.idx.seq + 1, Fmt: logFormat,
		Op: writeOpID(owner, purpose, ordinal), Step: purpose, Kind: purpose,
		Ask: askBytes, Out: outBytes,
	})
	if err != nil {
		return err
	}
	objects := map[Hash]stagedObject{}
	if staged.tmp != "" {
		objects[staged.hash] = stagedObject{tmp: staged.tmp, raw: staged.raw, stored: staged.stored}
		_, added, err := w.store.planPublication(objects)
		if err != nil {
			return err
		}
		if err := w.store.admit(added); err != nil {
			return err
		}
	}
	_, err = w.store.commitRecord(prepared, nil, objects)
	return err
}

// WriteReceiptAt returns the receipt of one write of one operation. The
// receipt is read from the log, so it survives a reopen.
func (w *Workspace) WriteReceiptAt(ctx context.Context, op OperationID, ordinal uint64) (WriteReceipt, bool, error) {
	var receipt WriteReceipt
	var found bool
	err := w.withProject(ctx, func(idx *index) error {
		ask, ok := receiptOf(idx, op, ordinal)
		if !ok {
			return nil
		}
		found = true
		receipt = receiptFromAsk(ask)
		return nil
	})
	if err != nil {
		return WriteReceipt{}, false, err
	}
	return receipt, found, nil
}

// storedReceipt returns the receipt of one write of one operation as the
// log holds it. It answers after the store reconciled the log, so a write
// whose receipt was lost is told apart from one that never happened.
func (w *Workspace) storedReceipt(op OperationID, ordinal uint64) (WriteReceipt, bool) {
	var receipt WriteReceipt
	var found bool
	err := w.withProject(context.Background(), func(idx *index) error {
		ask, ok := receiptOf(idx, op, ordinal)
		if !ok {
			return nil
		}
		found = true
		receipt = receiptFromAsk(ask)
		return nil
	})
	if err != nil {
		return WriteReceipt{}, false
	}
	return receipt, found
}

// writeOpID derives the operation ID of one write record. The ID names the
// owner operation, the purpose and the ordinal, so two ordinals of one
// operation never share a record.
func writeOpID(owner OperationID, purpose string, ordinal uint64) string {
	digest := sha256.New()
	write := func(part []byte) {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(part)))
		digest.Write(length[:])
		digest.Write(part)
	}
	write([]byte(owner))
	write([]byte(purpose))
	var ordinalBytes [8]byte
	binary.BigEndian.PutUint64(ordinalBytes[:], ordinal)
	digest.Write(ordinalBytes[:])
	return hex.EncodeToString(digest.Sum(nil))
}

// receiptOf returns the receipt of one ordinal of the write lane.
func receiptOf(idx *index, op OperationID, ordinal uint64) (*ActualWriteAsk, bool) {
	r, ok := idx.receipts[receiptKey{writeOpID(op, writePurposeReceipt, ordinal), writePurposeReceipt}]
	if !ok {
		return nil, false
	}
	var ask ActualWriteAsk
	if err := decodeCanonicalShape(r.ask, &ask); err != nil {
		return nil, false
	}
	return &ask, true
}

// blobName renders the content object of a file state.
func blobName(blob *string) string {
	if blob == nil {
		return "none"
	}
	return *blob
}

// receiptFromAsk renders the receipt of a record.
func receiptFromAsk(ask *ActualWriteAsk) WriteReceipt {
	return WriteReceipt{
		Operation:         ask.OwnerOp,
		Ordinal:           ask.Ordinal,
		Path:              ask.Path,
		Action:            ask.Action,
		Status:            ask.Status,
		Old:               ask.OldF,
		New:               ask.NewF,
		OldIdentity:       ask.OldIdentity,
		InstalledIdentity: ask.InstalledIdentity,
		CheckOld:          ask.CheckOld,
		MutationResult:    ask.MutationResult,
		ReadbackResult:    ask.ReadbackResult,
		DirSyncResult:     ask.DirSyncResult,
		Error:             ask.Error,
	}
}

// receiptDetail renders the bounded detail of a receipt.
func receiptDetail(receipt WriteReceipt) string {
	if receipt.Error == nil {
		return "no detail"
	}
	return receipt.Error.BoundedDetail
}

// writeError describes a failure in the bounded detail of a record.
func writeError(err error) *ErrDetail {
	code := "writeFailed"
	switch {
	case errors.Is(err, ErrWriteConflict):
		code = "conflict"
	case errors.Is(err, ErrStaleRead):
		code = "staleRead"
	case errors.Is(err, ErrUnsupportedPathType):
		code = "unsupportedPath"
	case errors.Is(err, ErrUnreadablePreimage):
		code = "unreadablePreimage"
	case errors.Is(err, ErrApprovalRequired), errors.Is(err, ErrApprovalStale):
		code = "approval"
	case errors.Is(err, ErrOutputLimit):
		code = "outputLimit"
	}
	return &ErrDetail{Code: code, Phase: "write", BoundedDetail: boundDetail(err.Error())}
}

// receiptError reports the refusal of a write that did not end verified.
func receiptError(receipt WriteReceipt) error {
	if receipt.Status == writeStatusIndeterminate {
		return fmt.Errorf("fileversion: the write of %q is indeterminate (%s): %w",
			receipt.Path, receiptDetail(receipt), ErrRecoveryRequired)
	}
	if receipt.Error != nil {
		return fmt.Errorf("fileversion: the write of %q was refused (%s): %w",
			receipt.Path, receipt.Error.Code, ErrWriteConflict)
	}
	return fmt.Errorf("fileversion: the write of %q was refused: %w", receipt.Path, ErrWriteConflict)
}

// boundDetail shortens a description to the bound of a record.
func boundDetail(text string) string {
	const limit = 200
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	runes := []rune(text)
	return string(runes[:limit]) + "..."
}

package fileversion

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
)

// The mutation of one write.
//
// The comparison happens at the mutation point: the live bytes are read
// through the descriptor of the live file and compared with the committed
// old object byte for byte, and the name is checked against the
// descriptor. Nothing is logged, synced, approved or handed to another
// goroutine between the comparison and the mutation. The installation is
// verified through the descriptor it was installed with, never through a
// later read of the name.

// The verdicts of the steps of one write.
const (
	writeCheckMatched    = "matched"
	writeCheckMismatched = "mismatched"
	writeCheckUnknown    = "unknown"
	writeMutationOK      = "ok"
	writeMutationRefused = "refused"
	writeMutationFailed  = "failed"
	writeReadbackOK      = "verified"
	writeReadbackFailed  = "failed"
	writeReadbackSkipped = "skipped"
	writeDirSyncOK       = "ok"
	writeDirSyncFailed   = "failed"
	writeDirSyncSkipped  = "skipped"
)

// writeApply runs the bounded part of one write: the comparison, the
// mutation and the immediate verification. It is a package seam, so a test
// can observe how the work of a write is scheduled.
var writeApply = func(apply func() error) error { return apply() }

// applyAndReceipt compares, mutates, verifies and records the write. The
// project lock is held from the comparison until the receipt is durable.
func (w *Workspace) applyAndReceipt(ctx context.Context, plan writePlan, req WriteRequest, dir writeDir, temp *preparedTemp, candidate FileState) (WriteReceipt, error) {
	receipt := WriteReceipt{
		Operation: req.Operation, Ordinal: req.Ordinal, Path: plan.path, Action: plan.action,
		Old: plan.old, Status: writeStatusNotWritten,
		CheckOld: writeCheckUnknown, MutationResult: writeMutationRefused,
		ReadbackResult: writeReadbackSkipped, DirSyncResult: writeDirSyncSkipped,
	}
	err := w.withProject(ctx, func(idx *index) error {
		if req.laneGuard != nil {
			if err := req.laneGuard(idx); err != nil {
				return err
			}
		}
		if err := writeApply(func() error {
			w.applyWrite(plan, dir, temp, candidate, &receipt)
			return nil
		}); err != nil {
			return err
		}
		return w.appendReceipt(plan, req, receipt)
	})
	if err != nil {
		// The receipt may have survived a failed append: the store
		// reconciles the log before the answer is decided.
		if stored, found := w.storedReceipt(req.Operation, req.Ordinal); found && stored.Verified() {
			return stored, nil
		}
		if receipt.Status == writeStatusVerified {
			receipt.Status = writeStatusIndeterminate
		}
		if receipt.Status == writeStatusIndeterminate {
			return receipt, fmt.Errorf("fileversion: the write of %q is indeterminate (%s): %w: %w",
				receipt.Path, receiptDetail(receipt), ErrRecoveryRequired, err)
		}
		return receipt, err
	}
	if !receipt.Verified() {
		return receipt, receiptError(receipt)
	}
	return receipt, nil
}

// applyWrite performs the comparison, the mutation and the verification.
// The receipt carries the verdict of every step.
func (w *Workspace) applyWrite(plan writePlan, dir writeDir, temp *preparedTemp, candidate FileState, receipt *WriteReceipt) {
	old, identity, err := w.compareOld(dir, plan)
	if err != nil {
		receipt.CheckOld = writeCheckMismatched
		receipt.Error = writeError(err)
		return
	}
	if old != nil {
		defer old.Close()
	}
	receipt.OldIdentity = identity
	receipt.CheckOld = writeCheckMatched
	if err := mutateTarget(dir, plan, temp); err != nil {
		receipt.MutationResult = writeMutationFailed
		receipt.Error = writeError(err)
		return
	}
	receipt.MutationResult = writeMutationOK
	installed, err := verifyInstall(dir, plan, temp)
	if err != nil {
		receipt.ReadbackResult = writeReadbackFailed
		receipt.Status = writeStatusIndeterminate
		receipt.Error = writeError(err)
		return
	}
	receipt.InstalledIdentity = installed
	receipt.ReadbackResult = writeReadbackOK
	if err := w.syncDirectoryChain(plan, dir); err != nil {
		receipt.DirSyncResult = writeDirSyncFailed
		receipt.Status = writeStatusIndeterminate
		receipt.Error = writeError(err)
		return
	}
	receipt.DirSyncResult = writeDirSyncOK
	newState := candidate
	if plan.action == writeActionDelete {
		newState = FileState{Type: fileTypeAbsent}
	}
	receipt.New = &newState
	receipt.Status = writeStatusVerified
}

// compareOld reads the live file and compares it with the committed old
// object. It returns the descriptor of the live file, which stays open
// until the mutation is done.
func (w *Workspace) compareOld(dir writeDir, plan writePlan) (writeHandle, string, error) {
	if plan.old.Type == fileTypeAbsent {
		if _, err := dir.Lstat(plan.name); err == nil {
			return nil, "", fmt.Errorf("fileversion: the path %q is already there: %w", plan.path, ErrWriteConflict)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, "", fmt.Errorf("fileversion: the path %q may not be stat'ed: %w", plan.path, err)
		}
		return nil, "", nil
	}
	file, err := dir.Open(plan.name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, "", fmt.Errorf("fileversion: the path %q is gone: %w", plan.path, ErrWriteConflict)
		}
		return nil, "", fmt.Errorf("fileversion: the path %q may not be opened: %w", plan.path, err)
	}
	identity, err := checkLiveEntry(dir, plan, file)
	if err != nil {
		file.Close()
		return nil, "", err
	}
	data, err := io.ReadAll(io.NewSectionReader(file, 0, maxDecodeBytes+1))
	if err != nil {
		file.Close()
		return nil, "", fmt.Errorf("fileversion: the path %q may not be read: %w", plan.path, err)
	}
	if int64(len(data)) > maxDecodeBytes {
		file.Close()
		return nil, "", fmt.Errorf("fileversion: the path %q is larger than the decode cap: %w",
			plan.path, ErrUnreadablePreimage)
	}
	same, err := w.sameAsOld(data, plan.old)
	if err != nil {
		file.Close()
		return nil, "", err
	}
	if !same {
		file.Close()
		return nil, "", fmt.Errorf("fileversion: the bytes of %q differ from the committed state: %w",
			plan.path, ErrWriteConflict)
	}
	return file, identity, nil
}

// checkLiveEntry checks that the name still names the file that was
// opened and that its permission bits are the recorded ones.
func checkLiveEntry(dir writeDir, plan writePlan, file writeHandle) (string, error) {
	opened, err := file.Stat()
	if err != nil {
		return "", fmt.Errorf("fileversion: the path %q may not be stat'ed: %w", plan.path, err)
	}
	named, err := dir.Lstat(plan.name)
	if err != nil {
		return "", fmt.Errorf("fileversion: the path %q may not be stat'ed: %w", plan.path, err)
	}
	openID, okOpen := identityOf(opened)
	nameID, okName := identityOf(named)
	if !okOpen || !okName {
		return "", fmt.Errorf("fileversion: the identity of %q is not available: %w", plan.path, ErrUnsupported)
	}
	if openID != nameID {
		return "", fmt.Errorf("fileversion: the path %q was replaced: %w", plan.path, ErrWriteConflict)
	}
	if uint32(opened.Mode().Perm()) != plan.old.Mode {
		return "", fmt.Errorf("fileversion: the mode of %q is %o, not %o: %w",
			plan.path, opened.Mode().Perm(), plan.old.Mode, ErrWriteConflict)
	}
	return openID, nil
}

// sameAsOld compares the live bytes with the committed old object.
func (w *Workspace) sameAsOld(data []byte, old FileState) (bool, error) {
	if old.Blob == nil || *old.Blob == "" {
		return false, fmt.Errorf("fileversion: the expected state has no content object: %w", ErrUnreadablePreimage)
	}
	same, err := w.sameAsBase(data, old)
	if err != nil {
		return false, fmt.Errorf("fileversion: read the committed object: %w: %w", ErrUnreadablePreimage, err)
	}
	return same, nil
}

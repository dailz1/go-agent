//go:build linux && amd64

package fileversion

// This file holds the seal of the stage.
//
// The copy of the stage may only be read when the operation sealed it
// importable. The seal is written after the content of the copy and its
// directory chain are synced, and it names the identity of the copy and
// the digest of its content. The extraction reads the copy only when the
// seal is there, the identity still holds and the content still has the
// digest the seal carries: a writer that touched the copy after the seal
// is visible, and the trusted materializer is no writer either.

import (
	"fmt"
)

// verifyStageSeal checks the importable seal of the operation.
//
// The seal is written after the content of the copy and its directory
// chain are synced, so it names the identity of the copy and the digest
// of its content. The extraction reads the copy only when the seal is
// there, the identity still holds and the content still has the digest
// the seal carries: a writer that touched the copy after the seal is
// visible, and the trusted materializer is no writer either.
func (s *Stage) verifyStageSeal(seal ProducerSeal) error {
	ledger, err := NewStageLedger(s.control, s.scope)
	if err != nil {
		return err
	}
	importable, found, err := ledger.ReadImportableSeal(seal.SealID())
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: the stage of the operation was never sealed importable", ErrStopPending)
	}
	if importable.SlotPath != s.tree {
		return fmt.Errorf("%w: the importable seal names the stage %s, not %s",
			ErrRootChanged, importable.SlotPath, s.tree)
	}
	s.mu.Lock()
	admitted := s.platform.slot
	s.mu.Unlock()
	if admitted.Path != "" {
		if err := admitStageSlot(admitted, s.cfg.ServiceUID); err != nil {
			return err
		}
	}
	device, inode, err := stageSlotIdentityOf(s.tree)
	if err != nil {
		return fmt.Errorf("the identity of the stage cannot be read: %w", err)
	}
	if device != importable.SlotDevice || inode != importable.SlotInode {
		return fmt.Errorf("%w: the stage is not the one that was sealed", ErrRootChanged)
	}
	digest, entries, err := stageSlotDigest(s.tree)
	if err != nil {
		return fmt.Errorf("the digest of the stage cannot be computed: %w", err)
	}
	if digest != importable.Digest || entries != importable.Entries {
		return fmt.Errorf("%w: the stage holds %d entries and no longer holds the sealed content",
			ErrInvalid, entries)
	}
	return nil
}

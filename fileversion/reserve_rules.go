package fileversion

import (
	"context"
	"fmt"
)

// The rules of a reservation: the classes the host can serve, the debit of
// the project and the rules of the release and of the retry.
//
// The debit is what the project has already spent: the content the arena
// of the class holds, the published bytes of the repository and the
// reservations that are not spent yet. Two operations cannot spend the
// same bytes, and the repository class shares the quota of the store.
//
// The release refuses to come early. The terminal state must be durable in
// the log and no pending record may still hold the reservation, because a
// writer that still holds it can still write into the space.
//
// The retry answers with the result that already committed. A reservation
// that is asked for twice must not take the space twice.

// The debit of the project and the rules of the release.
//
// The debit is what the project has already spent: the content the arena
// of the class holds, the published bytes of the repository and the
// reservations that are not spent yet. Two operations cannot spend the
// same bytes, and the repository class shares the quota of the store.
//
// The release refuses to come early. The terminal state must be durable in
// the log and no pending record may still hold the reservation, because a
// writer that still holds it can still write into the space.

// checkBudget refuses a reservation the project cannot pay for.
//
// The arena is budgeted exclusively: everything the arena already holds
// counts against the budget, so a reservation is never admitted on an
// arena that is full. The inode budget counts the inodes that the live
// reservations of the class asked for; the log holds that number, so the
// budget holds across a reopen. The repository class also shares the
// quota of the store.
func (m *CapacityManager) checkBudget(ctx context.Context, s *Store, allocs []Allocation, arenas map[string]CapacityArena) error {
	need := map[string]int64{}
	inodes := map[string]uint64{}
	for _, alloc := range allocs {
		need[alloc.Class] += alloc.AllocatedBytes + reservationMetadataBytes
		inodes[alloc.Class] += alloc.AllocatedInodes + reservationOverheadInodes
	}
	heldInodes := map[string]uint64{}
	var outstanding, published, quota int64
	err := s.withReadIndex(ctx, func(idx *index) error {
		for _, state := range idx.ext.reservations {
			if state.Released {
				continue
			}
			heldInodes[state.Class] += state.Inodes + reservationOverheadInodes
			if state.Class != "repository" {
				continue
			}
			spent := int64(0)
			if res, ok := m.live[state.ID]; ok {
				spent = res.spent
			}
			outstanding += state.Bytes - spent
		}
		published, quota = s.total, s.info.quota
		return nil
	})
	if err != nil {
		return err
	}
	for class, arena := range arenas {
		held, err := s.arenaUsage(arena)
		if err != nil {
			return err
		}
		if arena.Capacity > 0 && held+need[class] > arena.Capacity {
			return fmt.Errorf("fileversion: the %s arena holds %d bytes and the reservation needs %d, more than the budget %d: %w",
				class, held, need[class], arena.Capacity, ErrReserveUnavailable)
		}
		if arena.MaxInodes > 0 && heldInodes[class]+inodes[class] > arena.MaxInodes {
			return fmt.Errorf("fileversion: the %s arena holds %d inodes and the reservation needs %d, more than the budget %d: %w",
				class, heldInodes[class], inodes[class], arena.MaxInodes, ErrReserveUnavailable)
		}
	}
	if quota < 0 {
		return nil
	}
	if published+outstanding+need["repository"] > quota {
		return fmt.Errorf("fileversion: the repository holds %d bytes, the reservations %d and the new one %d, more than the quota %d: %w",
			published, outstanding, need["repository"], quota, ErrReserveUnavailable)
	}
	return nil
}

// checkRelease refuses a release that comes too early: the terminal state
// must be durable and the writers of the reservation must be excluded.
func (m *CapacityManager) checkRelease(ctx context.Context, s *Store, ask ReserveReleaseAsk) error {
	return s.withReadIndex(ctx, func(idx *index) error {
		info, err := idx.resolveRef(ask.TerminalRef)
		if err != nil {
			return fmt.Errorf("fileversion: the release names no durable terminal state: %w", ErrInvalid)
		}
		if !terminalKindIsTerminal(info.Kind) {
			return fmt.Errorf("fileversion: the release names the %s record, which is not a terminal state: %w",
				info.Kind, ErrInvalid)
		}
		for _, id := range ask.ReservationIDs {
			own := holderKey{Op: reservationHolderKey(id)}
			for _, class := range []string{reservationSeat, reservationStage} {
				for holder := range idx.ext.resPins[class+"/"+id] {
					if holder == own {
						continue
					}
					return fmt.Errorf("fileversion: the reservation %q is still held by %q: %w",
						id, holder.Op, ErrInvalid)
				}
			}
		}
		return nil
	})
}

// arenasFor returns the arena of every allocation and refuses the classes
// the host cannot serve.
func (m *CapacityManager) arenasFor(allocs []Allocation) (map[string]CapacityArena, error) {
	arenas := make(map[string]CapacityArena, len(allocs))
	for _, alloc := range allocs {
		arena, ok := m.plan.arenaOf(alloc.Class)
		if !ok {
			return nil, fmt.Errorf("fileversion: unknown allocation class %q: %w", alloc.Class, ErrInvalid)
		}
		if arena.Root == "" {
			return nil, fmt.Errorf("fileversion: the %s class has no arena: %w", alloc.Class, ErrUnsupported)
		}
		if !arena.Enforce {
			return nil, fmt.Errorf("fileversion: the host cannot enforce the bounds of the %s class: %w",
				alloc.Class, ErrUnsupported)
		}
		if alloc.Class == "recovery" && !arena.Protect {
			return nil, fmt.Errorf("fileversion: the host cannot protect the recovery space: %w", ErrUnsupported)
		}
		if alloc.FsID != arena.FsID || alloc.ArenaID != arena.ArenaID {
			return nil, fmt.Errorf("fileversion: the allocation %q names another arena: %w",
				alloc.ReservationID, ErrInvalid)
		}
		arenas[alloc.Class] = arena
	}
	return arenas, nil
}

// priorResult returns the result of a reservation that already committed.
// A retry of the same operation with the same ask must not reserve the
// space a second time; an ask that differs is a mismatch.
func (m *CapacityManager) priorResult(ctx context.Context, s *Store, op string, ask ReserveAsk) (*ReserveOut, error) {
	askBytes, err := encodeCanonical(ask)
	if err != nil {
		return nil, fmt.Errorf("fileversion: encode ask: %w", err)
	}
	var prior receipt
	err = s.withReadIndex(ctx, func(idx *index) error {
		var err error
		prior, err = idx.lookupReceipt(op, "reserve", "reserve", askBytes)
		return err
	})
	if err != nil {
		return nil, err
	}
	if prior.seq == 0 {
		return nil, nil
	}
	out := &ReserveOut{}
	if err := DecodeOut(prior.out, out); err != nil {
		return nil, err
	}
	return out, nil
}

package fileversion

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
)

// arenaOf returns the arena of a class.
func (p CapacityPlan) arenaOf(class string) (CapacityArena, bool) {
	switch class {
	case "repository":
		return p.Repository, true
	case "workspace":
		return p.Workspace, true
	case "stage":
		return p.Stage, true
	case "recovery":
		return p.Recovery, true
	}
	return CapacityArena{}, false
}

// arenas lists the arenas of the plan.
func (p CapacityPlan) arenas() []CapacityArena {
	return []CapacityArena{p.Repository, p.Workspace, p.Stage, p.Recovery}
}

// admit is the admission of a write of need bytes, with the destination
// when the caller knows it.
func (m *CapacityManager) admit(ctx context.Context, s *Store, ids []string, need int64, destination string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(ids) == 0 {
		return fmt.Errorf("fileversion: no reservation covers the write: %w", ErrReserveUnavailable)
	}
	states := make([]*reservationState, 0, len(ids))
	err := s.withReadIndex(ctx, func(idx *index) error {
		for _, id := range ids {
			state, ok := idx.ext.reservations[id]
			if !ok || state.Released {
				return fmt.Errorf("fileversion: the reservation %q is not live: %w", id, ErrReserveUnavailable)
			}
			states = append(states, state)
		}
		return nil
	})
	if err != nil {
		return err
	}
	var covered int64
	for i, state := range states {
		res, err := m.hold(s, ids[i], state)
		if err != nil {
			return err
		}
		covered += state.Bytes - res.spent
	}
	if covered < need {
		return fmt.Errorf("fileversion: the reservations cover %d bytes, the write needs %d: %w",
			covered, need, ErrReserveUnavailable)
	}
	return m.checkRoom(s, states, ids, need, destination)
}

// checkRoom refuses a write that the arena of the destination has no room
// for. The write is covered when it goes into the reserved space of one of
// the reservations; without a known destination the arena of the operation
// must have the room.
func (m *CapacityManager) checkRoom(s *Store, states []*reservationState, ids []string, need int64, destination string) error {
	for i := range states {
		if res := m.live[ids[i]]; res != nil && res.path == destination {
			return nil
		}
	}
	arena := m.arenaOfPath(destination)
	if arena == nil && len(states) > 0 {
		first, _ := m.plan.arenaOf(states[0].Class)
		arena = &first
	}
	if arena == nil || arena.Root == "" {
		return nil
	}
	used, err := s.arenaUsage(*arena)
	if err != nil {
		return err
	}
	if arena.Capacity > 0 && used+need > arena.Capacity {
		return fmt.Errorf("fileversion: the %s arena holds %d bytes and the write needs %d, more than the budget %d: %w",
			arena.ArenaID, used, need, arena.Capacity, ErrReserveUnavailable)
	}
	return nil
}

// arenaOfPath returns the arena that holds a path.
func (m *CapacityManager) arenaOfPath(path string) *CapacityArena {
	for _, arena := range m.plan.arenas() {
		if arena.Root == "" {
			continue
		}
		if path == arena.Root || strings.HasPrefix(path, arena.Root+string(filepath.Separator)) {
			found := arena
			return &found
		}
	}
	return nil
}

// reservationIDs lists the IDs of the allocations in order.
func reservationIDs(allocs []Allocation) []string {
	ids := make([]string, 0, len(allocs))
	for _, alloc := range allocs {
		ids = append(ids, alloc.ReservationID)
	}
	return ids
}

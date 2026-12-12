package fileversion

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The physical capacity reservations.
//
// A reservation is a promise the store makes before an operation writes:
// the bytes the operation will need are already allocated on the filesystem
// that will hold them. The promise has three parts.
//
// The space. A placeholder file in the arena holds the reserved blocks:
// fallocate with FALLOC_FL_KEEP_SIZE allocates them, and the apparent size
// of the placeholder is then set to the reservation, so the size is the
// proof that the space is still there. The blocks are given back only by
// the release, which truncates the placeholder in place. The file is never
// removed while the reservation lives, so no ordinary writer can race for
// the freed blocks.
//
// The identity. The arena is a directory the host named. The store records
// the identity of the arena and of the placeholder and verifies both before
// it admits a write, so a reservation cannot be satisfied by another
// directory that took the place of the arena.
//
// The budget. The reservations of one project share the budget of their
// arena, and the debit of the project is the usage the class already
// carries plus the reservations that are not spent yet. A reservation that
// was converted into used bytes leaves the outstanding amount, so the same
// bytes are never counted twice.
//
// A sample of the free space is never a reservation. The space a write
// needs must be allocated before the write; measuring the free space
// leaves a window in which another writer takes the blocks.
//
// The rules of a reservation live in reserve_rules.go; the
// placeholders and their identity live in reserve_alloc.go.

const (
	// reservationMetadataBytes is the headroom every reservation keeps for
	// the metadata of its own placeholder: the directory entry, the inode
	// and the block map.
	reservationMetadataBytes = 4096

	// reservationOverheadInodes is the number of inodes a reservation holds
	// beyond the ones it asks for: its own placeholder.
	reservationOverheadInodes = 1

	// placeholderSuffix ends the name of a placeholder file. The sweep of
	// the arena recognizes the placeholders by it.
	placeholderSuffix = ".reserve"
)

// CapacityArena is one filesystem where the reservations of a class live.
//
// The host declares the arena because only the host knows which filesystem
// holds the object store, the workspace, the staging area or the recovery
// space. The store verifies the declaration: the arena must be a directory,
// the repository arena must sit on the filesystem of the repository, and
// the identity of the arena must not change while a reservation lives.
type CapacityArena struct {
	// FsID is the identity of the filesystem. Every allocation of the
	// class must name it.
	FsID string

	// Root is the directory that holds the placeholders of the arena.
	Root string

	// ArenaID names the arena inside the filesystem.
	ArenaID string

	// Enforce reports that the host enforces the byte and the inode bounds
	// of this arena. A class whose bounds the host cannot enforce is
	// refused with ErrUnsupported.
	Enforce bool

	// Protect reports that the host keeps the ordinary writers out of this
	// arena. The recovery space needs it.
	Protect bool

	// Capacity is the exclusive byte budget of the arena. Zero means that
	// the host states no budget.
	Capacity int64

	// MaxInodes is the exclusive inode budget of the arena. Zero means
	// that the host states no budget.
	MaxInodes uint64
}

// CapacityPlan is the host's declaration of the arena of every class and of
// what the host enforces in it.
type CapacityPlan struct {
	// Repository is the arena of the object store publication.
	Repository CapacityArena

	// Workspace is the arena of the workspace installation.
	Workspace CapacityArena

	// Stage is the arena of the staging area.
	Stage CapacityArena

	// Recovery is the arena of the recovery-dedicated space.
	Recovery CapacityArena
}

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

// capacityReservation is the physical state of one reservation. The log
// holds the durable facts; this holds the identity of the placeholders
// and the bytes that were converted into used bytes.
type capacityReservation struct {
	id          string
	class       string
	bytes       int64
	held        int64
	spent       int64
	transferred bool
	path        string
	rootDev     uint64
	rootIno     uint64
	fileDev     uint64
	fileIno     uint64
}

// CapacityManager holds the physical reservations of one project.
//
// The manager is the only place that decides whether an operation may
// write: the space the write needs must be reserved before the write.
type CapacityManager struct {
	mu   sync.Mutex
	plan CapacityPlan
	live map[string]*capacityReservation
}

// NewCapacityManager returns a manager that serves the given plan.
func NewCapacityManager(plan CapacityPlan) *CapacityManager {
	return &CapacityManager{plan: plan, live: make(map[string]*capacityReservation)}
}

// Reserve allocates the capacity of one operation and records it.
//
// The physical allocation comes first: a record that claims a reservation
// claims that the space is already there. The record follows the
// allocation, so a failure to allocate leaves the log untouched.
//
// A class whose arena the host cannot enforce, or whose recovery space the
// host cannot protect, is refused with ErrUnsupported. A class whose arena
// cannot hold the bytes is refused with ErrReserveUnavailable.
func (m *CapacityManager) Reserve(ctx context.Context, s *Store, op string, ask ReserveAsk) (ReserveOut, error) {
	if op == "" {
		return ReserveOut{}, fmt.Errorf("fileversion: the reservation has no operation: %w", ErrInvalid)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	prior, err := m.priorResult(ctx, s, op, ask)
	if err != nil {
		return ReserveOut{}, err
	}
	if prior != nil {
		return *prior, nil
	}
	arenas, err := m.arenasFor(ask.Allocations)
	if err != nil {
		return ReserveOut{}, err
	}
	if err := m.checkBudget(ctx, s, ask.Allocations, arenas); err != nil {
		return ReserveOut{}, err
	}
	created := make([]*capacityReservation, 0, len(ask.Allocations))
	for _, alloc := range ask.Allocations {
		res, err := m.allocate(s, alloc, arenas[alloc.Class])
		if err != nil {
			m.discard(s, created)
			return ReserveOut{}, err
		}
		created = append(created, res)
	}
	out := ReserveOut{AtUTCns: time.Now().UnixNano(), ReservationIDs: reservationIDs(ask.Allocations)}
	if _, _, err := s.AppendOperation(ctx, op, ask, &out); err != nil {
		m.discard(s, created)
		return ReserveOut{}, err
	}
	for _, res := range created {
		m.live[res.id] = res
	}
	return out, nil
}

// Release gives the space of the named reservations back.
//
// The release runs only after a durable terminal state and after the
// writers are excluded: no pending record may still hold the reservation.
// The record comes first, so a crash between the record and the free
// leaves the space held, which costs space but never lets a writer into
// space the log still holds.
func (m *CapacityManager) Release(ctx context.Context, s *Store, op string, ask ReserveReleaseAsk) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkRelease(ctx, s, ask); err != nil {
		return err
	}
	out := ReserveReleaseOut{AtUTCns: time.Now().UnixNano()}
	if _, _, err := s.AppendOperation(ctx, op, ask, &out); err != nil {
		return err
	}
	for _, id := range ask.ReservationIDs {
		m.free(s, id)
	}
	return nil
}

// Admit checks the capacity an operation needs before it writes.
//
// The named reservations must be live in the log, must still hold their
// space on the disk and must cover the bytes the operation is about to
// write. A write that no reservation covers is refused: the free space of
// a filesystem is not a reservation.
//
// The arena of the operation must have room for the write as well, because
// the destination is not known here. A write into the reserved space of a
// reservation needs no room; AdmitInto knows that destination.
func (m *CapacityManager) Admit(ctx context.Context, s *Store, ids []string, need int64) error {
	return m.admit(ctx, s, ids, need, "")
}

// AdmitInto checks the capacity an operation needs before it writes into a
// known file.
//
// A write into the reserved space of a reservation changes nothing in the
// arena: the blocks are already there. A write into another file of the
// arena needs that much room in it, and a write that the arena cannot hold
// is refused here instead of half way through the operation.
func (m *CapacityManager) AdmitInto(ctx context.Context, s *Store, ids []string, need int64, destination string) error {
	return m.admit(ctx, s, ids, need, destination)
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

// Spend converts part of a reservation into bytes that are on their way to
// their target. The converted bytes leave the outstanding amount, so the
// debit of the project does not count them twice: the target counts them
// once it holds them.
func (m *CapacityManager) Spend(id string, bytes int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	res, ok := m.live[id]
	if !ok {
		return fmt.Errorf("fileversion: the reservation %q is not known: %w", id, ErrInvalid)
	}
	if bytes < 0 || res.spent+bytes > res.bytes {
		return fmt.Errorf("fileversion: the reservation %q cannot spend %d bytes: %w", id, bytes, ErrInvalid)
	}
	res.spent += bytes
	return nil
}

// SweepArena removes the placeholders that no live record holds. A live
// reservation is a retention root: its placeholder stays, because the
// space it holds is the space the operation will write into. The
// placeholder of a released reservation and the orphan of a crash between
// the allocation and the record are both reclaimed here.
func (m *CapacityManager) SweepArena(ctx context.Context, s *Store) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	live := map[string]bool{}
	if err := s.withReadIndex(ctx, func(idx *index) error {
		for id, state := range idx.ext.reservations {
			if !state.Released {
				live[id] = true
			}
		}
		return nil
	}); err != nil {
		return 0, err
	}
	removed := 0
	for _, arena := range m.plan.arenas() {
		paths, err := s.arenaPlaceholders(arena)
		if err != nil {
			return removed, err
		}
		for _, path := range paths {
			id := placeholderID(path)
			if live[id] {
				continue
			}
			if err := s.fs.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return removed, err
			}
			_ = syncDir(s.fs, filepath.Dir(path))
			delete(m.live, id)
			removed++
		}
	}
	return removed, nil
}

// ReservedPath returns the file that holds the reserved space of a
// reservation of a class. The host writes the bytes it needs into that
// file: the blocks are allocated already, so the write does not race
// another writer for the space.
func (m *CapacityManager) ReservedPath(class, id string) (string, bool) {
	arena, ok := m.plan.arenaOf(class)
	if !ok || arena.Root == "" {
		return "", false
	}
	return filepath.Join(arena.Root, class, id+placeholderSuffix), true
}

// Transfer moves the reserved file of a reservation to its destination.
// The blocks move with the file, so the destination is written out of the
// space the reservation holds and not out of the free space of the
// filesystem. A transferred reservation keeps its space: the destination
// holds it now, and the release does not take it away.
func (m *CapacityManager) Transfer(s *Store, class, id, destination string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	res, ok := m.live[id]
	if !ok {
		return fmt.Errorf("fileversion: the reservation %q is not known: %w", id, ErrInvalid)
	}
	if res.class != class {
		return fmt.Errorf("fileversion: the reservation %q is not a %s reservation: %w", id, class, ErrInvalid)
	}
	if err := s.fs.Rename(res.path, destination); err != nil {
		return fmt.Errorf("fileversion: the transfer of %s: %w", id, err)
	}
	res.path = destination
	res.transferred = true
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

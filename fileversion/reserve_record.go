package fileversion

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
)

// The reserve lane holds the capacity reservations and the plan parts. A
// reservation protects physical space; a plan part only folds predicates
// and grants no write authority.

// reserveRecordPlanners maps the kinds of the reserve lane to their
// validation.
var reserveRecordPlanners = map[string]operationPlanner{
	"reserve":         planOperation((*index).planReserve),
	"reserve_release": planOperation((*index).planReserveRelease),
	"plan_part":       planOperation((*index).planPlanPart),
}

// planReserve reserves capacity for an operation. The reservation holds the
// physical arenas, the stage and the recovery space until it is released.
func (idx *index) planReserve(r record, ask *ReserveAsk, out *ReserveOut) (recordRefs, func(), error) {
	if err := idx.requireOwnerKind(string(ask.OwnerOp),
		"obligation_open", "switch_request", "dir_intent", "rehome_prepared"); err != nil {
		return recordRefs{}, nil, err
	}
	if err := idx.checkOwnerLive(string(ask.OwnerOp),
		"obligation_open", "switch_request", "dir_intent", "rehome_prepared"); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.Limits.MaxPaths < 0 || ask.Limits.MaxWrites < 0 || ask.Limits.MaxFileBytes < 0 ||
		ask.Limits.MaxStageBytes < 0 || ask.Limits.MaxPublishedBytes < 0 || ask.Limits.MaxRecoveryBytes < 0 {
		return recordRefs{}, nil, fmt.Errorf("a limit is negative")
	}
	if err := boundedList("the allocations", len(ask.Allocations)); err != nil {
		return recordRefs{}, nil, err
	}
	if len(ask.Allocations) == 0 {
		return recordRefs{}, nil, fmt.Errorf("the reservation names no allocation")
	}
	seen := make(map[string]bool, len(ask.Allocations))
	for _, alloc := range ask.Allocations {
		if alloc.ReservationID == "" || seen[alloc.ReservationID] {
			return recordRefs{}, nil, fmt.Errorf("the reservation ID %q is empty or repeated", alloc.ReservationID)
		}
		seen[alloc.ReservationID] = true
		if _, exists := idx.ext.reservations[alloc.ReservationID]; exists {
			return recordRefs{}, nil, fmt.Errorf("reservation %q already exists", alloc.ReservationID)
		}
		switch alloc.Class {
		case "repository", "workspace", "stage", "recovery":
		default:
			return recordRefs{}, nil, fmt.Errorf("unknown allocation class %q", alloc.Class)
		}
		if alloc.AllocatedBytes < 0 {
			return recordRefs{}, nil, fmt.Errorf("reservation %q allocates negative bytes", alloc.ReservationID)
		}
	}
	if !slices.Equal(sortedStrings(out.ReservationIDs), sortedStrings(keysOf(seen))) {
		return recordRefs{}, nil, fmt.Errorf("the result does not name the reserved IDs")
	}
	refs := recordRefs{}
	for _, alloc := range ask.Allocations {
		class := reservationSeat
		if alloc.Class == "stage" || alloc.Class == "recovery" {
			class = reservationStage
		}
		held := reservationRef{Class: class, ID: alloc.ReservationID}
		refs.Extra = append(refs.Extra, holderRefs{
			Key:  reservationHolderKey(alloc.ReservationID),
			Refs: recordRefs{Reservations: []reservationRef{held}},
		})
	}
	if ask.StageRootID != "" {
		refs.Reservations = append(refs.Reservations,
			reservationRef{Class: reservationStage, ID: ask.StageRootID})
	}
	return refs, func() {
		for _, alloc := range ask.Allocations {
			idx.ext.reservations[alloc.ReservationID] = &reservationState{
				Op:      r.Op,
				ID:      alloc.ReservationID,
				Class:   alloc.Class,
				FsID:    alloc.FsID,
				ArenaID: alloc.ArenaID,
				Bytes:   alloc.AllocatedBytes,
				Inodes:  alloc.AllocatedInodes,
			}
		}
	}, nil
}

// planReserveRelease releases the reservations an operation no longer needs.
// It runs only after a durable terminal state.
func (idx *index) planReserveRelease(_ record, ask *ReserveReleaseAsk, _ *ReserveReleaseOut) (recordRefs, func(), error) {
	if err := boundedList("the released reservations", len(ask.ReservationIDs)); err != nil {
		return recordRefs{}, nil, err
	}
	if len(ask.ReservationIDs) == 0 {
		return recordRefs{}, nil, fmt.Errorf("the release names no reservation")
	}
	released := make([]*reservationState, 0, len(ask.ReservationIDs))
	for _, id := range ask.ReservationIDs {
		state, ok := idx.ext.reservations[id]
		if !ok {
			return recordRefs{}, nil, fmt.Errorf("reservation %q does not exist", id)
		}
		if state.Released {
			return recordRefs{}, nil, fmt.Errorf("reservation %q is already released", id)
		}
		stored, ok := idx.receipts[receiptKey{state.Op, "reserve"}]
		var reserved ReserveAsk
		if !ok || decodeCanonicalShape(stored.ask, &reserved) != nil || reserved.OwnerOp != ask.OwnerOp {
			return recordRefs{}, nil, fmt.Errorf("reservation %q belongs to another operation than %q", id, ask.OwnerOp)
		}
		released = append(released, state)
	}
	terminal, err := idx.resolveRef(ask.TerminalRef)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if !terminalKindIsTerminal(terminal.Kind) {
		return recordRefs{}, nil, fmt.Errorf("record %q is not a terminal state", terminal.Kind)
	}
	// A cancellation releases the reservations of the operation it
	// cancels: the terminal of a release is the cancellation of its owner.
	if terminal.Kind == "operation_cancel" {
		stored, ok := idx.receipts[receiptKey{terminal.Op, "operation_cancel"}]
		var cancel OperationCancelAsk
		if !ok || decodeCanonicalShape(stored.ask, &cancel) != nil || cancel.OwnerRef.Op != string(ask.OwnerOp) {
			return recordRefs{}, nil, fmt.Errorf("the release of %q follows the cancellation of another operation", ask.OwnerOp)
		}
	}
	return recordRefs{}, func() {
		for _, state := range released {
			state.Released = true
			idx.ext.releaseRefsUnder(holderKey{Op: reservationHolderKey(state.ID)})
		}
	}, nil
}

// planPlanPart folds one part of a plan. The parts are contiguous from zero
// and their rows are canonical; a part grants no write authority and roots
// no object, because a hash in a plan predicate is not a claim that an
// object has been published.
func (idx *index) planPlanPart(_ record, ask *PlanPartAsk, out *PlanPartOut) (recordRefs, func(), error) {
	if err := idx.requireOwnerKind(string(ask.OwnerOp),
		"prepared", "restore_prepared", "save_prepared", "boundary_saved",
		"switch_request", "dir_intent", "rehome_prepared"); err != nil {
		return recordRefs{}, nil, err
	}
	if err := idx.checkOwnerLive(string(ask.OwnerOp),
		"prepared", "restore_prepared", "save_prepared", "boundary_saved",
		"switch_request", "dir_intent", "rehome_prepared"); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.PlanID == "" {
		return recordRefs{}, nil, fmt.Errorf("the plan has no ID")
	}
	plan := idx.ext.plans[ask.PlanID]
	if plan == nil {
		if ask.Index != 0 {
			return recordRefs{}, nil, fmt.Errorf("plan %q starts at part %d", ask.PlanID, ask.Index)
		}
		plan = &planState{PlanID: ask.PlanID}
	} else if ask.Index != plan.Parts {
		return recordRefs{}, nil, fmt.Errorf("plan %q expects part %d, not %d", ask.PlanID, plan.Parts, ask.Index)
	}
	encoded, err := encodeCanonical(ask)
	if err != nil {
		return recordRefs{}, nil, fmt.Errorf("the plan part is not canonical: %w", err)
	}
	if len(encoded) > maxPlanPartBytes {
		return recordRefs{}, nil, fmt.Errorf("the plan part holds %d bytes, more than the bound %d", len(encoded), maxPlanPartBytes)
	}
	paths := make(map[string]bool, len(ask.Rows))
	for _, row := range ask.Rows {
		if row.Path == "" {
			return recordRefs{}, nil, fmt.Errorf("a plan row has no path")
		}
		if paths[row.Path] {
			return recordRefs{}, nil, fmt.Errorf("plan %q repeats the path %q", ask.PlanID, row.Path)
		}
		paths[row.Path] = true
	}
	if out.RowCount != uint64(len(ask.Rows)) {
		return recordRefs{}, nil, fmt.Errorf("the result counts %d rows, not %d", out.RowCount, len(ask.Rows))
	}
	if out.Digest != planPartDigest(ask.Rows) {
		return recordRefs{}, nil, fmt.Errorf("the digest of plan %q does not match its rows", ask.PlanID)
	}
	rows := plan.Rows + uint64(len(ask.Rows))
	return recordRefs{}, func() {
		plan.Parts++
		plan.Rows = rows
		plan.Digest = out.Digest
		idx.ext.plans[ask.PlanID] = plan
	}, nil
}

// planPartDigest is the digest over the canonical rows of a plan part.
func planPartDigest(rows []PlanRow) string {
	encoded, err := encodeCanonical(rows)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// sortedStrings returns a sorted copy of the list.
func sortedStrings(list []string) []string {
	out := slices.Clone(list)
	slices.Sort(out)
	return out
}

// keysOf returns the keys of a set.
func keysOf(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	return out
}

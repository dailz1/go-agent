package fileversion

import (
	"fmt"
	"slices"
)

// The reference classes of R2 and the holders that hold them: a node
// pin, an object root and a reservation that is not an object.

func recordKey(op, step string) string { return op + "\x00" + step }

// hasKind reports whether a record of the kind was folded.
func (idx *index) hasKind(kind string) bool { return idx.ext.kinds[kind] > 0 }

// requireKind fails when no record of the kind was folded yet.
func (idx *index) requireKind(kind string) error {
	if !idx.hasKind(kind) {
		return fmt.Errorf("no %s record precedes this one", kind)
	}
	return nil
}

// recordByOp returns the folded record of an operation ID.
func (idx *index) recordByOp(op string) (recordInfo, bool) {
	for _, info := range idx.ext.records {
		if info.Op == op {
			return info, true
		}
	}
	return recordInfo{}, false
}

// requireOp fails when the operation did not happen yet or happened with
// another kind.
func (idx *index) requireOp(op, kind string) error {
	info, ok := idx.recordByOp(op)
	if !ok {
		return fmt.Errorf("operation %q has no record yet", op)
	}
	if info.Kind != kind {
		return fmt.Errorf("operation %q is a %s record, not %s", op, info.Kind, kind)
	}
	return nil
}

// requireOwnerKind fails when the owner operation is not one of the kinds
// that may hold the resource.
func (idx *index) requireOwnerKind(op string, kinds ...string) error {
	info, ok := idx.recordByOp(op)
	if !ok {
		return fmt.Errorf("operation %q has no record yet", op)
	}
	for _, kind := range kinds {
		if info.Kind == kind {
			return nil
		}
	}
	return fmt.Errorf("operation %q is a %s record, not one of %v", op, info.Kind, kinds)
}

// terminalKinds are the records that end an operation.
var terminalKinds = map[string]bool{
	"applied":           true,
	"actual_write":      true,
	"boundary_saved":    true,
	"dir_complete":      true,
	"obligation_finish": true,
	"operation_cancel":  true,
	"program_loss":      true,
	"program_retire":    true,
	"rehome_commit":     true,
	"retained_release":  true,
	"save_verified":     true,
	"switch_commit":     true,
}

// terminalKindIsTerminal reports whether a kind ends an operation.
func terminalKindIsTerminal(kind string) bool { return terminalKinds[kind] }

// requireObligationKind fails when the obligation is not open or was not
// opened by a record of the given kind.
func (idx *index) requireObligationKind(id ObligationID, kind string) error {
	state, ok := idx.ext.obligations[string(id)]
	if !ok {
		return fmt.Errorf("obligation %q is not open", id)
	}
	info, ok := idx.ext.records[recordKey(state.Op, kind)]
	if !ok || info.Kind != kind {
		return fmt.Errorf("obligation %q was not opened by a %s record", id, kind)
	}
	return nil
}

// resolveRef resolves a record reference to the folded record.
func (idx *index) resolveRef(ref RecordRef) (recordInfo, error) {
	info, ok := idx.ext.records[recordKey(ref.Op, ref.Step)]
	if !ok {
		return recordInfo{}, fmt.Errorf("reference to operation %q step %q is unknown", ref.Op, ref.Step)
	}
	if ref.Seq != 0 && info.Seq != ref.Seq {
		return recordInfo{}, fmt.Errorf("reference to operation %q step %q has seq %d, not %d",
			ref.Op, ref.Step, info.Seq, ref.Seq)
	}
	return info, nil
}

// applyRefs registers the references of a record under its operation ID. A
// reference several holders share is dropped only when the last holder
// releases it.
func (x *extIndex) applyRefs(op string, refs recordRefs) {
	x.applyRefsUnder(op, refs)
	for _, extra := range refs.Extra {
		x.holderKeys[extra.Key] = true
		x.applyRefsUnder(extra.Key, extra.Refs)
	}
}

// applyRefsUnder registers a set of references under one holder key.
func (x *extIndex) applyRefsUnder(key string, refs recordRefs) {
	for _, node := range refs.Nodes {
		set := x.pins[node]
		if set == nil {
			set = make(map[string]bool)
			x.pins[node] = set
		}
		set[key] = true
	}
	for _, hash := range refs.Objects {
		set := x.roots[hash]
		if set == nil {
			set = make(map[string]bool)
			x.roots[hash] = set
		}
		set[key] = true
	}
	for _, res := range refs.Reservations {
		resKey := res.Class + "/" + res.ID
		set := x.resPins[resKey]
		if set == nil {
			set = make(map[string]bool)
			x.resPins[resKey] = set
		}
		set[key] = true
	}
}

// releaseRefs drops the references one operation held.
func (x *extIndex) releaseRefs(op string) { x.releaseRefsUnder(op) }

// reservationHolderKey is the holder key of the pin of one reservation.
func reservationHolderKey(id string) string { return "reservation:" + id }

// releaseRefsUnder drops the references one holder key held.
func (x *extIndex) releaseRefsUnder(key string) {
	for node, set := range x.pins {
		delete(set, key)
		if len(set) == 0 {
			delete(x.pins, node)
		}
	}
	for hash, set := range x.roots {
		delete(set, key)
		if len(set) == 0 {
			delete(x.roots, hash)
		}
	}
	for resKey, set := range x.resPins {
		delete(set, key)
		if len(set) == 0 {
			delete(x.resPins, resKey)
		}
	}
}

// pinnedDeleteReasons returns the refusals of the requested nodes that a
// pending record pins. The pins are held by the operation that declared
// them, so the estimate and the deletion share the same declaration.
func (x *extIndex) pinnedDeleteReasons(ids []NodeID) map[NodeID]error {
	reasons := make(map[NodeID]error)
	pins := x.pinnedNodes()
	for _, id := range ids {
		if _, pinned := pins[id]; pinned {
			reasons[id] = fmt.Errorf("fileversion: node %v is pinned by a pending record: %w", id, ErrProtected)
		}
	}
	return reasons
}

// pinnedNodes lists the nodes a pin holds, with the reason of the first
// holder.
func (x *extIndex) pinnedNodes() map[NodeID]string {
	pins := make(map[NodeID]string, len(x.pins))
	for node, set := range x.pins {
		for op := range set {
			pins[node] = op
			break
		}
	}
	return pins
}

// holderReleases says which terminal record releases which pending holder.
// A holder is also released by an explicit retained release.
var holderReleases = map[string][]string{
	"applied": {"prepared", "backup_line_pending"},
	// A redirect_freeze holder is released by the finish that completes its
	// redirect alone (completeRedirect), never by the finish of another duty.
	"obligation_finish": {"prepared", "backup_line_pending", "save_prepared"},
	"switch_commit":     {"restore_prepared", "switch_request", "load_intent"},
	"operation_cancel":  {"restore_prepared", "switch_request", "dir_intent", "dir_prepare", "dir_handoff"},
	"dir_complete":      {"dir_intent", "switch_request"},
	"program_loss":      {"save_prepared", "load_intent"},
}

// releaseHolders releases the pending holders a terminal record ends.
func (idx *index) releaseHolders(kind string) {
	for _, holderKind := range holderReleases[kind] {
		for op, holder := range idx.ext.holders {
			if holder.Kind != holderKind {
				continue
			}
			delete(idx.ext.holders, op)
			idx.ext.releaseRefs(op)
		}
	}
}

// releaseHolderOps releases the holders of the named operations that a
// terminal record of the kind ends, and no other: a cancellation or a
// completion of one operation never releases what another operation of
// the same kind still holds.
func (idx *index) releaseHolderOps(kind string, ops ...string) {
	for _, op := range ops {
		holder, pending := idx.ext.holders[op]
		if !pending || !slices.Contains(holderReleases[kind], holder.Kind) {
			continue
		}
		idx.releaseHolder(op)
	}
}

// releaseHolder releases the pending holder of one operation, whatever
// its kind, together with the references it declares. An operation that
// holds nothing is left alone.
func (idx *index) releaseHolder(op string) {
	if _, pending := idx.ext.holders[op]; !pending {
		return
	}
	delete(idx.ext.holders, op)
	idx.ext.releaseRefs(op)
}

// pendingHolders lists the operations that still hold references.
func (idx *index) pendingHolders() []pendingHolder {
	holders := make([]pendingHolder, 0, len(idx.ext.holders))
	for _, holder := range idx.ext.holders {
		holders = append(holders, *holder)
	}
	return holders
}

// addHolder records a pending holder with the references it declares.
func (idx *index) addHolder(op, kind string, seq uint64, refs recordRefs, reason string) {
	idx.ext.holders[op] = &pendingHolder{Kind: kind, Op: op, Seq: seq, Refs: refs, Reason: reason}
}

// checkExtInvariants checks the projection of the typed operation records:
// every holder, pin, root and reservation must belong to a folded record.
func (idx *index) checkExtInvariants() error {
	for op, holder := range idx.ext.holders {
		if !idx.ext.ops[op] {
			return fmt.Errorf("pending holder %q (%s) has no record", op, holder.Kind)
		}
	}
	for node, set := range idx.ext.pins {
		for op := range set {
			if !idx.ext.ops[op] && !idx.ext.holderKeys[op] {
				return fmt.Errorf("node %v is pinned by an unknown operation %q", node, op)
			}
		}
	}
	for hash, set := range idx.ext.roots {
		for op := range set {
			if !idx.ext.ops[op] && !idx.ext.holderKeys[op] {
				return fmt.Errorf("object %s is rooted by an unknown operation %q", hash, op)
			}
		}
	}
	for key, set := range idx.ext.resPins {
		for op := range set {
			if !idx.ext.ops[op] && !idx.ext.holderKeys[op] {
				return fmt.Errorf("reservation %s is held by an unknown operation %q", key, op)
			}
		}
	}
	for id, state := range idx.ext.obligations {
		if !idx.ext.ops[state.Op] {
			return fmt.Errorf("obligation %q has no record", id)
		}
		if state.Finished && state.Exited && !state.Established {
			return fmt.Errorf("obligation %q finished without an established run", id)
		}
	}
	for id, state := range idx.ext.reservations {
		if !idx.ext.ops[state.Op] {
			return fmt.Errorf("reservation %q has no record", id)
		}
	}
	return nil
}

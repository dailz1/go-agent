package fileversion

import (
	"fmt"
	"slices"
)

// deletePlan is a validated deletion request: the node IDs sorted and
// deduplicated, and the named points among them the caller selected.
type deletePlan struct {
	ids   []NodeID
	allow []NodeID
}

// planDeleteRequest checks the request's shape. The checks need no
// projection, so they run before the project lock is taken.
func planDeleteRequest(r DeleteRequest) (deletePlan, error) {
	if len(r.Nodes) == 0 {
		return deletePlan{}, fmt.Errorf("fileversion: delete names no node: %w", ErrInvalid)
	}
	ids := slices.Clone(r.Nodes)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	allow := slices.Clone(r.IncludeNamed)
	slices.Sort(allow)
	allow = slices.Compact(allow)
	for _, id := range allow {
		if !slices.Contains(ids, id) {
			return deletePlan{}, fmt.Errorf("fileversion: include_named %v is not among the deleted nodes: %w", id, ErrInvalid)
		}
	}
	return deletePlan{ids: ids, allow: allow}, nil
}

// validateDelete checks the plan against the current projection. Every
// refusal carries its reason; an empty result means the deletion may go on.
//
// A node is refused when it is gone (ErrNotFound), when it is a line head
// (ErrProtected), when it is a named point the caller did not select
// (ErrProtected), or when a surviving version still cites it as its origin
// target (ErrProtected).
func (s *Store) validateDelete(plan deletePlan) []DeleteRefusal {
	reasons := s.idx.ext.pinnedDeleteReasons(plan.ids)
	heads := make(map[NodeID]bool, len(s.idx.lines))
	for _, line := range s.idx.lines {
		heads[line.Head] = true
	}
	allowed := make(map[NodeID]bool, len(plan.allow))
	for _, id := range plan.allow {
		allowed[id] = true
	}
	deleting := make(map[NodeID]bool, len(plan.ids))
	for _, id := range plan.ids {
		deleting[id] = true
	}
	for _, id := range plan.ids {
		node := s.idx.nodes[id]
		switch {
		case node == nil || node.deleted:
			reasons[id] = fmt.Errorf("fileversion: node %v: %w", id, ErrNotFound)
		case heads[id]:
			reasons[id] = fmt.Errorf("fileversion: node %v is a line head: %w", id, ErrProtected)
		case node.Named && !allowed[id]:
			reasons[id] = fmt.Errorf("fileversion: named node %v was not selected: %w", id, ErrProtected)
		}
	}
	// A surviving version that cites a deleted node as its origin target
	// keeps that node's content alive, so the target cannot go.
	for id, node := range s.idx.nodes {
		if node.deleted || node.Origin.From == 0 {
			continue
		}
		if !deleting[node.Origin.From] || deleting[id] {
			continue
		}
		if _, refused := reasons[node.Origin.From]; refused {
			continue
		}
		reasons[node.Origin.From] = fmt.Errorf("fileversion: node %v is still the origin target of %v: %w",
			node.Origin.From, id, ErrProtected)
	}
	if len(reasons) == 0 {
		return nil
	}
	ids := make([]NodeID, 0, len(reasons))
	for id := range reasons {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	refusals := make([]DeleteRefusal, 0, len(ids))
	for _, id := range ids {
		refusals = append(refusals, DeleteRefusal{Node: id, Reason: reasons[id]})
	}
	return refusals
}

// reclaimableAfter counts the bytes that stop being referenced when the
// planned nodes are deleted. The mark runs twice: once on the current
// projection and once on the projection the deletion would leave, so only
// the bytes that lose their last reference are counted.
func (s *Store) reclaimableAfter(plan deletePlan) (int64, error) {
	_, before, err := s.referenced(s.idx)
	if err != nil {
		return 0, err
	}
	projected, err := s.projectedDelete(plan)
	if err != nil {
		return 0, err
	}
	_, after, err := s.referenced(projected)
	if err != nil {
		return 0, err
	}
	if after > before {
		return 0, fmt.Errorf("fileversion: delete grew the live content: %w", ErrCorruptObject)
	}
	return before - after, nil
}

// projectedDelete returns the projection the deletion would leave. It runs
// the fold's own delete rules on a copy of the projection, so the estimate
// and the committed record agree on the rewiring.
func (s *Store) projectedDelete(plan deletePlan) (*index, error) {
	clone := cloneIndex(s.idx)
	update, err := clone.planDelete(s.idx.seq+1,
		deleteAsk{IDs: plan.ids, AllowNamed: plan.allow},
		deleteOut{Deleted: plan.ids})
	if err != nil {
		return nil, fmt.Errorf("fileversion: project delete: %w", err)
	}
	update()
	return clone, nil
}

// cloneIndex copies a projection so a hypothetical change can be applied to
// the copy without touching the live one.
func cloneIndex(idx *index) *index {
	clone := &index{
		nextNode: idx.nextNode,
		nextLine: idx.nextLine,
		nodes:    make(map[NodeID]*indexNodeState, len(idx.nodes)),
		lines:    make(map[LineID]LineInfo, len(idx.lines)),
		names:    make(map[string]LineID, len(idx.names)),
		receipts: make(map[receiptKey]receipt, len(idx.receipts)),
		// The projection of the operation records is read-only here: the
		// projected deletion rewires the node graph and nothing else.
		ext: idx.ext,
		seq: idx.seq,
	}
	for id, node := range idx.nodes {
		copied := *node
		copied.revisions = slices.Clone(node.revisions)
		clone.nodes[id] = &copied
	}
	for id, line := range idx.lines {
		clone.lines[id] = line
	}
	for name, id := range idx.names {
		clone.names[name] = id
	}
	for key, receipt := range idx.receipts {
		clone.receipts[key] = receipt
	}
	return clone
}

// deleteOutOf decodes a committed delete result.
func deleteOutOf(raw []byte) (deleteOut, error) {
	var out deleteOut
	if err := decodeCanonicalShape(raw, &out); err != nil {
		return deleteOut{}, fmt.Errorf("fileversion: decode delete result: %w", err)
	}
	return out, nil
}

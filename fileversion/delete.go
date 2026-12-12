package fileversion

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

// DeleteRefusal is one node a deletion refused, with the reason.
//
// ErrNotFound says the node is gone or was never there; ErrProtected says
// a rule keeps it: it is a line head, it is a named point the caller did
// not select, or it is still the origin target of a surviving version.
type DeleteRefusal struct {
	// Node is the requested node the refusal is about.
	Node NodeID

	// Reason says why the node cannot be deleted.
	Reason error
}

// DeleteRefusedError reports every node one deletion request refused. The
// deletion wrote nothing: no record, no object.
type DeleteRefusedError struct {
	Refusals []DeleteRefusal
}

func (e *DeleteRefusedError) Error() string {
	if len(e.Refusals) == 0 {
		return "fileversion: delete refused"
	}
	return fmt.Sprintf("fileversion: delete refused %d node(s): %v", len(e.Refusals), e.Refusals[0].Reason)
}

// Is matches every refusal reason, so a caller can ask about the class of
// the refusal without reading the reasons one by one.
func (e *DeleteRefusedError) Is(target error) bool {
	for _, refusal := range e.Refusals {
		if errors.Is(refusal.Reason, target) {
			return true
		}
	}
	return false
}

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

// EstimateDelete answers what a deletion would do, without doing it.
//
// The call takes the project lock, checks the request against the current
// projection and counts the bytes the deletion would free. Refused lists
// every requested node the rules protect, each with its reason; a request
// with any refusal frees nothing, so Reclaimable stays zero.
//
// The count marks the live content twice, so the estimate costs one pass
// over the referenced objects.
func (s *Store) EstimateDelete(ctx context.Context, r DeleteRequest) (DeleteEstimate, error) {
	if err := ctx.Err(); err != nil {
		return DeleteEstimate{}, err
	}
	plan, err := planDeleteRequest(r)
	if err != nil {
		return DeleteEstimate{}, err
	}
	var estimate DeleteEstimate
	err = s.withProject(ctx, func() error {
		refusals := s.validateDelete(plan)
		if len(refusals) > 0 {
			estimate.Refused = refusals
			return nil
		}
		freed, err := s.reclaimableAfter(plan)
		if err != nil {
			return err
		}
		estimate.Reclaimable = freed
		return nil
	})
	return estimate, err
}

// Delete removes versions logically: the nodes are tombstoned, the surviving
// successors are rewired onto the nearest surviving ancestor, and one record
// is appended.
//
// The call takes the project lock, compares the receipt table, checks the
// request against the current projection, counts the bytes the deletion
// would free and appends one delete record. It publishes no object and does
// not go through the quota: a deletion frees space instead of taking it.
//
// The reader gate is not taken: a deletion is a logical change, and a reader
// that already resolved its read plan keeps the content it started with.
//
// Sweeping is a separate call. The bytes the deletion frees stay on disk
// until a later sweep reclaims them; a sweep that cannot take the reader
// gate reports ErrBusy and is retried.
func (s *Store) Delete(ctx context.Context, op string, r DeleteRequest) (DeleteResult, error) {
	if err := ctx.Err(); err != nil {
		return DeleteResult{}, err
	}
	if !validOp(op) {
		return DeleteResult{}, fmt.Errorf("fileversion: invalid operation ID %q: %w", op, ErrInvalid)
	}
	plan, err := planDeleteRequest(r)
	if err != nil {
		return DeleteResult{}, err
	}
	ask, err := encodeCanonical(deleteAsk{IDs: plan.ids, AllowNamed: plan.allow})
	if err != nil {
		return DeleteResult{}, err
	}
	var result DeleteResult
	err = s.withProject(ctx, func() error {
		found, err := s.idx.lookupReceipt(op, stepCommit, kindDelete, ask)
		if err != nil {
			return err
		}
		if found.seq != 0 {
			out, err := deleteOutOf(found.out)
			if err != nil {
				return err
			}
			result = DeleteResult{Deleted: out.Deleted, Reclaimable: out.Reclaimable}
			return nil
		}
		if refusals := s.validateDelete(plan); len(refusals) > 0 {
			return &DeleteRefusedError{Refusals: refusals}
		}
		freed, err := s.reclaimableAfter(plan)
		if err != nil {
			return err
		}
		encoded, err := encodeCanonical(deleteOut{Deleted: plan.ids, Reclaimable: freed})
		if err != nil {
			return err
		}
		candidate := record{
			Seq: s.idx.seq + 1, Fmt: logFormat, Op: op, Step: stepCommit,
			Kind: kindDelete, Ask: ask, Out: encoded,
		}
		prepared, err := prepareRecord(candidate)
		if err != nil {
			return err
		}
		committed, err := s.commitRecord(prepared, nil, nil)
		if err != nil {
			return err
		}
		out, err := deleteOutOf(committed.out)
		if err != nil {
			return err
		}
		result = DeleteResult{Deleted: out.Deleted, Reclaimable: out.Reclaimable}
		return nil
	})
	return result, err
}

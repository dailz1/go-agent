package fileversion

import (
	"context"
	"errors"
	"fmt"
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

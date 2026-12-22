package fileversion

import (
	"context"
	"fmt"
	"time"
)

// timeNow is the clock seam: commit timestamps come from here.
var timeNow = time.Now

// CommitNode commits one node: the per-path deltas of r applied on top of
// the parent node's tree, attached to an existing line or opening a new one.
//
// The call is one operation with two phases. The first phase holds the
// project lock only long enough to compare the receipt table and to read
// the preconditions; it then releases the lock while the caller's sources
// are read and the new objects are staged. The second phase holds the lock
// again: it rechecks the preconditions, admits the new bytes against the
// current quota, publishes the staged objects, appends one record and syncs
// the log.
//
// A retry under the same op returns the original result, even after the
// node was deleted, and never reads a source again.
func (s *Store) CommitNode(ctx context.Context, op string, r NodeRequest) (NodeResult, error) {
	return s.commitNodeWith(ctx, op, r, nil)
}

// commitNodeWith is CommitNode under a precondition: the publication
// transaction runs it after its receipt lookup and before it validates
// the request.
func (s *Store) commitNodeWith(ctx context.Context, op string, r NodeRequest, precondition func(*index) error) (NodeResult, error) {
	if err := ctx.Err(); err != nil {
		return NodeResult{}, err
	}
	if !validOp(op) {
		return NodeResult{}, fmt.Errorf("fileversion: invalid operation ID %q: %w", op, ErrInvalid)
	}
	// The paths are checked before the ask is encoded: a path that is not
	// valid UTF-8 cannot be written as canonical JSON, and the caller must
	// see ErrInvalid rather than a codec error.
	if err := validateChangePaths(r.Changes); err != nil {
		return NodeResult{}, err
	}
	ask, err := nodeAskBytes(r)
	if err != nil {
		return NodeResult{}, err
	}
	state, prior, err := s.nodePreconditions(ctx, op, r, ask)
	if err != nil {
		return NodeResult{}, err
	}
	if prior.found {
		return prior.result, nil
	}
	staged, root, err := s.nodeStage(r, state)
	if err != nil {
		return NodeResult{}, err
	}
	defer s.discardStaged(staged)
	return s.nodePublish(ctx, op, r, ask, staged, root, precondition)
}

// nodeState is what the first phase reads under the lock: the parent's tree
// root.
type nodeState struct {
	parentRoot Hash
}

// nodeReceipt is a committed result found in the receipt table.
type nodeReceipt struct {
	found  bool
	result NodeResult
}

// nodePreconditions is phase zero: a brief hold of the project lock that
// compares the receipt table and reads the preconditions. A receipt hit
// answers the call without reading a single source.
func (s *Store) nodePreconditions(ctx context.Context, op string, r NodeRequest, ask []byte) (nodeState, nodeReceipt, error) {
	var state nodeState
	var prior nodeReceipt
	err := s.withProject(ctx, func() error {
		found, err := s.idx.lookupReceipt(op, stepCommit, kindNode, ask)
		if err != nil {
			return err
		}
		if found.seq != 0 {
			out, err := nodeOutOf(found.out)
			if err != nil {
				return err
			}
			prior = nodeReceipt{found: true, result: NodeResult{ID: out.ID, Line: out.Line}}
			return nil
		}
		state.parentRoot = emptyTreeHash
		if err := s.recheckPreconditions(r); err != nil {
			return err
		}
		if r.Parent == 0 && len(s.idx.nodes) != 0 {
			return fmt.Errorf("fileversion: parent 0 with %d nodes: %w", len(s.idx.nodes), ErrInvalid)
		}
		if r.Parent != 0 {
			state.parentRoot = s.idx.nodes[r.Parent].root
		}
		return nil
	})
	return state, prior, err
}

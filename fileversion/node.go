package fileversion

import (
	"context"
	"fmt"
	"io"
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
	return s.nodePublish(ctx, op, r, ask, staged, root)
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

// nodeStage is phase one: outside the project lock, read the sources and
// build the new tree, then stage every new object as a private temporary
// file. Nothing staged here is visible to any reader.
func (s *Store) nodeStage(r NodeRequest, state nodeState) (staged map[Hash]stagedObject, root Hash, err error) {
	staged = make(map[Hash]stagedObject)
	pending := make(map[Hash][]byte)
	defer func() {
		if err != nil {
			s.discardStaged(staged)
		}
	}()
	read := s.treeReader(pending)
	root = state.parentRoot
	for _, change := range r.Changes {
		var objects treeObjects
		if change.Delete {
			isDir, dirErr := deleteNamesDirectory(read, root, change.Path)
			if dirErr != nil {
				return staged, root, dirErr
			}
			if isDir {
				return staged, root, fmt.Errorf("fileversion: deletion of %q names a directory: %w", change.Path, ErrInvalid)
			}
			root, objects, err = read.remove(root, change.Path)
			if err != nil {
				return staged, root, err
			}
		} else {
			hash, raw, stored, tmp, stageErr := s.stageObject(blobKind, change.Src)
			if stageErr != nil {
				return staged, root, stageErr
			}
			if hash != change.Hash {
				_ = removeObjectTemp(s.fs, tmp)
				return staged, root, fmt.Errorf("fileversion: %q content hash %s does not match the requested %s: %w",
					change.Path, hash, change.Hash, ErrInvalid)
			}
			if _, done := staged[hash]; done {
				// The same content twice in one request: keep the staging
				// file that is already staged and drop this one.
				_ = removeObjectTemp(s.fs, tmp)
			} else {
				staged[hash] = stagedObject{tmp: tmp, raw: raw, stored: stored + objectHeaderSize}
			}
			root, objects, err = read.set(root, change.Path, Entry{Hash: hash, Size: uint64(raw), Mode: change.Mode})
			if err != nil {
				return staged, root, err
			}
		}
		for hash, raw := range objects {
			pending[hash] = raw
			if _, done := staged[hash]; done {
				continue
			}
			if err = s.stageTreeObject(staged, hash, raw); err != nil {
				return staged, root, err
			}
		}
	}
	// An empty tree is still an object: every node's tree root must resolve
	// to a stored object for the reopen to verify it.
	if root == emptyTreeHash {
		if _, done := staged[root]; !done {
			if err = s.stageTreeObject(staged, root, []byte(emptyTreeWire)); err != nil {
				return staged, root, err
			}
		}
	}
	return staged, root, nil
}

// stageTreeObject stages one directory object under its own tree hash.
func (s *Store) stageTreeObject(staged map[Hash]stagedObject, want Hash, raw []byte) error {
	hash, size, stored, tmp, err := s.stageObject(treeKind, Source{Data: raw})
	if err != nil {
		return err
	}
	if hash != want {
		_ = removeObjectTemp(s.fs, tmp)
		return fmt.Errorf("fileversion: directory object %s does not match %s: %w", hash, want, ErrCorruptObject)
	}
	staged[hash] = stagedObject{tmp: tmp, raw: size, stored: stored + objectHeaderSize}
	return nil
}

// discardStaged removes the temporary files of objects that were never
// published. Published objects already took their temporary file with them.
func (s *Store) discardStaged(staged map[Hash]stagedObject) {
	for _, object := range staged {
		_ = removeObjectTemp(s.fs, object.tmp)
	}
}

// nodePublish is phase two: under the project lock, compare the receipt
// table again, recheck the preconditions, admit the new bytes, publish the
// staged objects and append the record.
func (s *Store) nodePublish(ctx context.Context, op string, r NodeRequest, ask []byte, staged map[Hash]stagedObject, root Hash) (NodeResult, error) {
	var result NodeResult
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
			result = NodeResult{ID: out.ID, Line: out.Line}
			return nil
		}
		if err := s.validateNodeRequest(r); err != nil {
			return err
		}
		out := nodeOut{
			ID:      s.idx.nextNode,
			Line:    r.Line,
			Created: timeNow().UnixNano(),
			Root:    root.String(),
		}
		if r.NewLine != "" {
			out.Line = s.idx.nextLine
		}
		encoded, err := encodeCanonical(out)
		if err != nil {
			return err
		}
		candidate := record{
			Seq: s.idx.seq + 1, Fmt: logFormat, Op: op, Step: stepCommit,
			Kind: kindNode, Ask: ask, Out: encoded,
		}
		prepared, err := prepareRecord(candidate)
		if err != nil {
			return err
		}
		committed, err := s.commitRecord(prepared, nil, staged)
		if err != nil {
			return err
		}
		final, err := nodeOutOf(committed.out)
		if err != nil {
			return err
		}
		result = NodeResult{ID: final.ID, Line: final.Line}
		return nil
	})
	return result, err
}

// nodeOutOf decodes a committed node result.
func nodeOutOf(raw []byte) (nodeOut, error) {
	var out nodeOut
	if err := decodeCanonicalShape(raw, &out); err != nil {
		return nodeOut{}, fmt.Errorf("fileversion: decode node result: %w", err)
	}
	return out, nil
}

// treeReader reads directory objects through the object store, so every
// read is verified against the object's hash. The pending map holds the
// directory objects this commit created but has not published yet: a later
// change may descend into one of them.
func (s *Store) treeReader(pending map[Hash][]byte) treeReader {
	return func(hash Hash) ([]treeEntry, error) {
		if raw, ok := pending[hash]; ok {
			return decodeTree(raw)
		}
		object, err := s.openObjectFile(hash, treeKind)
		if err != nil {
			return nil, err
		}
		raw, err := io.ReadAll(object)
		if closeErr := object.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return nil, err
		}
		return decodeTree(raw)
	}
}

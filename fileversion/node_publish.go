package fileversion

import (
	"context"
	"fmt"
	"io"
)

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
func (s *Store) nodePublish(ctx context.Context, op string, r NodeRequest, ask []byte, staged map[Hash]stagedObject, root Hash,
	precondition func(*index) error) (NodeResult, error) {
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
		if precondition != nil {
			if err := precondition(s.idx); err != nil {
				return err
			}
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
			// A line ID or a line name a pending switch preparation reserved is
			// not allocated to another line: the ordinary allocator waits for
			// the preparation to end instead of taking the reserved resource.
			// The refusal comes before any record is appended.
			if s.idx.ext.resPins[reservationLine+"/"+lineReservationID(out.Line)] != nil {
				return fmt.Errorf("fileversion: the line ID %v is reserved by a pending switch preparation: %w", out.Line, ErrBusy)
			}
			if s.idx.ext.resPins[reservationLineName+"/"+r.NewLine] != nil {
				return fmt.Errorf("fileversion: the line name %q is reserved by a pending switch preparation: %w", r.NewLine, ErrBusy)
			}
		}
		// A line a pending switch preparation reserved is private until its
		// frame publishes it: the candidate a rollback pinned on it is not a
		// head anybody else writes on.
		if r.Line != 0 && s.idx.ext.resPins[reservationLine+"/"+lineReservationID(r.Line)] != nil {
			return fmt.Errorf("fileversion: the line %v is reserved by a pending switch preparation: %w", r.Line, ErrBusy)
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

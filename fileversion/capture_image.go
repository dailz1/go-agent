package fileversion

import (
	"fmt"
	"io"
	"path/filepath"
	"slices"
)

// The images of a capture.
//
// An image is the state of the paths a capture covers. The pre-image P
// comes from the pinned tree, the verified image Twrite from the
// receipts of the write lane and the observed image Fseen from the live
// tree after the stop.
//
// A hash that is only compared with is not a promise that the bytes can
// be fetched again: the pre-image and the verified image name published
// content objects, and the observed image names the live file it was read
// from.

// captureStates reads the state of the paths in a published tree.
func (w *Workspace) captureStates(tree string, paths []string) (map[string]FileState, error) {
	root, err := parseHash(tree)
	if err != nil {
		return nil, err
	}
	read := w.store.treeReader(nil)
	states := make(map[string]FileState, len(paths))
	for _, path := range paths {
		entry, found, err := read.lookup(root, path)
		if err != nil {
			return nil, err
		}
		if !found {
			states[path] = FileState{Type: fileTypeAbsent}
			continue
		}
		blob := entry.Hash.String()
		states[path] = FileState{Type: fileTypeRegular, Blob: &blob, Size: entry.Size, Mode: entry.Mode}
	}
	return states, nil
}

// captureBlob reads a published content object back.
func (w *Workspace) captureBlob(name string) ([]byte, error) {
	hash, err := parseHash(name)
	if err != nil {
		return nil, err
	}
	object, err := w.store.openObjectFile(hash, blobKind)
	if err != nil {
		return nil, fmt.Errorf("fileversion: read the content object %s: %w", name, err)
	}
	data, err := io.ReadAll(object)
	if closeErr := object.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, fmt.Errorf("fileversion: read the content object %s: %w", name, err)
	}
	return data, nil
}

// captureDelta builds the deltas that turn one image into another.
//
// A path the two images agree on contributes nothing: an untouched path
// and a path whose bytes came back unchanged both leave the version
// graph alone.
func (w *Workspace) captureDelta(from, to map[string]FileState, live bool) ([]Change, error) {
	paths := make([]string, 0, len(to))
	for path := range to {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	changes := make([]Change, 0, len(paths))
	for _, path := range paths {
		want := to[path]
		have, ok := from[path]
		if !ok {
			have = FileState{Type: fileTypeAbsent}
		}
		if sameFileState(want, have) {
			continue
		}
		if want.Type == fileTypeAbsent {
			changes = append(changes, Change{Path: path, Delete: true})
			continue
		}
		if want.Blob == nil || *want.Blob == "" {
			return nil, fmt.Errorf("fileversion: the state of %q names no content object: %w", path, ErrInvalid)
		}
		hash, err := parseHash(*want.Blob)
		if err != nil {
			return nil, err
		}
		change := Change{Path: path, Hash: hash, Mode: want.Mode}
		if live {
			change.Src = Source{Path: filepath.Join(w.path, filepath.FromSlash(path))}
		} else {
			data, err := w.captureBlob(*want.Blob)
			if err != nil {
				return nil, err
			}
			change.Src = Source{Data: data}
		}
		changes = append(changes, change)
	}
	return changes, nil
}

// captureFact is one leaf of the tool facts tree: the path a verified
// write touched and the two states it moved between.
type captureFact struct {
	Path    string    `json:"path"`
	Ordinal uint64    `json:"ordinal"`
	Old     FileState `json:"old"`
	New     FileState `json:"new"`
}

// captureTree builds a tree whose leaves are content objects, one leaf
// per path, each leaf holding the encoded evidence of that path.
//
// The tree and its leaves are staged, not published: the record that
// roots them publishes them in the same transaction.
func (w *Workspace) captureTree(leaves map[string]any) (string, map[Hash]stagedObject, error) {
	files := map[string]Entry{}
	staged := map[Hash]stagedObject{}
	for path, evidence := range leaves {
		encoded, err := encodeCanonical(evidence)
		if err != nil {
			return "", nil, fmt.Errorf("fileversion: encode the evidence of %q: %w", path, err)
		}
		hash, raw, stored, tmp, err := w.store.stageObject(blobKind, Source{Data: encoded})
		if err != nil {
			return "", nil, err
		}
		staged[hash] = stagedObject{tmp: tmp, raw: raw, stored: stored + objectHeaderSize}
		files[path] = Entry{Hash: hash, Size: uint64(raw), Mode: 0o644}
	}
	root, objects, err := newTreeFromMap(files)
	if err != nil {
		return "", nil, err
	}
	for hash, raw := range objects {
		if err := w.store.stageTreeObject(staged, hash, raw); err != nil {
			return "", nil, err
		}
	}
	return root.String(), staged, nil
}

// captureObjectTree builds a tree over objects that are already
// published. The tree objects are staged; the leaves are not copied.
func (w *Workspace) captureObjectTree(files map[string]Entry) (string, map[Hash]stagedObject, error) {
	staged := map[Hash]stagedObject{}
	root, objects, err := newTreeFromMap(files)
	if err != nil {
		return "", nil, err
	}
	for hash, raw := range objects {
		if err := w.store.stageTreeObject(staged, hash, raw); err != nil {
			return "", nil, err
		}
	}
	return root.String(), staged, nil
}

// captureMerge overlays the states of one image on top of another.
func captureMerge(base, over map[string]FileState) map[string]FileState {
	merged := make(map[string]FileState, len(base)+len(over))
	for path, state := range base {
		merged[path] = state
	}
	for path, state := range over {
		merged[path] = state
	}
	return merged
}

// captureChanged lists the paths whose state differs between two images.
func captureChanged(from, to map[string]FileState) []string {
	paths := make([]string, 0)
	for path, want := range to {
		have, ok := from[path]
		if !ok {
			have = FileState{Type: fileTypeAbsent}
		}
		if !sameFileState(want, have) {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	return paths
}

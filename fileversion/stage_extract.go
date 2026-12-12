//go:build linux && amd64

package fileversion

// This file holds the extraction of the net change.
//
// The extraction reads the stage the producer left behind and compares it
// with the pinned pre-image. The comparison is over the sorted relative
// paths: a path only the stage holds is a creation, a path only the
// pre-image holds is a deletion, a path both hold with different bytes is
// a replacement, and a path both hold with the same bytes and the same
// mode is no action at all.
//
// The stage is enumerated with pinned directory descriptors and the
// resolution rules of the kernel: no symbolic link is followed and no
// mount is crossed.
//
// A failure yields no plan at all: a stage that cannot be read whole is
// not a stage whose differences are known.

import (
	"context"
	"fmt"
	"slices"
)

// stageEntry is one entry of a tree: the stage tree or the tree of the
// pre-image.
type stageEntry struct {
	// Path is the relative path of the entry.
	Path string

	// Mode holds the permission bits of the entry.
	Mode uint32

	// Size holds the logical length of a file.
	Size int64

	// Hash is the content hash of a file.
	Hash Hash

	// Dir says the entry is a directory.
	Dir bool
}

// extractRequest is one request to extract the net change of a stage.
type extractRequest struct {
	// scope is the scope the stage serves.
	scope StageScope

	// preimage is the pinned pre-image P.
	preimage Preimage

	// tree is the directory the copy lives in.
	tree string

	// repo is the repository the candidates are published in.
	repo *Workspace
}

// extractStagePlan compares the stage with the pre-image and pins the
// rows of the net change.
//
// The candidates are staged as objects while the stage is read, and they
// are published together with the record that pins the plan. A candidate
// that is never rooted by a record is never published, so the bytes the
// plan promises cannot be swept away between the seal and the first live
// write.
func extractStagePlan(ctx context.Context, req extractRequest) (*Plan, error) {
	if err := req.preimage.Validate(req.scope); err != nil {
		return nil, err
	}
	if req.repo == nil {
		return nil, fmt.Errorf("%w: the extraction has no repository", ErrInvalid)
	}
	if req.tree == "" {
		return nil, fmt.Errorf("%w: the extraction names no stage tree", ErrInvalid)
	}
	after, err := scanStageTree(req.tree)
	if err != nil {
		return nil, err
	}
	before, err := readPreimageEntries(req)
	if err != nil {
		return nil, err
	}
	rows, staged, err := compareStageEntries(ctx, req, before, after)
	if err != nil {
		req.repo.store.discardStaged(staged)
		return nil, err
	}
	if len(rows) == 0 {
		req.repo.store.discardStaged(staged)
		return nil, ErrNoNetChange
	}
	plan, err := NewPlan(req.scope, rows)
	if err != nil {
		req.repo.store.discardStaged(staged)
		return nil, err
	}
	plan.staged = staged
	return &plan, nil
}

// readPreimageEntries reads the entries of the committed tree of the
// pre-image.
func readPreimageEntries(req extractRequest) (map[string]stageEntry, error) {
	root, err := parseHash(req.preimage.Tree())
	if err != nil {
		return nil, err
	}
	read := req.repo.store.treeReader(nil)
	entries := map[string]stageEntry{}
	var walk func(hash Hash, prefix string) error
	walk = func(hash Hash, prefix string) error {
		children, err := read.load(hash)
		if err != nil {
			return err
		}
		for _, child := range children {
			name := child.Name
			if prefix != "" {
				name = prefix + "/" + child.Name
			}
			entries[name] = stageEntry{
				Path: name,
				Mode: child.Mode,
				Size: int64(child.Size),
				Hash: child.Hash,
				Dir:  child.Dir,
			}
			if child.Dir {
				if err := walk(child.Hash, name); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(root, ""); err != nil {
		return nil, err
	}
	return entries, nil
}

// compareStageEntries compares the sorted relative paths of the stage with
// the pre-image and produces the rows of the net change.
//
// A rename is a creation and a deletion, because the two names are two
// paths. A path that changed its kind is refused: the write service
// installs ordinary files, and a swap would be a change of a kind it does
// not know.
func compareStageEntries(ctx context.Context, req extractRequest,
	before, after map[string]stageEntry) ([]PlanRow, map[Hash]stagedObject, error) {
	paths := make([]string, 0, len(before)+len(after))
	for path := range before {
		paths = append(paths, path)
	}
	for path := range after {
		if _, known := before[path]; !known {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	staged := map[Hash]stagedObject{}
	rows := []PlanRow{}
	created := map[string]bool{}
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return nil, staged, err
		}
		old, inPreimage := before[path]
		newer, inStage := after[path]
		switch {
		case inPreimage && !inStage:
			if old.Dir {
				return nil, staged, fmt.Errorf(
					"%w: the directory %q is missing from the stage; the write service removes no directory",
					ErrUnsupportedPathType, path)
			}
			absent := FileState{Type: fileTypeAbsent}
			rows = append(rows, PlanRow{
				Path: path, AllowedActions: []string{"delete"},
				ExpectedF: fileStateOf(old), DesiredF: &absent,
			})
		case !inPreimage && inStage:
			if newer.Dir {
				// A directory only the stage holds is a creation. The
				// write service creates a directory as a control step,
				// and the row names the component it may create.
				rows = append(rows, PlanRow{
					Path: path, AllowedActions: []string{"ensureParent"},
					ExpectedF:         FileState{Type: fileTypeAbsent},
					DesiredF:          &FileState{Type: fileTypeDirectory, Mode: newer.Mode},
					AllowedNewParents: []string{path},
				})
				created[path] = true
				continue
			}
			desired, err := stageCandidate(req, newer, staged)
			if err != nil {
				return nil, staged, err
			}
			rows = append(rows, PlanRow{
				Path: path, AllowedActions: []string{"create"},
				ExpectedF: FileState{Type: fileTypeAbsent}, DesiredF: desired,
				MaxNewBytes:       newer.Size,
				AllowedNewParents: missingParents(path, before, created),
			})
		default:
			if old.Dir != newer.Dir {
				return nil, staged, fmt.Errorf("%w: the path %q changed its kind", ErrUnsupportedPathType, path)
			}
			if old.Dir {
				// The pre-image records no mode of a directory, so the
				// mode of the copy is the only one there is to
				// compare. A directory that carries another mode was
				// changed by the tool, and the write service changes
				// no directory's mode, so the plan is refused instead
				// of dropping the change.
				if newer.Mode != stageDirectoryMode {
					return nil, staged, fmt.Errorf(
						"%w: the directory %q changed its permission bits; the write service changes no directory's mode",
						ErrUnsupportedPathType, path)
				}
				continue
			}
			if old.Hash == newer.Hash && old.Mode == newer.Mode {
				continue
			}
			desired, err := stageCandidate(req, newer, staged)
			if err != nil {
				return nil, staged, err
			}
			rows = append(rows, PlanRow{
				Path: path, AllowedActions: []string{"replace"},
				ExpectedF: fileStateOf(old), DesiredF: desired,
				MaxNewBytes: newer.Size,
			})
		}
	}
	return rows, staged, nil
}

// fileStateOf returns the state of one entry of the pre-image.
func fileStateOf(entry stageEntry) FileState {
	blob := entry.Hash.String()
	return FileState{Type: fileTypeRegular, Blob: &blob, Size: uint64(entry.Size), Mode: entry.Mode}
}

// missingParents returns the ancestor directories of a path that the
// pre-image does not hold. They are derived explicitly, so the import
// creates exactly the components the approval names.
func missingParents(path string, before map[string]stageEntry, created map[string]bool) []string {
	segments := splitStagePath(path)
	missing := []string{}
	for index := 1; index < len(segments); index++ {
		parent := joinStagePath(segments[:index])
		if created[parent] {
			continue
		}
		entry, known := before[parent]
		if !known || !entry.Dir {
			missing = append(missing, parent)
		}
	}
	return missing
}

// stageCandidate stages the content of one file of the stage as an object
// and returns the state the plan wants for that path.
//
// The object is staged, not published: it becomes visible together with
// the record that pins the plan. The bytes that are staged are the bytes
// the enumeration saw, so a stage that changed under the extraction is
// refused instead of planned.
func stageCandidate(req extractRequest, entry stageEntry,
	staged map[Hash]stagedObject) (*FileState, error) {
	data, err := readStageFile(req.tree, entry.Path)
	if err != nil {
		return nil, err
	}
	digest := newObjectDigest(blobKind)
	digest.Write(data)
	var hash Hash
	digest.Sum(hash[:0])
	if hash != entry.Hash {
		return nil, fmt.Errorf("%w: the stage file %q changed under the extraction", ErrInvalid, entry.Path)
	}
	_, raw, stored, tmp, err := req.repo.store.stageObject(blobKind, Source{Data: data})
	if err != nil {
		return nil, err
	}
	if _, known := staged[hash]; !known {
		staged[hash] = stagedObject{tmp: tmp, raw: raw, stored: stored + objectHeaderSize}
	} else {
		_ = removeObjectTemp(req.repo.store.fs, tmp)
	}
	blob := hash.String()
	state := &FileState{Type: fileTypeRegular, Blob: &blob, Size: uint64(len(data)), Mode: entry.Mode}
	return state, nil
}

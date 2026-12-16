//go:build linux && amd64

package fileversion

// This file holds the materialization of the pinned pre-image.
//
// The stage is materialized from the committed pre-image P, never from a
// second read of the live tree. A second live read could put bytes into
// the stage that were never committed as P, and the net change would
// then be computed against bytes nobody committed.
//
// Every entry of P becomes a new entry of the stage: a fresh directory,
// a fresh ordinary file, a fresh symbolic link. Nothing is hard linked
// to the object store or to the live tree, so two names of one
// hard-linked inode in the live tree become two independent files.
//
// The bytes are streamed out of the content objects and verified as they
// are written: the length, the hash and the end of the object are all
// checked against what P holds. A file that does not match is removed
// again and the copy is refused.
//
// A symbolic link is preserved as a symbolic link, with the target bytes
// P recorded. The target is never followed on the host: the link is
// created, never resolved.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// stagePathBytesCap is the total of the lengths of the relative paths
// the stage may hold. The paths are stored, so they are counted as bytes.
const stagePathBytesCap = 1 << 20

// stageDirectoryMode is the mode of the directories of the copy.
//
// The manifest of the pre-image records the mode of an ordinary file and
// no mode of a directory, so the directories of the copy carry one mode
// of their own. A directory that carries another mode was changed by the
// tool, and the change is reported instead of dropped.
const stageDirectoryMode = 0o755

// stageLink is one symbolic link of the pre-image.
type stageLink struct {
	// Path is the relative path of the link inside the stage.
	Path string `json:"path"`

	// Target is the target of the link, exactly as the pre-image
	// recorded it. It is written into the stage and never resolved on
	// the host.
	Target string `json:"target"`
}

// materializeRequest is one request to materialize a pre-image.
type materializeRequest struct {
	// scope is the scope the stage serves.
	scope StageScope

	// preimage is the pinned pre-image P.
	preimage Preimage

	// tree is the directory the copy is materialized into. It has to be
	// new: a stage never reuses a directory.
	tree string

	// repo is the repository the content objects come from.
	repo *Workspace
}

// materializeResult reports what the copy holds.
type materializeResult struct {
	// Entries is the number of entries the copy holds.
	Entries int

	// Logical is the total of the logical lengths of the files.
	Logical int64

	// PathBytes is the total of the lengths of the relative paths.
	PathBytes int

	// Depth is the depth of the deepest entry.
	Depth int
}

// materializePreimage materializes the pinned pre-image into the stage.
//
// The bounds are checked before the first byte is written and again while
// the copy is written. A missing object, a corrupt object, a tree over
// the bounds or a slot without room leaves no copy behind: the stage
// tree is removed again.
func materializePreimage(ctx context.Context, req materializeRequest) (result materializeResult, err error) {
	if err := req.preimage.Validate(req.scope); err != nil {
		return materializeResult{}, err
	}
	if req.repo == nil {
		return materializeResult{}, fmt.Errorf("%w: the materialization has no repository", ErrInvalid)
	}
	if req.tree == "" || !filepath.IsAbs(req.tree) {
		return materializeResult{}, fmt.Errorf("%w: the stage tree must be an absolute path", ErrInvalid)
	}
	root, err := parseHash(req.preimage.Tree())
	if err != nil {
		return materializeResult{}, err
	}
	read := req.repo.store.treeReader(nil)
	links, err := readStageLinks(req.repo, req.preimage.Links())
	if err != nil {
		return materializeResult{}, err
	}
	plan, err := measureStageTree(read, root, links)
	if err != nil {
		return materializeResult{}, err
	}
	if err := admitStagePlan(plan); err != nil {
		return materializeResult{}, err
	}
	if err := os.MkdirAll(filepath.Dir(req.tree), 0o700); err != nil {
		return materializeResult{}, fmt.Errorf("the stage directory cannot be created: %w", err)
	}
	if err := os.Mkdir(req.tree, 0o700); err != nil {
		return materializeResult{}, fmt.Errorf("the stage tree %s cannot be created: %w", req.tree, err)
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(req.tree)
		}
	}()
	if err := materializeStageTree(ctx, req, read, root); err != nil {
		return materializeResult{}, err
	}
	if err := materializeStageLinks(req, links); err != nil {
		return materializeResult{}, err
	}
	return materializeResult{
		Entries:   plan.entries,
		Logical:   plan.logical,
		PathBytes: plan.pathBytes,
		Depth:     plan.depth,
	}, nil
}

// materializeStageTree writes the entries of the pre-image into the stage.
//
// Every entry becomes a new inode: a directory is created, a file is
// written from its content object. Nothing is linked to the object store
// or to the live tree.
func materializeStageTree(ctx context.Context, req materializeRequest, read treeReader, root Hash) error {
	var walk func(hash Hash, prefix string) error
	walk = func(hash Hash, prefix string) error {
		entries, err := read.load(hash)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := entry.Name
			if prefix != "" {
				name = prefix + "/" + entry.Name
			}
			path := filepath.Join(req.tree, filepath.FromSlash(name))
			if entry.Dir {
				if err := os.Mkdir(path, stageDirectoryMode); err != nil {
					return fmt.Errorf("the stage directory %q cannot be created: %w", name, err)
				}
				// The mode of a directory is given explicitly, so the
				// mask of the process cannot hide a change of it.
				if err := os.Chmod(path, stageDirectoryMode); err != nil {
					return fmt.Errorf("the stage directory %q cannot be given its mode: %w", name, err)
				}
				if err := walk(entry.Hash, name); err != nil {
					return err
				}
				continue
			}
			if err := materializeStageFile(req, entry.Entry, path, name); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(root, "")
}

// materializeStageFile writes one ordinary file of the pre-image into the
// stage.
//
// The file is new, the bytes are streamed out of the content object and
// the bytes that were written are verified: their length, their hash and
// the end of the object. A file that does not hold what the pre-image
// holds is removed again.
func materializeStageFile(req materializeRequest, entry Entry, path, name string) error {
	object, err := req.repo.store.openObjectFile(entry.Hash, blobKind)
	if err != nil {
		return fmt.Errorf("the content object %s of the pre-image cannot be read: %w",
			entry.Hash.String(), err)
	}
	defer object.Close()
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("the stage file %q cannot be created: %w", name, err)
	}
	digest := newObjectDigest(blobKind)
	written, err := io.CopyBuffer(struct{ io.Writer }{io.MultiWriter(file, digest)},
		struct{ io.Reader }{object}, make([]byte, 64*1024))
	if err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return fmt.Errorf("the stage file %q cannot be written: %w", name, err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return fmt.Errorf("the stage file %q cannot be synced: %w", name, err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("the stage file %q cannot be closed: %w", name, err)
	}
	if written != int64(entry.Size) {
		_ = os.Remove(path)
		return fmt.Errorf("%w: the stage file %q holds %d bytes, not the %d bytes of the pre-image",
			ErrInvalid, name, written, entry.Size)
	}
	if !bytes.Equal(digest.Sum(nil), entry.Hash[:]) {
		_ = os.Remove(path)
		return fmt.Errorf("%w: the stage file %q does not hold the bytes of the pre-image",
			ErrCorruptObject, name)
	}
	if err := os.Chmod(path, os.FileMode(entry.Mode&0o777)); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("the stage file %q cannot be given its mode: %w", name, err)
	}
	return nil
}

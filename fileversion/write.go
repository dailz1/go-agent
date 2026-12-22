package fileversion

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
)

// The write service.
//
// Every change of the managed tree goes through this one path: the
// ordinary tools, the staged imports, the restore of a switch, the rollback
// of a file and the in-place save of a program. The order of one write is
// the order of the capture contract:
//
//   - the request is resolved against the ledger and the live tree;
//   - the candidate is written into a private file of the parent directory
//     and synced;
//   - the candidate bytes are published in the repository and the intent
//     is appended and synced, so both ends of the write are durable;
//   - the live bytes are compared with the committed old state, the
//     mutation happens and the installation is verified through the
//     descriptor it was installed with;
//   - the directory chain is synced and the receipt is appended.
//
// The project lock is held from the comparison until the receipt is
// durable. Nothing is logged, synced, approved or handed to another
// goroutine between the comparison and the mutation.

// ReadForUpdate reads one path for a later write.
//
// The read returns the bytes of the file or a witnessed absence, and in
// both cases it hands out the credential that stands for what it saw. The
// credential names the committed object of the bytes when the object is
// published; a file whose bytes are not in the library gets a credential
// without an object, and a write over it is refused.
func (w *Workspace) ReadForUpdate(ctx context.Context, seat *Seat, req UpdateRequest) (UpdateRead, error) {
	if seat == nil {
		return UpdateRead{}, fmt.Errorf("fileversion: the read has no seat: %w", ErrInvalid)
	}
	if err := validChangePath(req.Path); err != nil {
		return UpdateRead{}, err
	}
	if seat.CopyID() != req.Copy.CopyID {
		return UpdateRead{}, fmt.Errorf("fileversion: the read belongs to the copy %q, not to %q: %w",
			req.Copy.CopyID, seat.CopyID(), ErrStaleRead)
	}
	root, err := openWriteDir(w.path)
	if err != nil {
		return UpdateRead{}, err
	}
	defer root.Close()
	read := UpdateRead{Path: req.Path}
	info, err := root.Lstat(req.Path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		read.Absent = true
	case err != nil:
		return read, fmt.Errorf("fileversion: the path %q may not be stat'ed: %w", req.Path, err)
	case info.Mode()&fs.ModeSymlink != 0:
		return read, fmt.Errorf("fileversion: the path %q is a link: %w", req.Path, ErrUnsupportedPathType)
	case !info.Mode().IsRegular():
		return read, fmt.Errorf("fileversion: the path %q is not an ordinary file: %w", req.Path, ErrUnsupportedPathType)
	default:
		data, err := readWholeFile(root, req.Path)
		if err != nil {
			return read, err
		}
		read.Data = data
		read.Mode = uint32(info.Mode().Perm())
	}
	state := FileState{Type: fileTypeRegular, Size: uint64(len(read.Data)), Mode: read.Mode}
	if read.Absent {
		state = FileState{Type: fileTypeAbsent}
	} else if blob, ok := w.publishedBlob(ctx, read.Data); ok {
		state.Blob = &blob
	}
	read.Credential = ReadCredential{
		ReadID:    readIDOf(req, state),
		HostRunNo: req.Copy.Generation,
		Copy:      req.Copy,
		Path:      req.Path,
		State:     state,
	}
	return read, nil
}

// Create installs a file where no file was.
func (w *Workspace) Create(ctx context.Context, seat *Seat, req WriteRequest) (WriteReceipt, error) {
	return w.write(ctx, seat, req, writeActionCreate)
}

// Replace installs new bytes over an existing file.
func (w *Workspace) Replace(ctx context.Context, seat *Seat, req WriteRequest) (WriteReceipt, error) {
	return w.write(ctx, seat, req, writeActionReplace)
}

// Delete removes an existing file.
func (w *Workspace) Delete(ctx context.Context, seat *Seat, req WriteRequest) (WriteReceipt, error) {
	return w.write(ctx, seat, req, writeActionDelete)
}

// EnsureParent creates one approved missing ancestor directory.
//
// The call is the broker's own: it creates exactly one component, the one
// the approval names, and it is recorded as a directory control step, so it
// never belongs to the file difference of a tool.
func (w *Workspace) EnsureParent(ctx context.Context, seat *Seat, req WriteRequest) (WriteReceipt, error) {
	if !slices.Contains(req.Row.AllowedNewParents, req.Row.Path) {
		return WriteReceipt{}, fmt.Errorf("fileversion: the approval does not name the parent %q: %w",
			req.Row.Path, ErrApprovalStale)
	}
	return w.write(ctx, seat, req, writeActionEnsureParent)
}

// write runs one write from the resolution to the receipt.
func (w *Workspace) write(ctx context.Context, seat *Seat, req WriteRequest, action string) (WriteReceipt, error) {
	plan, err := w.resolveWrite(ctx, seat, req, action)
	if err != nil {
		return WriteReceipt{}, err
	}
	if plan.done != nil {
		return repeatReceipt(*plan.done, req)
	}
	dir, err := w.openParent(plan)
	if err != nil {
		return WriteReceipt{}, err
	}
	defer dir.Close()
	if action == writeActionEnsureParent {
		return w.ensureParent(ctx, plan, req, dir)
	}
	candidate := plan.candidate
	var temp *preparedTemp
	var staged stagedCandidate
	published := false
	if action != writeActionDelete {
		temp, err = prepareCandidate(dir, plan, req)
		if err != nil {
			return WriteReceipt{}, err
		}
		defer func() {
			temp.close()
			_ = dir.Remove(temp.name)
		}()
		staged, err = w.stageCandidate(temp.data)
		if err != nil {
			return WriteReceipt{}, err
		}
		defer func() {
			if !published {
				_ = removeObjectTemp(w.store.fs, staged.tmp)
			}
		}()
		if plan.candidate.Blob == nil || *plan.candidate.Blob != staged.hash.String() {
			return WriteReceipt{}, fmt.Errorf("fileversion: the candidate object %s does not match the proposed bytes: %w",
				staged.hash.String(), ErrInvalid)
		}
	}
	if err := w.intentPhase(ctx, plan, req, temp, candidate, staged); err != nil {
		return WriteReceipt{}, err
	}
	published = true
	return w.applyAndReceipt(ctx, plan, req, dir, temp, candidate)
}

// intentPhase publishes the candidate object and appends the intent of the
// write. The publication, the frame and the sync of both are one
// transaction under the project lock: a sweep or another commit can not
// interleave between the object and the record that roots it.
func (w *Workspace) intentPhase(ctx context.Context, plan writePlan, req WriteRequest, temp *preparedTemp, candidate FileState, staged stagedCandidate) error {
	return w.withProject(ctx, func(idx *index) error {
		if req.laneGuard != nil {
			if err := req.laneGuard(idx); err != nil {
				return err
			}
		}
		return w.appendIntent(plan, req, temp, candidate, staged)
	})
}

// repeatReceipt answers a call for an ordinal that was already written.
// The write is never applied twice.
func repeatReceipt(receipt WriteReceipt, req WriteRequest) (WriteReceipt, error) {
	switch receipt.Status {
	case writeStatusVerified:
		return receipt, nil
	case writeStatusIndeterminate:
		return receipt, fmt.Errorf("fileversion: the write %d of %q is indeterminate: %w",
			req.Ordinal, req.Operation, ErrRecoveryRequired)
	default:
		return receipt, fmt.Errorf("fileversion: the write %d of %q was refused: %w",
			req.Ordinal, req.Operation, ErrWriteConflict)
	}
}

// ensureParent creates the approved missing component and records it as a
// directory control step.
func (w *Workspace) ensureParent(ctx context.Context, plan writePlan, req WriteRequest, dir writeDir) (WriteReceipt, error) {
	candidate := FileState{Type: fileTypeDirectory, Mode: plan.proposed.Mode}
	if err := w.intentPhase(ctx, plan, req, nil, candidate, stagedCandidate{}); err != nil {
		return WriteReceipt{}, err
	}
	return w.applyAndReceipt(ctx, plan, req, dir, nil, candidate)
}

// openParent opens the directory that holds the target and checks that it
// is still the directory the resolution saw.
func (w *Workspace) openParent(plan writePlan) (writeDir, error) {
	dir, err := openWriteDir(filepath.Join(w.path, plan.parent))
	if err != nil {
		return nil, err
	}
	info, err := dir.Stat()
	if err != nil {
		dir.Close()
		return nil, fmt.Errorf("fileversion: the parent %q may not be stat'ed: %w", plan.parent, err)
	}
	id, ok := identityOf(info)
	if !ok {
		dir.Close()
		return nil, fmt.Errorf("fileversion: the identity of the parent %q is not available: %w", plan.parent, ErrUnsupported)
	}
	if id != plan.parentID {
		dir.Close()
		return nil, fmt.Errorf("fileversion: the parent %q was replaced: %w", plan.parent, ErrRootChanged)
	}
	return dir, nil
}

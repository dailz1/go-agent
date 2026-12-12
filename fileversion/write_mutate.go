package fileversion

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// mutateTarget changes the live tree. The create installs the candidate
// with no-replace semantics, the replace renames it onto the target, the
// delete unlinks the verified entry and the control step creates one
// directory.
func mutateTarget(dir writeDir, plan writePlan, temp *preparedTemp) error {
	switch plan.action {
	case writeActionCreate:
		if err := dir.Link(temp.name, plan.name); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return fmt.Errorf("fileversion: the path %q is already there: %w", plan.path, ErrWriteConflict)
			}
			return fmt.Errorf("fileversion: install %q: %w", plan.path, err)
		}
		if err := dir.Remove(temp.name); err != nil {
			return fmt.Errorf("fileversion: drop the candidate name of %q: %w", plan.path, err)
		}
		return nil
	case writeActionReplace:
		if err := dir.Rename(temp.name, plan.name); err != nil {
			return fmt.Errorf("fileversion: install %q: %w", plan.path, err)
		}
		return nil
	case writeActionDelete:
		if err := dir.Remove(plan.name); err != nil {
			return fmt.Errorf("fileversion: remove %q: %w", plan.path, err)
		}
		return nil
	case writeActionEnsureParent:
		if err := dir.Mkdir(plan.name, os.FileMode(plan.proposed.Mode)); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return fmt.Errorf("fileversion: the directory %q is already there: %w", plan.path, ErrWriteConflict)
			}
			return fmt.Errorf("fileversion: create the directory %q: %w", plan.path, err)
		}
		return nil
	}
	return fmt.Errorf("fileversion: unknown write action %q: %w", plan.action, ErrInvalid)
}

// verifyInstall checks the installation through the descriptor it was
// installed with. A later read of the name is not a substitute.
func verifyInstall(dir writeDir, plan writePlan, temp *preparedTemp) (string, error) {
	switch plan.action {
	case writeActionCreate, writeActionReplace:
		data, err := io.ReadAll(io.NewSectionReader(temp.file, 0, maxDecodeBytes+1))
		if err != nil {
			return "", fmt.Errorf("fileversion: read the installed file of %q: %w", plan.path, err)
		}
		if !bytes.Equal(data, temp.data) {
			return "", fmt.Errorf("fileversion: the installed file of %q holds other bytes: %w",
				plan.path, ErrWriteConflict)
		}
		info, err := temp.file.Stat()
		if err != nil {
			return "", fmt.Errorf("fileversion: stat the installed file of %q: %w", plan.path, err)
		}
		id, ok := identityOf(info)
		if !ok || id != temp.identity {
			return "", fmt.Errorf("fileversion: the installed file of %q is another object: %w",
				plan.path, ErrWriteConflict)
		}
		return id, nil
	case writeActionDelete:
		if _, err := dir.Lstat(plan.name); err == nil {
			return "", fmt.Errorf("fileversion: the path %q is still there: %w", plan.path, ErrWriteConflict)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("fileversion: the path %q may not be stat'ed: %w", plan.path, err)
		}
		return "", nil
	case writeActionEnsureParent:
		info, err := dir.Lstat(plan.name)
		if err != nil {
			return "", fmt.Errorf("fileversion: the directory %q may not be stat'ed: %w", plan.path, err)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("fileversion: the path %q is not a directory: %w", plan.path, ErrWriteConflict)
		}
		id, ok := identityOf(info)
		if !ok {
			return "", fmt.Errorf("fileversion: the identity of %q is not available: %w", plan.path, ErrUnsupported)
		}
		return id, nil
	}
	return "", fmt.Errorf("fileversion: unknown write action %q: %w", plan.action, ErrInvalid)
}

// syncDirectoryChain syncs the directory of the target and every ancestor
// above it, bottom-up, so the names of the change are durable.
func (w *Workspace) syncDirectoryChain(plan writePlan, dir writeDir) error {
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("fileversion: sync the directory of %q: %w", plan.path, err)
	}
	if plan.parent == "" {
		return nil
	}
	parts := strings.Split(plan.parent, "/")
	for i := len(parts) - 2; i >= 0; i-- {
		prefix := strings.Join(parts[:i+1], "/")
		ancestor, err := openWriteDir(filepath.Join(w.path, prefix))
		if err != nil {
			return err
		}
		err = ancestor.Sync()
		ancestor.Close()
		if err != nil {
			return fmt.Errorf("fileversion: sync the directory %q: %w", prefix, err)
		}
	}
	return nil
}

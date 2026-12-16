package fileversion

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// The resolution of a path in the live tree.
//
// Every component of the path is checked: an ancestor that is a link, an
// ancestor that is not a directory, a target that is a link and a target
// that is a special file are refused. The identity of the parent directory
// is recorded, so an installation is refused when the parent moved between
// the resolution and the mutation.

// resolveAgainstTree reads the live tree and fills the parent, the name and
// the parent identity of the write.
func (w *Workspace) resolveAgainstTree(plan *writePlan, req WriteRequest) error {
	if w.protectedPath(plan.path) {
		return fmt.Errorf("fileversion: the path %q is protected: %w", plan.path, ErrOutsideScope)
	}
	plan.parent, plan.name = path.Split(plan.path)
	plan.parent = strings.TrimSuffix(plan.parent, "/")
	root, err := openWriteDir(w.path)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := checkAncestorChain(root, plan.parent); err != nil {
		return err
	}
	id, err := dirIdentity(root, plan.parent)
	if err != nil {
		return err
	}
	plan.parentID = id
	return checkTargetType(root, plan.path)
}

// checkAncestorChain checks every component of the parent path. A missing
// ancestor is not an absence of the target: the write has no directory to
// install into.
func checkAncestorChain(root writeDir, parent string) error {
	if parent == "" {
		return nil
	}
	parts := strings.Split(parent, "/")
	for i := range parts {
		prefix := strings.Join(parts[:i+1], "/")
		info, err := root.Lstat(prefix)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("fileversion: the ancestor %q does not exist: %w", prefix, ErrOutsideScope)
			}
			return fmt.Errorf("fileversion: the ancestor %q may not be stat'ed: %w", prefix, err)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("fileversion: the ancestor %q is a link: %w", prefix, ErrUnsupportedPathType)
		}
		if !info.IsDir() {
			return fmt.Errorf("fileversion: the ancestor %q is not a directory: %w", prefix, ErrUnsupportedPathType)
		}
	}
	return nil
}

// checkTargetType checks the type of the target. A link and a special file
// are refused; an ordinary file and a witnessed absence are left to the
// comparison at the mutation point.
func checkTargetType(root writeDir, target string) error {
	info, err := root.Lstat(target)
	switch {
	case err == nil:
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("fileversion: the path %q is a link: %w", target, ErrUnsupportedPathType)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("fileversion: the path %q is not an ordinary file: %w", target, ErrUnsupportedPathType)
		}
		return nil
	case errors.Is(err, fs.ErrNotExist):
		return nil
	default:
		return fmt.Errorf("fileversion: the path %q may not be stat'ed: %w", target, err)
	}
}

// dirIdentity returns the physical identity of a directory of the tree.
func dirIdentity(root writeDir, parent string) (string, error) {
	var info os.FileInfo
	var err error
	if parent == "" {
		info, err = root.Stat()
	} else {
		info, err = root.Lstat(parent)
	}
	if err != nil {
		return "", fmt.Errorf("fileversion: the parent %q may not be stat'ed: %w", parent, err)
	}
	id, ok := identityOf(info)
	if !ok {
		return "", fmt.Errorf("fileversion: the identity of the parent %q is not available: %w", parent, ErrUnsupported)
	}
	return id, nil
}

// protectedPath reports whether a path lies under a path the workspace
// never reads: the version repository, the root registry and its locks.
func (w *Workspace) protectedPath(rel string) bool {
	target := filepath.Join(w.path, rel)
	for _, never := range w.neverPaths(nil) {
		if target == never || strings.HasPrefix(target, never+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

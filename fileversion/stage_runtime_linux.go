//go:build linux && amd64

package fileversion

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"syscall"
)

// RuntimeFile is one approved file the staging area copies into its
// synthetic root: the shell, the executables, the interpreters and the
// libraries a command needs. The host filesystem is never bound into the
// stage, so a command only sees what this list names.
type RuntimeFile struct {
	// Source is the absolute path of the file on the host.
	Source string `json:"source"`

	// Target is the absolute path the file takes inside the synthetic
	// root.
	Target string `json:"target"`

	// Mode is the permission bits the copy carries. A file with an
	// execute bit is an approved command; the others are libraries.
	Mode uint32 `json:"mode"`

	// Digest is the hex sha256 of the source content, taken when the
	// manifest is built.
	Digest string `json:"digest"`
}

// RuntimeManifest is the verified list of files one command may run
// against. Every digest is taken when the manifest is built and checked
// again before the wrapper copies anything, so a file that changed in
// between is refused instead of copied.
type RuntimeManifest struct {
	Files []RuntimeFile `json:"files"`
}

// NewRuntimeManifest builds a manifest from the approved files. The
// digest of every file is taken here, so the wrapper can prove later
// that it copied the bytes that were approved.
func NewRuntimeManifest(files []RuntimeFile) (RuntimeManifest, error) {
	if len(files) == 0 {
		return RuntimeManifest{}, fmt.Errorf("%w: the runtime manifest is empty", ErrInvalid)
	}
	out := RuntimeManifest{Files: make([]RuntimeFile, 0, len(files))}
	for _, file := range files {
		if !filepath.IsAbs(file.Source) {
			return RuntimeManifest{}, fmt.Errorf("%w: the runtime source %q is not absolute", ErrInvalid, file.Source)
		}
		if !filepath.IsAbs(file.Target) {
			return RuntimeManifest{}, fmt.Errorf("%w: the runtime target %q is not absolute", ErrInvalid, file.Target)
		}
		if file.Mode == 0 {
			file.Mode = 0o555
		}
		info, err := os.Stat(file.Source)
		if err != nil {
			return RuntimeManifest{}, fmt.Errorf("runtime file %s: %w", file.Source, err)
		}
		if !info.Mode().IsRegular() {
			return RuntimeManifest{}, fmt.Errorf("%w: the runtime file %s is not a regular file", ErrInvalid, file.Source)
		}
		digest, err := fileDigest(file.Source)
		if err != nil {
			return RuntimeManifest{}, fmt.Errorf("runtime file %s: %w", file.Source, err)
		}
		file.Digest = digest
		out.Files = append(out.Files, file)
	}
	sort.Slice(out.Files, func(i, j int) bool {
		return out.Files[i].Target < out.Files[j].Target
	})
	return out, nil
}

// Allows reports whether the target is an approved command. The
// command of a run is resolved against this list and never against the
// host's own search path, so a command name cannot reach a program the
// manifest does not name.
func (m RuntimeManifest) Allows(target string) bool {
	for _, file := range m.Files {
		if file.Target == target && file.Mode&0o111 != 0 {
			return true
		}
	}
	return false
}

// install copies the approved files into the synthetic root. The digest
// of every source is checked first: a file that changed since the
// manifest was built is refused, and nothing is copied.
func (m RuntimeManifest) install(root string) error {
	for _, file := range m.Files {
		digest, err := fileDigest(file.Source)
		if err != nil {
			return fmt.Errorf("runtime file %s: %w", file.Source, err)
		}
		if digest != file.Digest {
			return fmt.Errorf("%w: the runtime file %s changed since it was approved", ErrInvalid, file.Source)
		}
		target := filepath.Join(root, file.Target)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return fmt.Errorf("runtime directory %s: %w", filepath.Dir(target), err)
		}
		if err := copyRuntimeFile(file, target); err != nil {
			return err
		}
	}
	return nil
}

// copyRuntimeFile copies one approved file. Both descriptors are
// close-on-exec: the wrapper never leaves a host file open across the
// payload's exec.
func copyRuntimeFile(file RuntimeFile, target string) error {
	source, err := os.OpenFile(file.Source, os.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("runtime file %s: %w", file.Source, err)
	}
	defer source.Close()
	destination, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|syscall.O_CLOEXEC, os.FileMode(file.Mode))
	if err != nil {
		return fmt.Errorf("runtime file %s: %w", target, err)
	}
	defer destination.Close()
	if _, err := io.CopyBuffer(struct{ io.Writer }{destination}, struct{ io.Reader }{source}, make([]byte, 64*1024)); err != nil {
		return fmt.Errorf("runtime file %s: %w", target, err)
	}
	return destination.Close()
}

// fileDigest returns the hex sha256 of a file.
func fileDigest(path string) (string, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return "", err
	}
	defer file.Close()
	digest := sha256.New()
	if _, err := io.CopyBuffer(digest, struct{ io.Reader }{file}, make([]byte, 64*1024)); err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

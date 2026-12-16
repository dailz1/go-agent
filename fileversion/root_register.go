package fileversion

// The registration of a physical root. The checks run under the registry
// lock: the path, the physical identity, the overlap with the other
// registered roots and the aliases among them.

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// RegisterRoot registers the physical root at path, or returns the
// registration that already describes it.
//
// The registration checks the path, the physical identity, the overlap with
// the other registered roots and the aliases among them. Every check runs
// under the registry lock, and there is no option that skips one.
func (r *RootRegistry) RegisterRoot(ctx context.Context, path string) (Registration, error) {
	release, err := r.lock(ctx)
	if err != nil {
		return Registration{}, err
	}
	defer release()
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.registerRoot(path)
}

// registerRoot registers a root. The caller holds the registry lock.
//
// A physical object is registered under exactly one path, and two
// registered roots never overlap. The four ways a candidate can fail are
// kept apart, because they need different recoveries: a replaced root, an
// alias of another registration, a copy of a registered root and an
// overlapping path.
func (r *RootRegistry) registerRoot(path string) (Registration, error) {
	canonical, identity, fsID, err := resolveRootPath(path)
	if err != nil {
		return Registration{}, err
	}
	marker, err := ensureRootMarker(canonical)
	if err != nil {
		return Registration{}, err
	}
	file, err := r.read()
	if err != nil {
		return Registration{}, err
	}
	for _, existing := range file.Roots {
		other, ok := parseIdentity(existing.Registration.PersistentRootHandle)
		if !ok {
			return Registration{}, fmt.Errorf("fileversion: the registration %q has no usable handle: %w",
				existing.Registration.RegistrationID, ErrCorruptLog)
		}
		switch {
		case existing.Registration.CanonicalPath == canonical && other == identity:
			if existing.Registration.MarkerID != marker {
				return Registration{}, fmt.Errorf("fileversion: the root %s carries another marker: %w",
					canonical, ErrRootChanged)
			}
			return existing.Registration, nil
		case existing.Registration.CanonicalPath == canonical:
			return Registration{}, fmt.Errorf("fileversion: the root %s was replaced: %w", canonical, ErrRootChanged)
		case other == identity:
			return Registration{}, fmt.Errorf("fileversion: the root %s is the same object as the registered root %s: %w",
				canonical, existing.Registration.CanonicalPath, ErrRootOverlap)
		case existing.Registration.MarkerID == marker:
			return Registration{}, fmt.Errorf("fileversion: the root %s carries the marker of the registered root %s: %w",
				canonical, existing.Registration.CanonicalPath, ErrRootOverlap)
		case overlapsPath(existing.Registration.CanonicalPath, canonical):
			return Registration{}, fmt.Errorf("fileversion: the root %s overlaps the registered root %s: %w",
				canonical, existing.Registration.CanonicalPath, ErrRootOverlap)
		}
	}
	registration := Registration{
		RegistrationID:       newRegistrationID(),
		CanonicalPath:        canonical,
		FsID:                 fsID,
		HandleType:           "dir",
		PersistentRootHandle: identity.handle(),
		MarkerID:             marker,
	}
	file.Roots = append(file.Roots, RegisteredRoot{Registration: registration, CopyIDs: []string{}})
	if err := r.write(file); err != nil {
		return Registration{}, err
	}
	return registration, nil
}

// overlapsPath reports whether one canonical path contains the other.
func overlapsPath(a, b string) bool {
	if a == b {
		return true
	}
	separator := string(filepath.Separator)
	return strings.HasPrefix(b, a+separator) || strings.HasPrefix(a, b+separator)
}

// RegisterCopy adds a copy to a registered root. The copy lock of a copy is
// named after the copy, so the copy list of a root orders the copy locks.
func (r *RootRegistry) RegisterCopy(ctx context.Context, registrationID, copyID string) error {
	if !validCopyID(copyID) {
		return fmt.Errorf("fileversion: the copy ID %q is not usable: %w", copyID, ErrInvalid)
	}
	release, err := r.lock(ctx)
	if err != nil {
		return err
	}
	defer release()
	r.mu.Lock()
	defer r.mu.Unlock()
	file, err := r.read()
	if err != nil {
		return err
	}
	for i := range file.Roots {
		if file.Roots[i].Registration.RegistrationID != registrationID {
			continue
		}
		if !slices.Contains(file.Roots[i].CopyIDs, copyID) {
			file.Roots[i].CopyIDs = append(file.Roots[i].CopyIDs, copyID)
			slices.Sort(file.Roots[i].CopyIDs)
		}
		return r.write(file)
	}
	return fmt.Errorf("fileversion: the registration %q is unknown: %w", registrationID, ErrNotFound)
}

// copyIDs lists the copies of a registered root. The registry file is
// published by a rename, so a read without the registry lock still sees one
// whole file.
func (r *RootRegistry) copyIDs(registrationID string) ([]string, error) {
	file, err := r.read()
	if err != nil {
		return nil, err
	}
	for _, root := range file.Roots {
		if root.Registration.RegistrationID == registrationID {
			return slices.Clone(root.CopyIDs), nil
		}
	}
	return nil, fmt.Errorf("fileversion: the registration %q is unknown: %w", registrationID, ErrNotFound)
}

// validCopyID reports whether a copy identifier can name a lock file.
func validCopyID(id string) bool {
	if id == "" || len(id) > maxCopyIDLen {
		return false
	}
	for _, c := range id {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// newRegistrationID mints the identity of a registration.
func newRegistrationID() string {
	id, err := randHex(16)
	if err != nil {
		return ""
	}
	return id
}

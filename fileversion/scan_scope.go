package fileversion

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// ScanOccasion names why a full scan runs. Every occasion reads the whole
// scope: a scan of a part of the tree is a target read, not a full scan.
type ScanOccasion string

const (
	// ScanFirstBaseline is the scan of a copy that has no version yet.
	ScanFirstBaseline ScanOccasion = "firstBaseline"
	// ScanOpening is the scan that opens a round.
	ScanOpening ScanOccasion = "opening"
	// ScanRoundEnd is the scan at the end of a round.
	ScanRoundEnd ScanOccasion = "roundEnd"
	// ScanPreSwitch is the scan before a version switch.
	ScanPreSwitch ScanOccasion = "preSwitch"
	// ScanPreFork is the scan before a version is forked.
	ScanPreFork ScanOccasion = "preFork"
	// ScanSingleFetch is the scan before one file is fetched.
	ScanSingleFetch ScanOccasion = "singleFetch"
	// ScanManualSave is the scan of a manual save.
	ScanManualSave ScanOccasion = "manualSave"
	// ScanUnknownPre is the scan before an unknown write set.
	ScanUnknownPre ScanOccasion = "unknownPre"
	// ScanUnknownPost is the scan after an unknown write set.
	ScanUnknownPost ScanOccasion = "unknownPost"
)

// knownScanOccasions lists the occasions a scan may run for.
var knownScanOccasions = []ScanOccasion{
	ScanFirstBaseline, ScanOpening, ScanRoundEnd, ScanPreSwitch, ScanPreFork,
	ScanSingleFetch, ScanManualSave, ScanUnknownPre, ScanUnknownPost,
}

// Valid reports whether the occasion is one a full scan may run for.
func (o ScanOccasion) Valid() bool { return slices.Contains(knownScanOccasions, o) }

// ScanScope is the frozen scope of one scan: the rules, the paths that are
// never read and the hash that identifies them. It is fixed for the whole
// operation and never widened in the middle of it.
type ScanScope struct {
	// Rules are the scope rules of the operation.
	Rules Scope

	// Never are the relative path prefixes the scan never reads.
	Never []string

	// Hash identifies the frozen scope.
	Hash string
}

// NewScanScope freezes the scope of one operation.
//
// The rules come from the caller. The never list holds absolute paths —
// the version repository, the locks, the session store, the private
// staging area — and the ones inside the managed root become relative
// prefixes; the ones outside it are never reachable anyway. The root
// marker is always excluded: it belongs to the registration of the root,
// not to the content of the copy.
func NewScanScope(root string, rules Scope, never []string) (ScanScope, error) {
	if root == "" {
		return ScanScope{}, fmt.Errorf("fileversion: the scan scope has no root: %w", ErrInvalid)
	}
	prefixes := []string{rootMarkerName}
	for _, p := range never {
		rel, ok := relativeToRoot(root, p)
		if !ok {
			continue
		}
		if rel == "" {
			return ScanScope{}, fmt.Errorf("fileversion: the scan scope excludes the whole root: %w", ErrInvalid)
		}
		prefixes = append(prefixes, rel)
	}
	slices.Sort(prefixes)
	prefixes = slices.Compact(prefixes)
	scope := ScanScope{Rules: rules, Never: prefixes}
	hash, err := scopeDigest(scope)
	if err != nil {
		return ScanScope{}, err
	}
	scope.Hash = hash
	return scope, nil
}

// scopeDigest hashes the frozen scope.
func scopeDigest(scope ScanScope) (string, error) {
	payload, err := encodeCanonical(struct {
		Rules Scope    `json:"rules"`
		Never []string `json:"never"`
	}{Rules: scope.Rules, Never: scope.Never})
	if err != nil {
		return "", fmt.Errorf("fileversion: encode the scan scope: %w", err)
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

// relativeToRoot turns an absolute path into a path relative to the root.
// It reports false when the path is outside the root.
func relativeToRoot(root, path string) (string, bool) {
	if path == "" {
		return "", false
	}
	clean := filepath.Clean(path)
	base := filepath.Clean(root)
	if clean == base {
		return "", true
	}
	rel, err := filepath.Rel(base, clean)
	if err != nil {
		return "", false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// underPrefix reports whether a relative path is a path or a path under a
// prefix.
func underPrefix(rel, prefix string) bool {
	if prefix == "" {
		return false
	}
	return rel == prefix || strings.HasPrefix(rel, prefix+"/")
}

// Excluded reports whether a relative path is never read.
func (s ScanScope) Excluded(rel string) bool {
	for _, p := range s.Rules.Excludes {
		if underPrefix(rel, p) {
			return true
		}
	}
	for _, p := range s.Never {
		if underPrefix(rel, p) {
			return true
		}
	}
	return false
}

// Writable reports whether a relative path may be written. The paths the
// scan never reads are not writable either: the version repository, the
// locks, the session store, the private staging area and the marker of the
// root.
func (s ScanScope) Writable(rel string) bool { return !s.Excluded(rel) }

// ProgramOwned reports whether a relative path belongs to the program
// component. The scan carries that content along instead of reading it
// from the tree.
func (s ScanScope) ProgramOwned(rel string) bool {
	for _, p := range s.Rules.ProgramOwnedPaths {
		if underPrefix(rel, p) {
			return true
		}
	}
	return false
}

// InScope reports whether a relative path is inside the scope of the scan.
func (s ScanScope) InScope(rel string) bool {
	if s.Excluded(rel) || s.ProgramOwned(rel) {
		return false
	}
	if len(s.Rules.OrdinaryIncludes) == 0 {
		return true
	}
	for _, p := range s.Rules.OrdinaryIncludes {
		if underPrefix(rel, p) {
			return true
		}
	}
	return false
}

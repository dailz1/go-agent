package fileversion

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// The full scan.
//
// A full scan reads the whole managed root of one copy and reports what it
// saw: every ordinary file, its type, its permission bits, its length, its
// mtime and the change indicator the filesystem offers. The scan is stable
// or it is nothing: the tree is read again at the end of every attempt and
// an attempt whose tree moved is thrown away whole.
//
// The scope of a scan is frozen before the first attempt. The rules, the
// paths that are never read and the program component that is carried
// along are fixed for the whole operation, and the version repository, the
// locks, the session store and the private staging areas are never part of
// it.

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

// ProgramComponent is one completed program component: the instance that
// produced it and the tree of its last completed export. A scan carries
// the component along instead of reading the program-owned paths.
type ProgramComponent struct {
	// InstanceID names the program instance.
	InstanceID string

	// Tree is the tree of the last completed export.
	Tree string
}

// ScanRequest is one request for a full scan of a managed root.
type ScanRequest struct {
	// Occasion names why the scan runs.
	Occasion ScanOccasion

	// Rules are the scope rules of the operation.
	Rules Scope

	// Never are the absolute paths the scan must never read: the version
	// repository, the locks, the session store and the private staging
	// area.
	Never []string

	// Program is the last completed program component carried along.
	Program *ProgramComponent

	// Base is the committed version the scan is compared against.
	Base VersionRef

	// Timeout bounds the whole invocation. Zero means the timeout of the
	// scope rules, and the default is 120 seconds.
	Timeout time.Duration
}

// ScannedFile is one file the scan read.
type ScannedFile struct {
	// Path is the relative path of the file.
	Path string

	// Mode is the permission bits of the file.
	Mode uint32

	// Size is the length of the bytes the scan read.
	Size uint64

	// Hash is the content hash of the bytes the scan read.
	Hash Hash

	// MTime is the modification time the scan saw.
	MTime int64

	// Change is the change indicator the filesystem offered, when it has
	// one.
	Change int64
}

// ScanResult is what a full scan observed.
type ScanResult struct {
	// Files are the observed files by relative path.
	Files map[string]ScannedFile

	// Added are the paths the base does not hold.
	Added []string

	// Modified are the paths whose content or permission bits changed.
	Modified []string

	// Removed are the paths the base holds and the tree no longer has.
	Removed []string

	// Window is the window of the attempt that settled.
	Window ScanWindow

	// Attempts are the windows of every attempt, in order.
	Attempts []ScanWindow

	// Program is the program component carried along.
	Program *ProgramComponent

	// Scope is the frozen scope of the operation.
	Scope ScanScope
}

// liveTree is the seam a scan reads the managed tree through. Every read
// and every stat of a scan goes through it, so a test can put a fault
// where the disk would have one.
type liveTree interface {
	// Open opens a path relative to the managed root.
	Open(name string) (liveFile, error)

	// Lstat stats a path relative to the managed root without following
	// the last element.
	Lstat(name string) (os.FileInfo, error)

	// ReadDir lists the entries of a directory relative to the managed
	// root.
	ReadDir(name string) ([]string, error)

	// Stat stats the managed root itself.
	Stat() (os.FileInfo, error)

	// Close releases the root.
	Close() error
}

// liveFile is one open file of the managed tree.
type liveFile interface {
	io.Reader
	Stat() (os.FileInfo, error)
	Close() error
}

// openLiveTree opens the managed root for a scan. It is the seam the
// tests replace.
var openLiveTree = func(path string) (liveTree, error) { return openOSTree(path) }

// osTree is the production seam: the managed root opened as a descriptor,
// so every path is resolved inside it and a link cannot lead out of it.
type osTree struct {
	root *os.Root
}

// openOSTree opens the managed root as a descriptor.
func openOSTree(path string) (*osTree, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, fmt.Errorf("fileversion: open the managed root: %w", err)
	}
	return &osTree{root: root}, nil
}

// Open opens a path relative to the managed root.
func (t *osTree) Open(name string) (liveFile, error) { return t.root.Open(name) }

// Lstat stats a path relative to the managed root.
func (t *osTree) Lstat(name string) (os.FileInfo, error) { return t.root.Lstat(name) }

// ReadDir lists the entries of a directory relative to the managed root.
func (t *osTree) ReadDir(name string) ([]string, error) {
	dir := name
	if dir == "" {
		dir = "."
	}
	entries, err := fs.ReadDir(t.root.FS(), dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	return names, nil
}

// Stat stats the managed root itself.
func (t *osTree) Stat() (os.FileInfo, error) { return t.root.Stat(".") }

// Close releases the root.
func (t *osTree) Close() error { return t.root.Close() }

// liveTreeOf opens the managed tree of a scan and checks it against the
// held root descriptor: the registered name must still name the same
// physical directory.
func (w *Workspace) liveTreeOf() (liveTree, error) {
	info, err := w.root.Stat()
	if err != nil {
		return nil, fmt.Errorf("fileversion: stat the held root: %w", err)
	}
	held, ok := devInoOf(info)
	if !ok {
		return nil, fmt.Errorf("fileversion: the identity of the held root is not available: %w", ErrUnsupported)
	}
	if held.Dev != w.rootID.Dev || held.Ino != w.rootID.Ino {
		return nil, fmt.Errorf("fileversion: the held root changed: %w", ErrRootChanged)
	}
	tree, err := openLiveTree(w.path)
	if err != nil {
		return nil, err
	}
	opened, err := tree.Stat()
	if err != nil {
		_ = tree.Close()
		return nil, fmt.Errorf("fileversion: stat the managed root: %w", err)
	}
	id, ok := devInoOf(opened)
	if !ok {
		_ = tree.Close()
		return nil, fmt.Errorf("fileversion: the identity of the managed root is not available: %w", ErrUnsupported)
	}
	if id.Dev != w.rootID.Dev || id.Ino != w.rootID.Ino {
		_ = tree.Close()
		return nil, fmt.Errorf("fileversion: the registered name names another directory: %w", ErrRootChanged)
	}
	return tree, nil
}

// neverPaths are the paths a scan of this workspace never reads: the
// version repository with its locks, the root registry with its lock, and
// the paths the caller named.
func (w *Workspace) neverPaths(named []string) []string {
	paths := []string{w.store.root, w.registry.path, w.registry.lockPath, w.registry.pinPath}
	return append(paths, named...)
}

// scanTimeout is the bound of one scan invocation: the request first, then
// the scope rules, then the default.
func scanTimeout(req ScanRequest) (time.Duration, error) {
	if req.Timeout < 0 {
		return 0, fmt.Errorf("fileversion: the scan timeout %s is not positive: %w", req.Timeout, ErrInvalid)
	}
	if req.Timeout > 0 {
		return req.Timeout, nil
	}
	if req.Rules.ScanTimeoutNS < 0 {
		return 0, fmt.Errorf("fileversion: the scan timeout %d is not positive: %w", req.Rules.ScanTimeoutNS, ErrInvalid)
	}
	if req.Rules.ScanTimeoutNS > 0 {
		return time.Duration(req.Rules.ScanTimeoutNS), nil
	}
	return scanDefaultTimeout, nil
}

// FullScan reads the managed root of a copy and reports what it saw.
//
// The scan runs on its own bounded context: the run that asked for it does
// not cancel it, and the timeout of the operation ends it. The scope is
// frozen before the first attempt, and every read and every stat goes
// through the seam of the package.
//
// A scan that cannot settle within its budget fails and publishes nothing.
func (w *Workspace) FullScan(ctx context.Context, seat *Seat, req ScanRequest) (ScanResult, error) {
	if seat == nil {
		return ScanResult{}, fmt.Errorf("fileversion: the scan has no seat: %w", ErrInvalid)
	}
	if !req.Occasion.Valid() {
		return ScanResult{}, fmt.Errorf("fileversion: unknown scan occasion %q: %w", req.Occasion, ErrInvalid)
	}
	timeout, err := scanTimeout(req)
	if err != nil {
		return ScanResult{}, err
	}
	scope, err := NewScanScope(w.path, req.Rules, w.neverPaths(req.Never))
	if err != nil {
		return ScanResult{}, err
	}
	base, err := w.baseEntries(ctx, req.Base)
	if err != nil {
		return ScanResult{}, err
	}
	tree, err := w.liveTreeOf()
	if err != nil {
		return ScanResult{}, err
	}
	defer tree.Close()

	runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()

	session := &scanSession{tree: tree, scope: scope, base: base, deadline: scanClock().Add(timeout)}
	files, err := session.run(runCtx)
	if err != nil {
		return ScanResult{}, err
	}
	added, modified, removed := diffScan(base, files, scope)
	return ScanResult{
		Files:    exportedFiles(files),
		Added:    added,
		Modified: modified,
		Removed:  removed,
		Window:   session.window(),
		Attempts: session.windows,
		Program:  req.Program,
		Scope:    scope,
	}, nil
}

// baseEntries reads the committed base a scan is compared against. The
// tree of a committed version is read under the project lock.
func (w *Workspace) baseEntries(ctx context.Context, base VersionRef) (map[string]Entry, error) {
	entries := map[string]Entry{}
	if base.NodeID == 0 {
		return entries, nil
	}
	manifest, err := w.store.Manifest(ctx, base.NodeID)
	if err != nil {
		return nil, fmt.Errorf("fileversion: read the base of the scan: %w", err)
	}
	for _, e := range manifest {
		entries[e.Path] = e.Entry
	}
	return entries, nil
}

// exportedFiles turns the observed files into the result the caller sees.
func exportedFiles(files map[string]scannedFile) map[string]ScannedFile {
	out := make(map[string]ScannedFile, len(files))
	for path, file := range files {
		out[path] = ScannedFile{
			Path:   file.rel,
			Mode:   file.mode,
			Size:   file.size,
			Hash:   file.hash,
			MTime:  file.mtime,
			Change: file.change,
		}
	}
	return out
}

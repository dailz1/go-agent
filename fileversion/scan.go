package fileversion

import (
	"context"
	"fmt"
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

// scanObserver is a test seam: it sees every full scan that runs.
var scanObserver func(ScanOccasion)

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
	if scanObserver != nil {
		scanObserver(req.Occasion)
	}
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

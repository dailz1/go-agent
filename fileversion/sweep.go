package fileversion

import (
	"context"
	"encoding/hex"
	"fmt"
	"path/filepath"
)

// Sweep reclaims the object files that no live version references.
//
// The call takes the project lock and then the reader gate exclusively: a
// reader that still holds the gate makes the sweep give up with ErrBusy
// instead of waiting for it.
//
// The reachability mark is completed before the first file is removed, so an
// object a live version needs is never a candidate. Only the canonical
// object files are candidates: a file whose name does not follow the naming
// grammar is left alone, and a file the mark reached is left alone. Every
// shard directory the sweep changed is synced once, and the staging
// directory of the holders that are gone is cleaned and synced.
//
// A failure in the middle of the sweep keeps the deletions that already
// happened and returns the error; the next sweep does the rest. The
// known-object table is rebuilt from the disk either way, so the byte
// accounting always matches what is on disk.
func (s *Store) Sweep(ctx context.Context) (SweepResult, error) {
	if err := ctx.Err(); err != nil {
		return SweepResult{}, err
	}
	var result SweepResult
	err := s.withProject(ctx, func() error {
		release, err := s.gateExclusiveNB()
		if err != nil {
			return err
		}
		defer release()
		marked, live, err := s.referenced(s.idx)
		if err != nil {
			return s.stop(err)
		}
		s.live = live
		if err := s.cleanTemps(); err != nil {
			return err
		}
		removed, bytes, sweepErr := s.sweepObjects(marked)
		result = SweepResult{Removed: removed, Bytes: bytes}
		known, total, err := s.inventory()
		if err != nil {
			if sweepErr == nil {
				sweepErr = err
			}
		} else {
			s.known, s.total = known, total
		}
		return sweepErr
	})
	return result, err
}

// sweepObjects removes the canonical object files the mark did not reach and
// syncs every shard directory it changed.
func (s *Store) sweepObjects(marked map[Hash]byte) (removed int, bytes int64, err error) {
	var shards []string
	seen := make(map[string]bool)
	err = s.walkObjects(func(name string, size int64) error {
		var h Hash
		if _, decodeErr := hex.Decode(h[:], []byte(name)); decodeErr != nil {
			return fmt.Errorf("sweep: decode object name %q: %w", name, decodeErr)
		}
		if _, ok := marked[h]; ok {
			return nil
		}
		shard := filepath.Join(s.root, objectsName, name[:2])
		if err := s.fs.Remove(filepath.Join(shard, name[2:])); err != nil {
			return fmt.Errorf("sweep: remove object %s: %w", name, err)
		}
		removed++
		bytes += size
		if !seen[shard] {
			seen[shard] = true
			shards = append(shards, shard)
		}
		return nil
	})
	if err != nil {
		return removed, bytes, err
	}
	for _, shard := range shards {
		if err := syncDir(s.fs, shard); err != nil {
			return removed, bytes, fmt.Errorf("sweep: sync shard %s: %w", shard, err)
		}
	}
	return removed, bytes, nil
}

package fileversion

import (
	"context"
	"encoding/hex"
)

func (s *Store) inventory() (map[Hash]int64, int64, error) {
	known := make(map[Hash]int64)
	var total int64
	err := s.walkObjects(func(name string, size int64) error {
		var h Hash
		if _, err := hex.Decode(h[:], []byte(name)); err != nil {
			return err
		}
		known[h] = size
		total += size
		return nil
	})
	return known, total, err
}

// Usage counts canonical object files, including uncollected garbage, at the
// confirmed log tail. Private staging files do not count toward admission.
//
// Total is the sum of the known-object table, Live is the reachable bytes of
// the most recent mark, Reclaimable is their difference and Quota is the
// configured limit. The report reads that cache: the mark is taken when the
// store opens and when a sweep runs, a deletion or a commit that changes the
// graph invalidates the cached figure, and the next report re-derives it from
// the current projection. Reclaimable counts the bytes a sweep would free,
// not free disk space.
func (s *Store) Usage(ctx context.Context) (Usage, error) {
	var u Usage
	err := s.withProject(ctx, func() error {
		if s.live < 0 {
			_, live, err := s.referenced(s.idx)
			if err != nil {
				return s.stop(err)
			}
			s.live = live
		}
		u = Usage{Total: s.total, Live: s.live, Reclaimable: s.total - s.live, Quota: s.info.quota}
		return nil
	})
	return u, err
}
func (s *Store) admit(added int64) error {
	// A repair may replace a larger corrupt file with a smaller valid one.
	if added < -s.total {
		return ErrInvalid
	}
	if q := s.info.quota; q >= 0 && added > q-s.total {
		return &QuotaError{Usage: s.total, Need: added, Quota: q}
	}
	return nil
}

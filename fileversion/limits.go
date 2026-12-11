package fileversion

import "context"

// SetLimits atomically replaces the repository's quota and maximum blob size.
func (s *Store) SetLimits(ctx context.Context, limits Limits) error {
	if err := validateLimits(limits.Quota, limits.MaxBlob); err != nil {
		return err
	}
	return s.withProject(ctx, func() error {
		info := s.info
		info.quota, info.maxBlob = limits.Quota, limits.MaxBlob
		if err := writeMeta(s.fs, s.root, info); err != nil {
			return err
		}
		s.info.quota, s.info.maxBlob = info.quota, info.maxBlob
		return nil
	})
}

package fileversion

import (
	"context"
	"errors"
)

func (s *Store) withProject(ctx context.Context, fn func() error) error {
	return s.underProject(ctx, func() error {
		if err := s.refresh(); err != nil {
			return err
		}
		return fn()
	})
}

// Only Lines, Node, Timeline and History may consult the last good projection.
func (s *Store) withReadIndex(ctx context.Context, fn func(*index) error) error {
	return s.underProject(ctx, func() error {
		if err := s.refresh(); err != nil && (s.idx == nil || errors.Is(err, ErrUnsupportedFormat)) {
			return err
		}
		return fn(s.idx)
	})
}

func (s *Store) underProject(ctx context.Context, fn func() error) error {
	release, err := s.lockExclusive(ctx)
	if err != nil {
		return err
	}
	defer release()
	s.projectMu.Lock()
	defer s.projectMu.Unlock()
	if err := s.checkClosed(); err != nil {
		return err
	}
	return fn()
}

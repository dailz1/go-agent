package main

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/dailz1/go-agent/codexauth"
	"github.com/dailz1/go-agent/llm/codex/auth"
)

// The command owns the lock from the first model request until its workers exit.
type lazyCodexSource struct {
	mu     sync.Mutex
	open   func() (*codexauth.FileSource, error)
	source *codexauth.FileSource
	closed bool
}

func (s *lazyCodexSource) Token(ctx context.Context) (auth.Token, error) {
	source, err := s.get(ctx)
	if err != nil {
		return auth.Token{}, err
	}
	token, err := source.Token(ctx)
	return token, withLoginHint(err)
}

func (s *lazyCodexSource) Refresh(ctx context.Context, rejected *auth.Token) (auth.Token, error) {
	source, err := s.get(ctx)
	if err != nil {
		return auth.Token{}, err
	}
	token, err := source.Refresh(ctx, rejected)
	return token, withLoginHint(err)
}

func (s *lazyCodexSource) get(ctx context.Context) (*codexauth.FileSource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.closed {
		return nil, codexauth.ErrClosed
	}
	if s.source == nil {
		source, err := s.open()
		if err != nil {
			return nil, err
		}
		if source == nil {
			return nil, withLoginHint(auth.ErrLoginRequired)
		}
		s.source = source
	}
	return s.source, nil
}

func (s *lazyCodexSource) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.source != nil {
		return s.source.Close()
	}
	return nil
}

func withLoginHint(err error) error {
	if errors.Is(err, auth.ErrLoginRequired) {
		return fmt.Errorf("%w; run writer login", err)
	}
	return err
}

package engine

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

func (e *writerEngine) Preview(ctx context.Context, slug string) (string, error) {
	dir, err := e.articleDir(slug)
	if err != nil {
		return "", err
	}
	a, err := loadArticle(dir)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if a.state.Stage == manuscript.StageDone && a.state.Review != nil {
		path := dir
		override, err := readOptional(filepath.Join(dir, "delivery"))
		if err != nil {
			return "", err
		}
		if len(override) > 0 {
			path = string(override)
		}
		raw, err := readOptional(filepath.Join(path, "article.md"))
		if err != nil {
			return "", err
		}
		if digest(raw) == a.state.Review.OutputDigest {
			return string(raw), nil
		}
	}
	var text strings.Builder
	if a.state.Approval != nil {
		for _, id := range a.state.Approval.Sections {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			credential, ok := a.state.Sections[id]
			if !ok {
				continue
			}
			raw, err := readOptional(manuscript.SectionPath(e.cfg.Root, slug, id))
			if err != nil {
				return "", err
			}
			if digest(raw) == credential.PostImageDigest {
				fmt.Fprintf(&text, "## %s\n\n%s\n\n", id, raw)
			}
		}
	}
	if text.Len() != 0 || a.state.Outline == nil {
		return text.String(), nil
	}
	raw, err := readOptional(manuscript.OutlinePath(e.cfg.Root, slug))
	if err != nil {
		return "", err
	}
	if digest(raw) != a.state.Outline.Digest {
		return "", fmt.Errorf("outline differs from its submission; run again to refresh: %w", manuscript.ErrOutlineChanged)
	}
	return string(raw), nil
}

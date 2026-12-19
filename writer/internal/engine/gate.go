package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/dailz1/go-agent/writer/internal/manuscript"
	"github.com/dailz1/go-agent/writer/internal/threadlog"
)

func (e *writerEngine) refreshOutline(a *article) (GateEvent, error) {
	raw, err := os.ReadFile(filepath.Join(a.dir, "outline.md"))
	if err != nil {
		return GateEvent{}, fmt.Errorf("read outline for refresh: %w", err)
	}
	if a.state.Outline == nil {
		return GateEvent{}, manuscript.ErrInvalidTransition
	}
	post := digest(raw)
	if a.state.Outline.Digest == post {
		return GateEvent{Outline: raw}, nil
	}
	validation, err := validateOutlineSubmission(a, raw)
	if err != nil {
		return GateEvent{}, err
	}
	if validation != nil {
		return GateEvent{}, fmt.Errorf("outline refresh: %w", validation)
	}
	id, err := manuscript.NewJobID()
	if err != nil {
		return GateEvent{}, err
	}
	// The external editor already wrote the target. Register a checked
	// no-op file commit and save the new submission in one state replace.
	a.state.ClearActiveJob()
	if err := a.state.StartJob(manuscript.Job{
		JobID: id, Stage: manuscript.StageOutlined, Role: e.cfg.Fast,
		PreImageDigest: post, PreImageExists: true, FrozenInput: jobPrefix + id + "\nmanual outline refresh",
	}); err != nil {
		return GateEvent{}, err
	}
	ledger := commitLedger{a: a}
	if err := ledger.Record(manuscript.Credential{
		JobID: id, Target: "outline.md", PreImageDigest: post, PreImageExists: true, PostImageDigest: post,
	}); err != nil {
		return GateEvent{}, err
	}
	return GateEvent{Outline: raw, Refreshed: true}, nil
}

func (e *writerEngine) Approve(ctx context.Context, slug string) (out Status, err error) {
	return e.approve(ctx, slug, "")
}

func (e *writerEngine) ApprovePreview(ctx context.Context, slug, outline string) (Status, error) {
	return e.approve(ctx, slug, digest([]byte(outline)))
}

func (e *writerEngine) approve(ctx context.Context, slug, expected string) (out Status, err error) {
	dir, err := e.articleDir(slug)
	if err != nil {
		return out, err
	}
	release, err := threadlog.LockRun(ctx, dir)
	if err != nil {
		return out, err
	}
	defer func() { err = errors.Join(err, release()) }()
	a, err := loadArticle(dir)
	if err != nil {
		return out, err
	}
	recovery, err := e.recoverRun(ctx, a)
	if err != nil {
		return out, err
	}
	if recovery.resume {
		return out, fmt.Errorf("finish the interrupted gate revision first: %w", manuscript.ErrInvalidTransition)
	}
	if expected != "" && a.state.Outline != nil && a.state.Outline.Digest != expected {
		return out, fmt.Errorf("the preview is no longer current: %w", manuscript.ErrOutlineChanged)
	}
	_, err = e.approveOutline(a)
	if err != nil {
		return out, err
	}
	return articleStatus(a.state), nil
}

func (e *writerEngine) approveOutline(a *article) ([]byte, error) {
	if a.state.Stage != manuscript.StageOutlined || a.state.Outline == nil {
		return nil, a.state.Approve("")
	}
	raw, err := os.ReadFile(filepath.Join(a.dir, "outline.md"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read submitted outline: %w: %w", manuscript.ErrOutlineChanged, err)
	}
	if err != nil {
		return nil, err
	}
	if err := a.state.Approve(digest(raw)); err != nil {
		return nil, err
	}
	book, err := manuscript.LoadBook(filepath.Join(a.dir, "evidence.json"))
	if err != nil {
		return nil, err
	}
	if _, err := parseOutline(raw, book); err != nil {
		return nil, err
	}
	if err := e.preflightFirstSection(a); err != nil {
		return nil, err
	}
	return raw, a.save()
}

func gatePreview(a *article) (GateEvent, error) {
	raw, err := os.ReadFile(filepath.Join(a.dir, "outline.md"))
	if err != nil {
		return GateEvent{}, err
	}
	book, err := manuscript.LoadBook(filepath.Join(a.dir, "evidence.json"))
	if err != nil {
		return GateEvent{}, err
	}
	if _, err := parseOutline(raw, book); err != nil {
		return GateEvent{}, err
	}
	return GateEvent{Outline: raw}, nil
}

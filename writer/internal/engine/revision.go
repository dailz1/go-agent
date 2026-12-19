package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

func (e *writerEngine) retireParkedRevision(ctx context.Context, a *article) error {
	job := a.state.ActiveJob
	control := e.kernel.controlAgent(e.controlRole(a.state), a.log)
	token, err := control.SettlementTarget(ctx, a.state.ThreadID)
	switch {
	case errors.Is(err, agent.ErrNothingToSettle):
	case err != nil:
		return err
	default:
		input, err := runInput(ctx, a.log, a.state.ThreadID, token.RunID)
		if err != nil {
			return err
		}
		if job == nil || job.FrozenInput != input {
			return fmt.Errorf("parked revision does not own open run %q: %w", token.RunID, manuscript.ErrCorruptState)
		}
		if err := settleCompleted(ctx, control, *token); err != nil {
			return err
		}
	}
	var jobID, target string
	if job != nil {
		jobID, target = job.JobID, filepath.ToSlash(filepath.Join("sections", job.SectionID+".md"))
	}
	if err := e.committer(a).ArchiveIntent(jobID, target); err != nil {
		return err
	}
	// Keep the persisted stage parked until settlement and archival are
	// durable. A restart midway simply retries the unfinished steps.
	if err := a.state.RetireRevision(); err != nil {
		return err
	}
	return a.save()
}

func parkRevisionConflict(a *article) (*ClosedEvent, error) {
	if err := parkReview(a, manuscript.ReasonFilesChanged); err != nil {
		return nil, err
	}
	return outcomeFor(a), nil
}

func writerOwnedSection(a *article, id, hash string) bool {
	rec, ok := a.state.Sections[id]
	return ok && hash != "" && hash == rec.PostImageDigest
}

func checkRevisionTargets(a *article) error {
	review, err := loadReviewRecord(a.dir)
	if err != nil {
		return err
	}
	for _, id := range a.state.Review.BatchSections {
		rec := a.state.Sections[id]
		if rec.Revision >= a.state.Review.CurrentBatch {
			continue
		}
		if _, err := revisionSection(a, id, review); err != nil {
			return err
		}
	}
	return nil
}

func revisionSection(a *article, id string, review reviewRecord) ([]byte, error) {
	expected := review.SectionDigests[id]
	if review.Round != a.state.Review.CurrentBatch || !writerOwnedSection(a, id, expected) {
		return nil, fmt.Errorf("section %q lacks a reviewed writer credential: %w", id, manuscript.ErrManualConflict)
	}
	raw, err := os.ReadFile(filepath.Join(a.dir, "sections", id+".md"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if errors.Is(err, os.ErrNotExist) || digest(raw) != expected {
		return nil, fmt.Errorf("section %q changed since review: %w", id, manuscript.ErrManualConflict)
	}
	return raw, nil
}

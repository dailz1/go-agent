package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

const outlineInstructions = `Collect sources or record explicit evidence gaps, then call submit_outline.
If web search tools are available, call one before submitting, even for an outline with evidence gaps.
Use ## questions with bullet questions, ## <stable-id> <title> for each section,
and the fields 论点:, 承接:, 证据:, 缺口: (required when evidence is empty).
证据: accepts evidence_add IDs only, comma-separated; when there is no evidence, leave 证据: empty and explain in 缺口: — never write prose into 证据:.
End with ## glossary; each optional entry is "- term | aliases | section-id | definition".
Approval belongs to the user. Do not draft sections in this job.`

func (e *writerEngine) freezeJob(ctx context.Context, a *article, spec *runSpec) error {
	id, err := manuscript.NewJobID()
	if err != nil {
		return err
	}
	job := manuscript.Job{JobID: id, Stage: a.state.Stage, Role: e.cfg.Fast}
	target := "outline.md"
	var body string
	switch job.Stage {
	case manuscript.StageResearch, manuscript.StageOutlined:
		body = "Audience: " + a.state.Reader + "\n\n" + outlineInstructions
		if a.state.Title != "" {
			body = fmt.Sprintf("Article title: %q\n\n%s", a.state.Title, body)
		}
		if job.Stage == manuscript.StageResearch && a.state.ResearchBrief != "" {
			body += "\n\nOriginal writing brief (verbatim):\n" + a.state.ResearchBrief
		}
		if spec.commentSet {
			job.OutlineComment = &spec.comment
		}
	case manuscript.StageDrafting, manuscript.StageReviewing:
		job.Role = e.cfg.Strong
		job.SectionID, body, err = e.sectionJob(a)
		if err != nil {
			return err
		}
		target = filepath.Join("sections", job.SectionID+".md")
	default:
		return manuscript.ErrInvalidTransition
	}
	firstDraft := job.Stage == manuscript.StageDrafting && len(a.state.Sections) == 0
	if e.source == e.kernel && !firstDraft {
		last, err := lastModelSelection(ctx, a)
		if err != nil {
			return err
		}
		if last.Provider != "" {
			job.Role.Provider = last.Provider
		}
		if last.Model != nil {
			job.Role.Model = *last.Model
		}
	}
	pre, err := os.ReadFile(filepath.Join(a.dir, target))
	job.PreImageExists = err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if job.Stage == manuscript.StageReviewing &&
		(!job.PreImageExists || !writerOwnedSection(a, job.SectionID, digest(pre))) {
		return manuscript.ErrManualConflict
	}
	if job.OutlineComment != nil {
		if !job.PreImageExists || a.state.Outline == nil || digest(pre) != a.state.Outline.Digest {
			return fmt.Errorf("refresh the outline before requesting changes: %w", manuscript.ErrOutlineChanged)
		}
		body += "\n\nRevise the registered outline according to the editor comment and submit the complete replacement." +
			"\n\nRegistered outline:\n" + string(pre) + "\n\nEditor comment (verbatim):\n" + *job.OutlineComment
	}
	job.PreImageDigest, job.FrozenInput = digest(pre), jobPrefix+id+"\n"+body
	if err := a.state.StartJob(job); err != nil {
		return err
	}
	if err := a.save(); err != nil {
		return err
	}
	if e.cfg.Failure != nil {
		return e.cfg.Failure.Fail(StepJobRecorded)
	}
	return nil
}

func sameOutlineComment(job *manuscript.Job, comment string) bool {
	if job.OutlineComment != nil {
		return *job.OutlineComment == comment
	}
	// Older open runs must still be matched against their persisted input.
	return job.FrozenInput == jobPrefix+job.JobID+"\n"+comment
}

func approvedBytes(a *article) ([]byte, error) {
	if a.state.Approval == nil {
		return nil, manuscript.ErrInvalidTransition
	}
	raw, err := os.ReadFile(filepath.Join(a.dir, "outline.md"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("restore the approved outline: %w", manuscript.ErrOutlineChanged)
	}
	if err != nil {
		return nil, err
	}
	if digest(raw) != a.state.Approval.Digest {
		return nil, fmt.Errorf("restore the approved outline: %w", manuscript.ErrOutlineChanged)
	}
	return raw, nil
}

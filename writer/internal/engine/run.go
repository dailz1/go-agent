package engine

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"path/filepath"
	"strings"

	"github.com/dailz1/go-agent/tool"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
	"github.com/dailz1/go-agent/writer/internal/threadlog"
)

var (
	ErrNoSubmission  = errors.New("writer: run closed without a durable submission; run again to retry")
	ErrReviewPending = errors.New("writer: cold review requires a strong model provider")
)

const StepJobRecorded = "job_recorded"

type emit func(Event, error) bool

func (e *writerEngine) Run(ctx context.Context, slug string, opts ...RunOption) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		dir, err := e.articleDir(slug)
		if err != nil {
			yield(nil, err)
			return
		}
		unlock, err := threadlog.LockRun(ctx, dir)
		if err != nil {
			yield(nil, err)
			return
		}
		gate, outcome, err := func() (_ *GateEvent, _ *ClosedEvent, err error) {
			defer func() { err = errors.Join(err, unlock()) }()
			return e.runLocked(ctx, dir, newRunSpec(opts), yield)
		}()
		if err != nil {
			yield(nil, err)
			return
		}
		if gate != nil && !yield(*gate, nil) {
			return
		}
		if outcome != nil {
			yield(*outcome, nil)
		}
	}
}

func (e *writerEngine) runLocked(
	ctx context.Context,
	dir string,
	spec *runSpec,
	yield emit,
) (*GateEvent, *ClosedEvent, error) {
	a, err := loadArticle(dir)
	if err != nil {
		return nil, nil, err
	}
	before := a.state.Stage
	recovery, err := e.recoverRun(ctx, a)
	if err != nil {
		revising := before == manuscript.StageReviewing && a.state.Review != nil && a.state.Review.CurrentBatch != 0
		if revising && errors.Is(err, manuscript.ErrManualConflict) {
			return nil, nil, errors.Join(err, parkReview(a, manuscript.ReasonFilesChanged))
		}
		return nil, nil, err
	}
	recoveredSection := recovery.credential != nil && strings.HasPrefix(recovery.credential.Target, "sections/")
	if recoveredSection {
		id := strings.TrimSuffix(filepath.Base(recovery.credential.Target), ".md")
		if !yield(SectionEvent{SectionID: id, Credential: *recovery.credential}, nil) {
			return nil, nil, nil
		}
	}
	if a.state.Stage != before && !yield(StageEvent{From: before, To: a.state.Stage, Reason: "recovered submission"}, nil) {
		return nil, nil, nil
	}
	if err := applyRunOptions(a, spec, recovery.resume); err != nil {
		return nil, nil, err
	}
	if spec.audienceSet && !yield(AudienceEvent{}, nil) {
		return nil, nil, nil
	}
	if recoveredSection {
		return nil, nil, nil
	}
	stage := a.state.Stage
	switch stage {
	case manuscript.StageDone, manuscript.StageNeedsReview, manuscript.StageReviewing:
		outcome, err := e.reviewRun(ctx, a, recovery.resume, yield)
		return nil, outcome, err
	}
	if a.state.Reader == "" {
		return nil, nil, fmt.Errorf(
			"what do your readers already know, and what should this article help them solve? confirm with --audience: %w",
			manuscript.ErrMissingAudience,
		)
	}
	if stage == manuscript.StageOutlined && !spec.commentSet && !recovery.resume {
		gate, err := e.refreshOutline(a)
		if err != nil {
			return nil, nil, err
		}
		if gate.Refreshed || !spec.auto {
			return &gate, &ClosedEvent{Outcome: OutcomeGate}, nil
		}
	}
	runResearch := stage == manuscript.StageResearch ||
		(stage == manuscript.StageOutlined && (recovery.resume || spec.commentSet) && recovery.credential == nil)
	if runResearch {
		proceed, err := e.runJob(ctx, a, spec, recovery.resume, yield)
		if !proceed || err != nil {
			return nil, nil, err
		}
	}
	if a.state.Stage == manuscript.StageOutlined {
		if !spec.auto {
			gate, err := gatePreview(a)
			gate.Revised = runResearch && spec.commentSet
			return &gate, &ClosedEvent{Outcome: OutcomeGate}, err
		}
		if _, err := e.approveOutline(a); err != nil {
			return nil, nil, err
		}
		if !yield(StageEvent{From: manuscript.StageOutlined, To: manuscript.StageDrafting, Reason: "approved"}, nil) {
			return nil, nil, nil
		}
	}
	if a.state.Stage != manuscript.StageDrafting {
		return nil, nil, nil
	}
	// One section per explicit run. Auto substitutes the single approval
	// operation, so its first drafting job starts after research has closed.
	proceed, err := e.runJob(ctx, a, spec, recovery.resume && !runResearch, yield)
	if !proceed || err != nil {
		return nil, nil, err
	}
	return nil, nil, nil
}

func applyRunOptions(a *article, spec *runSpec, resume bool) error {
	if spec.commentSet {
		if strings.TrimSpace(spec.comment) == "" {
			return errors.New("writer: outline revision comment is empty")
		}
		if a.state.Stage != manuscript.StageOutlined {
			return fmt.Errorf("outline comments require the outline gate: %w", manuscript.ErrInvalidTransition)
		}
		if job := a.state.ActiveJob; job != nil && !sameOutlineComment(job, spec.comment) {
			if resume {
				return fmt.Errorf("finish the previously frozen gate revision first: %w", manuscript.ErrInvalidTransition)
			}
			// A new explicit comment replaces a closed, unsuccessful
			// revision. While a run is open, its original input is immutable.
			a.state.ClearActiveJob()
			if err := a.save(); err != nil {
				return err
			}
		}
	}
	if spec.audienceSet {
		if err := a.state.SetReader(spec.audience); err != nil {
			return err
		}
		if err := a.save(); err != nil {
			return err
		}
	}
	if spec.outputSet {
		return a.claimOutput(spec.outputDir)
	}
	return nil
}

func (e *writerEngine) runJob(
	ctx context.Context,
	a *article,
	spec *runSpec,
	resume bool,
	yield emit,
) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	prior := a.state.Stage
	if prior == manuscript.StageDrafting || prior == manuscript.StageReviewing {
		if _, err := approvedBytes(a); err != nil {
			return false, err
		}
	}
	if a.state.ActiveJob == nil {
		if err := e.freezeJob(ctx, a, spec); err != nil {
			return false, err
		}
	}
	job := *a.state.ActiveJob
	if job.Stage != prior {
		return false, fmt.Errorf("job %q frozen for %s in %s: %w", job.JobID, job.Stage, prior, manuscript.ErrCorruptState)
	}
	if job.SectionID != "" {
		gap, err := approvedGap(a, job.SectionID)
		if err != nil {
			return false, err
		}
		if gap != "" && !yield(EvidenceGapEvent{SectionID: job.SectionID, Gap: gap}, nil) {
			return false, nil
		}
	}
	req := JobRequest{
		Slug: a.state.Slug, ThreadID: a.state.ThreadID,
		Input: job.FrozenInput, Role: job.Role, Resume: resume,
	}
	if err := e.configureJob(ctx, a, req); err != nil {
		return false, err
	}
	closed, err := e.streamJob(ctx, a, req, yield)
	if !closed || err != nil {
		return false, err
	}
	cred, ok := a.state.Commits[job.JobID]
	if !ok {
		return false, fmt.Errorf("job %q: %w", job.JobID, ErrNoSubmission)
	}
	if job.SectionID != "" && !yield(SectionEvent{SectionID: job.SectionID, Credential: cred}, nil) {
		return false, nil
	}
	if prior != a.state.Stage && !yield(StageEvent{From: prior, To: a.state.Stage, Reason: "submission committed"}, nil) {
		return false, nil
	}
	return true, nil
}

func (e *writerEngine) streamJob(
	ctx context.Context,
	a *article,
	req JobRequest,
	yield emit,
) (bool, error) {
	j := jobTools{engine: e, article: a, job: *a.state.ActiveJob, docs: &captureStore{dir: a.dir}}
	rt := jobRuntime{
		log: a.log, registry: tool.NewRegistry(),
		submitted: func() (bool, error) {
			state, err := manuscript.LoadState(filepath.Join(a.dir, "state.json"))
			if err != nil {
				return false, err
			}
			_, found := state.Commits[j.job.JobID]
			return found, nil
		},
	}
	if j.job.SectionID == "" {
		closeSearch, err := j.research(ctx, &rt)
		if err != nil {
			return false, err
		}
		defer closeSearch()
	} else if err := j.registerSection(rt.registry); err != nil {
		return false, err
	}
	for event, err := range e.source.RunJob(context.WithValue(ctx, runtimeKey{}, rt), req) {
		if err != nil {
			return false, err
		}
		switch ev := event.(type) {
		case UsageEvent:
			if !yield(ev, nil) {
				return false, nil
			}
		case SourceTextEvent:
			if !yield(PreviewEvent{Text: ev.Text}, nil) {
				return false, nil
			}
		case SourceToolEvent:
			if !yield(ToolEvent{Tool: ev.Tool, Args: ev.Args}, nil) {
				return false, nil
			}
		case SourceRunClosedEvent:
			if ev.Truncated && !j.hasCredential() {
				return false, fmt.Errorf("job %q hit the model iteration limit: %w", j.job.JobID, ErrNoSubmission)
			}
			return true, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return false, errors.New("writer: source ended without a close event")
}

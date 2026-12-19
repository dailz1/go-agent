package engine

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/store"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

const steerPrefix = "writer steering: "

func (e *writerEngine) Steer(ctx context.Context, slug, key, text string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if key == "" || text == "" {
		return "", agent.ErrEmptyInput
	}
	dir, err := e.articleDir(slug)
	if err != nil {
		return "", err
	}
	a, err := loadArticle(dir)
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(text)
	if err != nil {
		return "", err
	}
	control := e.kernel.controlAgent(e.controlRole(a.state), a.log)
	id, err := control.EnqueueInputWithID(ctx, a.state.ThreadID, key, steerPrefix+string(body))
	return string(id), err
}

func (e *writerEngine) controlRole(s *manuscript.State) manuscript.ModelRole {
	if s.ActiveJob != nil {
		return s.ActiveJob.Role
	}
	if s.Approval != nil {
		return e.cfg.Strong
	}
	return e.cfg.Fast
}

type modelSelection struct {
	Provider string
	Model    *string
}

// Config edits are allowed only through the writer's run lock. Re-reading
// the folded selection prevents repeating a switch after a crash or lost receipt.
func (e *writerEngine) configureJob(ctx context.Context, a *article, req JobRequest) error {
	if e.source != e.kernel {
		return nil
	}
	if !e.kernel.knowsProvider(req.Role.Provider) {
		return fmt.Errorf("writer provider %q: %w", req.Role.Provider, agent.ErrUnknownProvider)
	}
	last, err := lastModelSelection(ctx, a)
	if err != nil {
		return err
	}
	if last.Provider != "" && !e.kernel.knowsProvider(last.Provider) {
		return fmt.Errorf("writer provider %q: %w", last.Provider, agent.ErrUnknownProvider)
	}
	if last.Provider == req.Role.Provider && last.Model != nil && *last.Model == req.Role.Model {
		return nil
	}
	firstDraft := a.state.Stage == manuscript.StageDrafting && len(a.state.Sections) == 0
	if req.Resume || last.Provider != "" && !firstDraft {
		return fmt.Errorf("durable model differs from frozen job %q: %w", a.state.ActiveJob.JobID, manuscript.ErrCorruptState)
	}
	return agent.SetThreadConfig(ctx, a.log, req.ThreadID, agent.ConfigChange{
		Provider: &req.Role.Provider, Model: &req.Role.Model,
	})
}

func lastModelSelection(ctx context.Context, a *article) (modelSelection, error) {
	history, err := a.log.History(ctx, a.state.ThreadID, 0)
	if err != nil {
		return modelSelection{}, err
	}
	var selection modelSelection
	for _, rec := range history {
		if rec.Kind != store.KindConfigChanged {
			continue
		}
		var change struct {
			Provider *string `json:"provider"`
			Model    *string `json:"model"`
		}
		if err := json.Unmarshal(rec.Payload, &change); err != nil {
			return modelSelection{}, err
		}
		if change.Provider != nil {
			selection.Provider = *change.Provider
		}
		if change.Model != nil {
			selection.Model = change.Model
		}
	}
	return selection, nil
}

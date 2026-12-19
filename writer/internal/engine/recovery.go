package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/store"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

func digest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func readOptional(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return []byte{}, nil
	}
	return data, err
}

const jobPrefix = "writer job: "

type commitLedger struct{ a *article }

func (l commitLedger) Lookup(id string) (manuscript.Credential, bool, error) {
	cred, ok := l.a.state.Commits[id]
	return cred, ok, nil
}

func (l commitLedger) Record(cred manuscript.Credential) error {
	a := l.a
	if prior, ok := a.state.Commits[cred.JobID]; ok {
		if prior != cred {
			return manuscript.ErrJobConflict
		}
		return nil
	}
	if a.state.ActiveJob == nil || a.state.ActiveJob.JobID != cred.JobID {
		return fmt.Errorf("record commit for non-active job %q: %w", cred.JobID, manuscript.ErrInvalidTransition)
	}
	expected := jobPreImage(*a.state.ActiveJob)
	if cred.PreImageDigest != expected.Digest || cred.PreImageExists != expected.Exists {
		return manuscript.ErrTargetChanged
	}
	var err error
	if cred.Target == "outline.md" {
		var sections []string
		sections, err = l.outlineSections(cred.PostImageDigest)
		if err == nil {
			err = a.state.SubmitOutline(cred, sections)
		}
	} else {
		err = a.state.CompleteSection(cred)
	}
	if err != nil {
		return err
	}
	return a.save()
}

func jobPreImage(job manuscript.Job) manuscript.PreImage {
	// Legacy jobs omitted existence. A nonempty digest proves presence;
	// for an empty digest, do not adopt any newly observed empty file.
	return manuscript.PreImage{Digest: job.PreImageDigest, Exists: job.PreImageExists || job.PreImageDigest != digest(nil)}
}

func (l commitLedger) outlineSections(expected string) ([]string, error) {
	raw, err := os.ReadFile(filepath.Join(l.a.dir, "outline.md"))
	if err != nil {
		return nil, err
	}
	if digest(raw) != expected {
		return nil, manuscript.ErrManualConflict
	}
	book, err := manuscript.LoadBook(filepath.Join(l.a.dir, "evidence.json"))
	if err != nil {
		return nil, err
	}
	outline, err := parseOutline(raw, book)
	if err != nil {
		return nil, err
	}
	sections := make([]string, 0, len(outline.Sections))
	for _, section := range outline.Sections {
		sections = append(sections, section.ID)
	}
	return sections, nil
}

func (e *writerEngine) committer(a *article) *manuscript.Committer {
	return manuscript.NewCommitter(a.dir, commitLedger{a: a}, manuscript.WithFailureInjector(e.cfg.Failure))
}

type runRecovery struct {
	resume     bool
	credential *manuscript.Credential
}

func (e *writerEngine) recoverRun(ctx context.Context, a *article) (runRecovery, error) {
	if a.state.Stage == manuscript.StageNeedsReview && a.state.Review != nil && a.state.Review.CurrentBatch != 0 {
		// Resolve the abandoned batch before generic replay can write its
		// old output, even if the editor restored the exact pre-image.
		if err := e.retireParkedRevision(ctx, a); err != nil {
			return runRecovery{}, err
		}
	}
	recovered, err := e.committer(a).Recover()
	if err != nil {
		return runRecovery{}, err
	}
	control := e.kernel.controlAgent(e.controlRole(a.state), a.log)
	token, err := control.SettlementTarget(ctx, a.state.ThreadID)
	if errors.Is(err, agent.ErrNothingToSettle) {
		if recovered.State != manuscript.RecoveryNone {
			return runRecovery{credential: &recovered.Credential}, nil
		}
		return runRecovery{}, nil
	}
	if err != nil {
		return runRecovery{}, err
	}
	return recoverOpenRun(ctx, a, control, *token)
}

func recoverOpenRun(
	ctx context.Context,
	a *article,
	control *agent.Agent,
	token agent.SettlementToken,
) (runRecovery, error) {
	input, err := runInput(ctx, a.log, a.state.ThreadID, token.RunID)
	if err != nil {
		return runRecovery{}, err
	}
	if job := a.state.ActiveJob; job != nil && job.FrozenInput == input {
		return runRecovery{resume: true}, nil
	}
	header, _, _ := strings.Cut(input, "\n")
	jobID, marked := strings.CutPrefix(header, jobPrefix)
	cred, ok := a.state.Commits[jobID]
	if !marked || !ok {
		return runRecovery{}, fmt.Errorf("open run %q has no matching job or commit: %w", token.RunID, manuscript.ErrCorruptState)
	}
	return runRecovery{credential: &cred}, settleCompleted(ctx, control, token)
}

func runInput(ctx context.Context, log store.Store, threadID, runID string) (string, error) {
	history, err := log.History(ctx, threadID, 0)
	if err != nil {
		return "", err
	}
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Kind != store.KindRunStarted {
			continue
		}
		var started struct {
			ID    string `json:"run_id"`
			Input string `json:"input"`
		}
		if err := json.Unmarshal(history[i].Payload, &started); err != nil {
			return "", err
		}
		if started.ID == runID {
			return started.Input, nil
		}
		break
	}
	return "", fmt.Errorf("run %q does not match latest start: %w", runID, manuscript.ErrCorruptState)
}

func settleCompleted(ctx context.Context, control *agent.Agent, token agent.SettlementToken) error {
	for range 4 {
		err := control.SettleThread(ctx, token)
		if err == nil || errors.Is(err, agent.ErrNothingToSettle) {
			return nil
		}
		if !errors.Is(err, store.ErrRevisionConflict) {
			return err
		}
		next, err := control.SettlementTarget(ctx, token.ThreadID)
		if errors.Is(err, agent.ErrNothingToSettle) {
			return nil
		}
		if err != nil {
			return err
		}
		if next.RunID != token.RunID {
			return fmt.Errorf("refuse to settle a successor run: %w", agent.ErrThreadBusy)
		}
		token = *next
	}
	return fmt.Errorf("settling completed writer job: %w", agent.ErrThreadBusy)
}

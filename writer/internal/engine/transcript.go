package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/store"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

func (e *writerEngine) Transcript(ctx context.Context, slug string) ([]Turn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, err := e.articleDir(slug)
	if err != nil {
		return nil, err
	}
	a, err := loadArticle(dir)
	if err != nil {
		return nil, err
	}
	records, err := a.log.History(ctx, a.state.ThreadID, 0)
	if err != nil {
		return nil, err
	}
	artifacts, artifactErr := transcriptArtifacts(a)
	turns := []Turn{}
	brief := a.state.ResearchBrief
	if brief == "" {
		brief = a.state.Title // CLI creation stores the title as its initial request.
	}
	if brief != "" {
		turns = append(turns, Turn{Role: TurnUser, Text: brief})
	}
	turns = append(turns, Turn{Role: TurnAssistant, Text: AudienceQuestion})
	if a.state.Reader != "" {
		turns = append(turns, Turn{Role: TurnUser, Text: a.state.Reader})
	}
	// Checkpoints and history replacements serve model context; they can omit
	// earlier rounds. Walk the original records and ignore those projections.
	shown := make(map[string]bool, len(artifacts))
	var jobID string
	for _, record := range records {
		if err := ctx.Err(); err != nil {
			return turns, err
		}
		if record.Kind == store.KindRunStarted {
			jobID = ""
		}
		items, job, err := transcriptRecord(record)
		if err != nil {
			return turns, fmt.Errorf("read conversation record %d: %w", record.Seq, err)
		}
		if job != "" {
			jobID = job
		}
		turns = append(turns, items...)
		switch record.Kind {
		case store.KindRoundCommitted, store.KindRunClosed:
			for _, artifact := range artifacts {
				saved := record.Kind == store.KindRunClosed ||
					strings.Contains(string(record.Payload), "saved "+artifact.target+" for "+jobID)
				if jobID != "" && artifact.job == jobID && !shown[artifact.target] && saved {
					turns = append(turns, artifact.turn)
					shown[artifact.target] = true
				}
			}
		}
	}
	for _, artifact := range artifacts {
		if !shown[artifact.target] {
			turns = append(turns, artifact.turn)
		}
	}
	return turns, artifactErr
}

func transcriptRecord(record store.Record) ([]Turn, string, error) {
	switch record.Kind {
	case store.KindRunStarted, store.KindInputQueued:
		var payload struct {
			Input string `json:"input"`
		}
		if err := json.Unmarshal(record.Payload, &payload); err != nil {
			return nil, "", err
		}
		if record.Kind == store.KindInputQueued {
			text, wrapped := strings.CutPrefix(payload.Input, steerPrefix)
			if wrapped {
				if err := json.Unmarshal([]byte(text), &text); err != nil {
					return nil, "", err
				}
			}
			return []Turn{{Role: TurnUser, Text: text}}, "", nil
		}
		header, body, _ := strings.Cut(payload.Input, "\n")
		id, frozen := strings.CutPrefix(header, jobPrefix)
		if !frozen {
			return []Turn{{Role: TurnUser, Text: payload.Input}}, "", nil
		}
		// The manuscript prompt embeds the current outline, which can contain
		// arbitrary prose. Only outline revision jobs have this editor field.
		if strings.Contains(body, "\n\nRevise the registered outline according to the editor comment "+
			"and submit the complete replacement.\n\nRegistered outline:\n") {
			if _, comment, ok := strings.Cut(body, "\n\nEditor comment (verbatim):\n"); ok {
				return []Turn{{Role: TurnUser, Text: comment}}, id, nil
			}
		}
		// Legacy jobs used the comment itself as the complete frozen payload.
		if !strings.HasPrefix(body, "Article title: ") && !strings.HasPrefix(body, "Audience: ") &&
			!strings.HasPrefix(body, "Write only section ") && body != "manual outline refresh" {
			return []Turn{{Role: TurnUser, Text: body}}, id, nil
		}
		return nil, id, nil
	case store.KindRoundDeclared:
		turns, err := transcriptReply(record.Payload)
		return turns, "", err
	case store.KindAgentEvent:
		var event struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal(record.Payload, &event); err != nil {
			return nil, "", err
		}
		if event.Type == "done" {
			turns, err := transcriptReply(event.Payload)
			return turns, "", err
		}
	case store.KindRoundCommitted, store.KindRunCancelled:
		var payload struct {
			Results []llm.Message `json:"results"`
		}
		if err := json.Unmarshal(record.Payload, &payload); err != nil {
			return nil, "", err
		}
		turns := []Turn{}
		for _, message := range payload.Results {
			for _, block := range message.Content {
				if result, ok := block.(*llm.ToolResultBlock); ok && result.IsError {
					turns = append(turns, Turn{Role: TurnError, Text: "工具未能完成本次调用。"})
				}
			}
		}
		return turns, "", nil
	case store.KindError:
		return []Turn{{Role: TurnError, Text: "本次运行已暂停，请按 F5 继续。"}}, "", nil
	}
	return nil, "", nil
}

func transcriptReply(raw json.RawMessage) ([]Turn, error) {
	var reply struct {
		Message   llm.Message `json:"message"`
		Truncated bool        `json:"truncated"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, err
	}
	turns := []Turn{}
	if reply.Truncated {
		return turns, nil
	}
	var text strings.Builder
	flush := func() {
		if text.Len() > 0 {
			turns = append(turns, Turn{Role: TurnAssistant, Text: text.String()})
			text.Reset()
		}
	}
	for _, block := range reply.Message.Content {
		switch block := block.(type) {
		case *llm.TextBlock:
			text.WriteString(block.Text)
		case *llm.ToolUseBlock:
			flush()
			turns = append(turns, Turn{Role: TurnTool, Text: block.Name})
		}
	}
	flush()
	return turns, nil
}

type transcriptArtifact struct {
	job, target string
	turn        Turn
}

func transcriptArtifacts(a *article) ([]transcriptArtifact, error) {
	artifacts := []transcriptArtifact{}
	add := func(cred manuscript.Credential, turn Turn) error {
		raw, err := readOptional(filepath.Join(a.dir, cred.Target))
		if err != nil {
			return err
		}
		if digest(raw) != cred.PostImageDigest {
			return nil
		}
		turn.Role, turn.Text = TurnArtifact, string(raw)
		artifacts = append(artifacts, transcriptArtifact{
			job: cred.JobID, target: cred.Target,
			turn: turn,
		})
		return nil
	}
	var err error
	if outline := a.state.Outline; outline != nil {
		err = add(a.state.Commits[outline.JobID], Turn{Artifact: ArtifactOutline})
	}
	if approval := a.state.Approval; approval != nil {
		for i, id := range approval.Sections {
			if credential, ok := a.state.Sections[id]; ok {
				err = errors.Join(err, add(a.state.Commits[credential.JobID], Turn{
					Artifact: ArtifactSection, Heading: fmt.Sprintf("第 %d 节", i+1), SectionID: id,
				}))
			}
		}
	}
	review, reviewErr := loadReviewRecord(a.dir)
	if reviewErr == nil {
		artifacts = append(artifacts, transcriptArtifact{
			target: "review.json",
			turn:   Turn{Role: TurnArtifact, Artifact: ArtifactReview, Text: reviewText(review)},
		})
	} else if !errors.Is(reviewErr, os.ErrNotExist) {
		err = errors.Join(err, reviewErr)
	}
	return artifacts, err
}

func reviewText(review reviewRecord) string {
	if review.Diagnostic != "" {
		return "冷读没有给出可用结果。"
	}
	var out strings.Builder
	for _, category := range reviewCategories {
		fmt.Fprintf(&out, "%s：%d/4\n", category, review.Report.Scores[category])
	}
	for _, c := range review.Report.Comments {
		fmt.Fprintf(&out, "\n- %s（%s）：「%s」\n  修法：%s\n", c.Category, c.Severity, c.Quote, c.Fix)
		if c.Early != nil && c.Late != nil {
			fmt.Fprintf(&out, "  早段：「%s」；晚段：「%s」\n", c.Early.Quote, c.Late.Quote)
		}
	}
	return out.String()
}

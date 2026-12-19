package engine

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/skills"
	"github.com/dailz1/go-agent/tool"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

func loadWritingSkills(cfg *Config) error {
	dir := cfg.SkillsDir
	if dir == "" {
		_, file, _, _ := runtime.Caller(0)
		dir = filepath.Join(filepath.Dir(file), "..", "..", "skills")
	}
	set, err := skills.Load(dir)
	if err != nil {
		return fmt.Errorf("load writer skills (set SkillsDir if relocated): %w", err)
	}
	bodies := map[string]string{}
	for _, skill := range set.Skills() {
		bodies[skill.Name] = skill.Body
	}
	if bodies["style"] == "" || bodies["review"] == "" {
		return fmt.Errorf("writer skills at %q must include nonempty style and review bodies", dir)
	}
	style := bodies["style"]
	if extra := strings.TrimSpace(cfg.Style); extra != "" {
		style += "\n\n补充风格要求：\n" + extra
	}
	cfg.Style = style
	cfg.Rubric = bodies["review"]
	return nil
}

func (e *writerEngine) sectionJob(a *article) (string, string, error) {
	raw, err := approvedBytes(a)
	if err != nil {
		return "", "", err
	}
	book, err := manuscript.LoadBook(filepath.Join(a.dir, "evidence.json"))
	if err != nil {
		return "", "", err
	}
	outline, err := parseOutline(raw, book)
	if err != nil {
		return "", "", err
	}
	revising := a.state.Stage == manuscript.StageReviewing
	var previous strings.Builder
	for i, section := range outline.Sections {
		rec, completed := a.state.Sections[section.ID]
		target := !completed
		if revising {
			progress := a.state.Review
			target = slices.Contains(progress.BatchSections, section.ID) && rec.Revision < progress.CurrentBatch
		}
		if !target {
			if completed {
				fmt.Fprintf(&previous, "- %s: %s\n", section.Title, section.Thesis)
			}
			continue
		}
		var body strings.Builder
		fmt.Fprintf(&body, "Audience: %s\n\nStyle:\n%s\n\n", a.state.Reader, e.cfg.Style)
		fmt.Fprintf(&body, "Write only section %s (%s), without its outer heading, and call save_section.\n",
			section.ID, section.Title)
		fmt.Fprintf(&body, "Thesis: %s\nCarries: %s\nQuestions: %s\n", section.Thesis, section.Carries, outline.Questions)
		fmt.Fprintf(&body, "Prior approved section theses:\n%s", previous.String())
		if i == 0 && !revising {
			fmt.Fprintf(&body, "\nApproved outline (fixed):\n%s\n", raw)
		}
		for _, term := range outline.Glossary {
			relevant := term.DefinedIn == section.ID || strings.Contains(section.Thesis+" "+section.Carries, term.Name)
			for _, alias := range term.Aliases {
				relevant = relevant || strings.Contains(section.Thesis+" "+section.Carries, alias)
			}
			if relevant {
				fmt.Fprintf(&body, "\nTerm %s (%s), defined in %s: %s",
					term.Name, term.Aliases, term.DefinedIn, term.Definition)
			}
		}
		if section.Gap != "" {
			fmt.Fprintf(&body, "\nUnverified evidence gap (mark it explicitly as 证据缺口): %s\n", section.Gap)
		}
		for _, id := range section.Evidence {
			ev, _ := book.Get(id) // parseOutline resolved the whole whitelist.
			fmt.Fprintf(&body, "\n[e:%s] %s (%s):\n%s\n", id, ev.Source, ev.Locator, ev.Excerpt)
		}
		if revising {
			if err := appendRevision(a, section.ID, &body); err != nil {
				return "", "", err
			}
		}
		return section.ID, body.String(), nil
	}
	return "", "", fmt.Errorf("no incomplete approved section: %w", manuscript.ErrCorruptState)
}

type sectionArgs struct {
	ID       string `json:"section_id"`
	Markdown string `json:"markdown"`
}

func sectionToolInfo() tool.ToolInfo {
	return tool.ToolInfo{
		Name: "save_section", Description: "Commit the current approved section's complete Markdown.",
		Parameters: schema(map[string]tool.Property{
			"section_id": tool.Param("string", "Current approved section ID"),
			"markdown":   tool.Param("string", "Complete section Markdown"),
		}),
	}
}

func (j jobTools) registerSection(reg *tool.Registry) error {
	return reg.Register(typedTool(sectionToolInfo(), j.saveSection))
}

func (j jobTools) saveSection(_ context.Context, args sectionArgs) (*tool.ToolResult, error) {
	if args.ID == "" || args.ID != j.job.SectionID || strings.TrimSpace(args.Markdown) == "" {
		return tool.NewErrorResult("submit nonempty Markdown for active section %q", j.job.SectionID), nil
	}
	raw, err := approvedBytes(j.article)
	if err != nil {
		return nil, err
	}
	active := j.state.ActiveJob
	sectionStage := j.state.Stage == manuscript.StageDrafting || j.state.Stage == manuscript.StageReviewing
	matches := active != nil && active.JobID == j.job.JobID && active.SectionID == args.ID
	if !j.hasCredential() && (!sectionStage || !matches) {
		return tool.NewErrorResult("section has no approved active drafting job"), nil
	}
	outline, err := manuscript.Parse(raw)
	if err != nil {
		return nil, err
	}
	for _, section := range outline.Sections {
		if section.ID != args.ID {
			continue
		}
		body := []byte(args.Markdown)
		if err := manuscript.ValidateSection(args.ID, body, section.Evidence); err != nil {
			return tool.NewErrorResult("%v", err), nil
		}
		return j.commit(filepath.ToSlash(filepath.Join("sections", args.ID+".md")), body)
	}
	return nil, manuscript.ErrInvalidTransition
}

func (e *writerEngine) preflightFirstSection(a *article) error {
	if e.source != e.kernel {
		return nil
	}
	_, input, err := e.sectionJob(a)
	if err != nil {
		return err
	}
	provider, err := e.roleProvider(e.cfg.Strong.Provider)
	if err != nil {
		return err
	}
	_, err = provider.request(
		[]llm.Message{llm.SystemMessage(e.cfg.SystemPrompt), llm.UserMessage(jobPrefix + strings.Repeat("0", 36) + "\n" + input)},
		[]tool.ToolInfo{sectionToolInfo()},
		[]llm.Option{llm.WithModel(e.cfg.Strong.Model)},
	)
	return err
}

func appendRevision(a *article, id string, body *strings.Builder) error {
	round, err := loadReviewRecord(a.dir)
	if err != nil {
		return err
	}
	prior, err := revisionSection(a, id, round)
	if err != nil {
		return err
	}
	fmt.Fprintf(body, "\nCurrent text of this section only:\n%s\n\nReview fixes for this section:\n", prior)
	for _, comment := range round.Report.Comments {
		if comment.Section == id {
			fmt.Fprintf(body, "- %s | %s | %s\n", comment.Category, comment.Quote, comment.Fix)
		}
	}
	return nil
}

func approvedGap(a *article, id string) (string, error) {
	raw, err := approvedBytes(a)
	if err != nil {
		return "", err
	}
	outline, err := manuscript.Parse(raw)
	if err != nil {
		return "", err
	}
	for _, section := range outline.Sections {
		if section.ID == id {
			return section.Gap, nil
		}
	}
	return "", manuscript.ErrInvalidTransition
}

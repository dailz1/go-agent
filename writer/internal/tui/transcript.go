package tui

import (
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/dailz1/go-agent/writer/internal/engine"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

const artifactDelivery engine.ArtifactKind = "delivery"

func (m model) transcriptLines(width int) []string {
	lines := []string{}
	for i, turn := range m.turns {
		if i > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, m.turnLines(turn, width)...)
	}
	return lines
}

func (m model) turnLines(turn engine.Turn, width int) []string {
	switch turn.Role {
	case engine.TurnUser:
		return speakerLines("你：", turn.Text, width, accent)
	case engine.TurnTool:
		return []string{muted.Render(ansi.Truncate("  调用工具："+toolLabel(turn.Text), width, "…"))}
	case engine.TurnArtifact:
		const hint = " —— v 查看"
		summary := "▸ " + cleanInline(m.artifactSummary(turn))
		room := width - ansi.StringWidth(hint)
		if room < 2 {
			return []string{artifact.Render(ansi.Truncate(summary, width, "…"))}
		}
		return []string{artifact.Render(ansi.Truncate(summary, room, "…")) + muted.Render(hint)}
	case engine.TurnError:
		lines := wrap("! "+cleanInline(turn.Text), min(width, readingWidth))
		for i := range lines {
			lines[i] = danger.Render(lines[i])
		}
		return lines
	case engine.TurnAssistant:
		return speakerLines("writer：", turn.Text, width, speaker)
	default:
		const indent = "  "
		lines := wrap("· "+clean(turn.Text), min(width, readingWidth)-len(indent))
		for i := range lines {
			lines[i] = muted.Render(indent + lines[i])
		}
		return lines
	}
}

func speakerLines(label, text string, width int, style lipgloss.Style) []string {
	cells := ansi.StringWidth(label)
	rows := wrap(clean(text), min(width, readingWidth)-cells)
	for i := range rows {
		if i == 0 {
			rows[i] = style.Render(label) + rows[i]
			continue
		}
		rows[i] = strings.Repeat(" ", cells) + rows[i]
	}
	return rows
}

func (m model) artifactSummary(turn engine.Turn) string {
	switch turn.Artifact {
	case engine.ArtifactOutline:
		outline, err := manuscript.Parse([]byte(turn.Text))
		if err != nil {
			return "暂时无法显示大纲。"
		}
		return fmt.Sprintf("大纲已生成 · 共 %d 节", len(outline.Sections))
	case engine.ArtifactSection:
		if heading := strings.TrimSpace(cleanInline(turn.Heading)); heading != "" {
			return heading + "已写完"
		}
		return "章节已写完"
	case engine.ArtifactReview:
		if turn.Heading != "" {
			return turn.Heading
		}
		return reviewSummary(m.status.Review)
	case artifactDelivery:
		return "文章已交付"
	default:
		return "稿件已保存"
	}
}

func reviewSummary(progress engine.ReviewProgress) string {
	switch {
	case progress.Rounds == 0:
		return "冷读报告已生成"
	case progress.LastPass:
		return "冷读报告：通过"
	default:
		return "冷读报告：未通过"
	}
}

func (m model) transcriptPage() int { return max(1, m.height-4-composerRows(m.height)) }

func (m model) maxOffset() int {
	return max(0, len(m.transcriptLines(m.width))-m.transcriptPage())
}

func (m model) viewerPage() int { return max(1, m.height-2) }

func (m model) viewerMaxOffset() int {
	return max(0, len(m.viewerLines(m.width))-m.viewerPage())
}

func (m model) viewerBody() string {
	for i := len(m.turns) - 1; i >= 0; i-- {
		turn := m.turns[i]
		if turn.Role == engine.TurnArtifact && turn.Artifact == engine.ArtifactReview {
			report := "## 冷读报告\n" + formatDraft(turn.Text, engine.Status{})
			if m.preview == "" {
				return report
			}
			return m.preview + "\n\n" + report
		}
	}
	return m.preview
}

func (m model) viewerLines(width int) []string {
	body := m.viewerBody()
	if body == "" {
		body = "稿件保存后会显示在这里。"
	} else if m.previewTitle != "" {
		body = "## " + m.previewTitle + "\n" + body
	}
	return markdownLines(body, min(width, readingWidth))
}

func (m model) viewer(width, height int) string {
	title := "稿件"
	if name := cleanInline(m.status.Title); name != "" {
		title += " · " + name
	}
	lines := m.viewerLines(width)
	start := min(m.viewerOffset, max(0, len(lines)-m.viewerPage()))
	screen := pane(title, lines[start:], width, height-1)
	return strings.Join(append(screen, helpLine("Esc/v 对话 · PgUp/PgDn 翻页", width)), "\n")
}

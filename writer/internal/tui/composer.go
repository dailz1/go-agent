package tui

import (
	"strings"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

func newComposer() textarea.Model {
	input := textarea.New()
	input.Prompt = ""
	input.ShowLineNumbers = false
	input.CharLimit, input.MaxWidth, input.MaxHeight = 0, 0, 0
	input.KeyMap.InsertNewline.SetKeys("alt+enter")
	style := textarea.StyleState{Placeholder: muted, CursorLine: muted, Selection: lipgloss.NewStyle().Reverse(true)}
	input.SetStyles(textarea.Styles{
		Focused: style,
		Blurred: style,
		Cursor:  textarea.CursorStyle{Shape: tea.CursorBar},
	})
	input.SetVirtualCursor(false)
	input.Focus()
	return input
}

func composerRows(height int) int { return min(3, max(1, height/5)) }

func (m *model) sizeComposer() {
	m.input.SetWidth(max(1, m.width-5))
	m.input.SetHeight(composerRows(m.height))
}

func (m model) composer(width int) (string, *tea.Cursor) {
	input := m.input
	label, placeholder := m.composerCopy()
	input.Placeholder = ansi.Truncate(placeholder, input.Width(), "…")
	if input.Value() != "" {
		styles := input.Styles()
		styles.Focused.CursorLine = lipgloss.NewStyle()
		input.SetStyles(styles)
	}
	box := lipgloss.NewStyle().Width(width).Border(lipgloss.RoundedBorder()).
		BorderForeground(iris).Padding(0, 1)
	content := box.Render(input.View())
	legend := " " + label + " "
	if cells := ansi.StringWidth(legend); width >= 5+cells {
		_, boxBody, _ := strings.Cut(content, "\n")
		rule := box.GetBorderStyle()
		edge := lipgloss.NewStyle().Foreground(iris)
		content = edge.Render(rule.TopLeft+rule.Top) + accent.Render(legend) +
			edge.Render(strings.Repeat(rule.Top, width-3-cells)+rule.TopRight) + "\n" + boxBody
	}
	cursor := input.Cursor()
	if cursor != nil {
		cursor.X += 2
		cursor.Y++
	}
	return content, cursor
}

func (m model) composerCopy() (label, placeholder string) {
	switch {
	case m.running:
		return "插话", "插话将排队，下一轮生效…"
	case m.awaitingReader:
		return "读者画像", "读者知道什么、想解决什么？"
	case m.status.Stage == manuscript.StageOutlined && m.preview != "":
		return "修改意见", "输入修改意见，或 F6 批准…"
	case m.status.Slug == "":
		return "写作需求", "例如：写一篇关于 Go defer 的文章…"
	default:
		return "输入", "按底部提示操作…"
	}
}

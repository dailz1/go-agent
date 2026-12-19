package tui

import (
	"fmt"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/dailz1/go-agent/writer/internal/engine"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

func (m model) View() tea.View {
	width, height := max(1, m.width), max(1, m.height)
	if m.showDetail {
		view := tea.NewView(m.detailView(width, height))
		view.AltScreen = true
		return view
	}
	if m.picking {
		view := tea.NewView(m.picker(width, height))
		view.AltScreen = true
		return view
	}
	if height < 6 || width < 12 {
		view := tea.NewView(ansi.Truncate("终端过小", width, ""))
		view.AltScreen = true
		return view
	}
	if m.viewing {
		view := tea.NewView(m.viewer(width, height))
		view.AltScreen = true
		return view
	}
	lines := []string{}
	var footer string
	page := m.transcriptPage()
	if m.status.Slug == "" {
		lines = append(lines, bar(titleBar, " writer · 新文章", width), "想写什么？直接说。")
		if len(m.turns) != 0 {
			lines = append(lines, m.turnLines(m.turns[len(m.turns)-1], width)...)
		}
		if m.busy {
			lines = append(lines, "正在创建文章…")
			footer = "Ctrl+C 退出"
		} else {
			footer = "Enter 创建 · Esc 列表 · Ctrl+C 退出"
		}
	} else {
		lines = append(lines, m.header(width))
		body := m.transcriptLines(width)
		end := len(body) - min(m.offset, max(0, len(body)-page))
		lines = append(lines, body[max(0, end-page):end]...)
		footer = "v 稿件 · " + m.hint()
	}
	if m.status.Slug == "" && len(m.items) > 0 && len(lines) < page {
		lines = append(lines, accent.Render("最近文章（Esc 打开列表）"))
		for _, item := range m.items[:min(len(m.items), 3, page+1-len(lines))] {
			lines = append(lines, muted.Render("   "+articleName(item)+"  /  "+stageName(item.Stage)))
		}
	}
	lines = lines[:min(page+1, len(lines))]
	for len(lines) < page+1 {
		lines = append(lines, "")
	}
	for i := range lines {
		lines[i] = ansi.Truncate(lines[i], width, "…")
	}
	m.sizeComposer()
	input, cursor := m.composer(width)
	cursorY := len(lines)
	lines = append(lines, input, helpLine(footer, width))
	view := tea.NewView(strings.Join(lines, "\n"))
	view.AltScreen = true
	if cursor != nil {
		cursor.Y += cursorY
		view.Cursor = cursor
	}
	return view
}

func (m model) picker(width, height int) string {
	lines := []string{bar(titleBar, " writer · 文章列表", width)}
	switch {
	case m.busy:
		lines = append(lines, "正在读取…")
	case len(m.items) == 0:
		lines = append(lines, "还没有文章。按 Esc 返回并开始写作。")
	default:
		count := max(1, height-2)
		if len(m.turns) > 0 {
			count = max(1, count-1)
		}
		start := max(0, m.selected-count+1)
		for i, item := range m.items[start:min(len(m.items), start+count)] {
			lines = append(lines, articleRow(item, width, i+start == m.selected))
		}
	}
	if len(m.turns) > 0 {
		lines = append(lines, m.turnLines(m.turns[len(m.turns)-1], width)[0])
	}
	lines = lines[:min(len(lines), height-1)]
	for len(lines) < height-1 {
		lines = append(lines, "")
	}
	lines = append(lines, helpLine("↑↓ 选择 · Enter 打开 · F5 重载 · Esc 新建 · Ctrl+C 退出", width))
	for i, line := range lines {
		lines[i] = ansi.Truncate(line, width, "")
	}
	return strings.Join(lines, "\n")
}

func articleRow(item engine.ArticleMeta, width int, selected bool) string {
	text := articleName(item) + " · " + stageName(item.Stage)
	if selected {
		return bar(selectedRow, " ▸ "+text, width)
	}
	return muted.Render(ansi.Truncate("   "+text, width, "…"))
}

func articleName(item engine.ArticleMeta) string {
	name := cleanInline(item.Title)
	if name == "" {
		return cleanInline(item.Slug)
	}
	return name
}

func pane(title string, body []string, width, height int) []string {
	lines := []string{bar(titleBar, " "+title, width)}
	lines = append(lines, body[:min(len(body), max(0, height-1))]...)
	for len(lines) < height {
		lines = append(lines, "")
	}
	return lines[:height]
}

func (m model) header(width int) string {
	name := cleanInline(m.status.Title)
	if name == "" {
		name = "未命名文章"
	}
	stage, next := stageName(m.status.Stage), "按 F5 继续"
	switch {
	case m.running:
		next = m.spin.View() + " " + m.runLine()
		if _, section := sectionProgress(m.status); m.status.Stage == manuscript.StageDrafting && section > 0 {
			next = fmt.Sprintf("%s 第 %d/%d 节写作中", m.spin.View(), section, len(m.status.Sections))
		}
	case m.pending.action == approve && m.busy:
		next = "正在保存批准"
	case m.awaitingReader:
		next = "等你回答读者问题"
	case m.status.Stage == manuscript.StageOutlined && m.preview == "":
		next = "先按 F5 刷新"
	case m.status.Stage == manuscript.StageOutlined:
		next = "输入意见或 F6 批准"
	case m.status.Stage == manuscript.StageDrafting:
		next = "按 F5 开始或继续"
	case m.status.Stage == manuscript.StageNeedsReview:
		next = "请检查稿件"
	case m.status.Stage == manuscript.StageDone:
		next = "可翻阅交付稿"
	}
	suffix := " · " + stage + " —— " + next
	room := width - ansi.StringWidth(suffix) - 1
	if room < 5 {
		return bar(titleBar, " "+next, width)
	}
	return bar(titleBar, " "+ansi.Truncate(name, room, "…")+suffix, width)
}

func (m model) hint() string {
	switch {
	case m.sending:
		return "正在保存插话… · Ctrl+C 退出"
	case m.steering.key != "":
		return "Enter 重试插话 · Ctrl+C 退出"
	case m.running && m.pending.text != "":
		return "等待确认；可编辑后 Enter 插话 · Esc / Ctrl+C 退出"
	case m.running:
		return "Enter 插话 · PgUp/PgDn 翻页 · Esc / Ctrl+C 退出"
	case m.awaitingReader:
		return "直接回答 · Enter 确认画像 · Esc 文章列表"
	case m.status.Stage == manuscript.StageResearch && m.status.Reader == "":
		return "输入 :audience 读者知道什么、想解决什么 · Enter 保存"
	case m.status.Stage == manuscript.StageOutlined:
		if m.preview == "" {
			return "F5 刷新 · Enter 改大纲 · Esc 列表"
		}
		if m.width < 70 {
			return "F6批准 Enter改 F5刷 PgUp/PgDn Esc列表"
		}
		return "F6 批准 · Enter 修改 · F5 刷新 · PgUp/Dn 翻页 · Esc 列表"
	case m.status.Stage == manuscript.StageDone:
		return "PgUp/Dn 翻页 · F5 重审 · Esc 列表 · Ctrl+C 退出"
	default:
		return "F5 继续 · PgUp/Dn 翻页 · Esc 列表 · Ctrl+C 退出"
	}
}

func helpLine(actions string, width int) string {
	const detail = "Tab 详情"
	if width < 35 {
		return bar(keyBar, "Tab · "+actions, width)
	}
	return bar(keyBar, ansi.Truncate(actions, width-ansi.StringWidth(detail)-3, "…")+" · "+detail, width)
}

func (m model) detailLines(width int) []string {
	text := m.errorDetail
	if text == "" {
		text = m.eventDetail
	}
	if text == "" {
		text = "还没有诊断信息。"
	}
	// Details are for exact inspection, including tokens wider than the terminal.
	return strings.Split(ansi.Hardwrap(clean(text), max(1, width), true), "\n")
}

func (m model) detailMaxOffset() int {
	return max(0, len(m.detailLines(m.width))-max(1, m.height-2))
}

func (m model) detailView(width, height int) string {
	lines := m.detailLines(width)
	start := min(m.detailOffset, m.detailMaxOffset())
	title := "最近事件 · 技术详情"
	if m.errorDetail != "" {
		title = "最近错误 · 技术详情"
	}
	body := pane(title, lines[start:], width, height-1)
	footer := bar(keyBar, "Tab / Esc 关闭 · PgUp/PgDn 翻页 · Ctrl+C 退出", width)
	return strings.Join(append(body, footer), "\n")
}

func clean(text string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\t':
			return ' '
		case r != '\n' && unicode.IsControl(r):
			return -1
		default:
			return r
		}
	}, ansi.Strip(text))
}

func cleanInline(text string) string {
	return strings.ReplaceAll(clean(text), "\n", " ")
}

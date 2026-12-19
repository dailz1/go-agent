package tui

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"

	"github.com/dailz1/go-agent/writer/internal/engine"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

func formatPreview(raw string, status engine.Status) (title, body string, err error) {
	if raw == "" {
		return "预览", "", nil
	}
	if status.Stage == manuscript.StageOutlined || strings.HasPrefix(strings.TrimSpace(raw), "## questions") {
		outline, err := manuscript.Parse([]byte(raw))
		if err != nil {
			return "大纲", "", err
		}
		return fmt.Sprintf("大纲 · 共 %d 节", len(outline.Sections)), formatOutline(outline), nil
	}
	title = "已保存章节"
	if status.Stage == manuscript.StageDone {
		title = "交付稿"
	}
	return title, formatDraft(raw, status), nil
}

func formatOutline(o *manuscript.Outline) string {
	var out strings.Builder
	out.WriteString("## 文章要回答的问题\n")
	for _, question := range o.Questions {
		fmt.Fprintf(&out, "• %s\n", question)
	}
	for i, section := range o.Sections {
		fmt.Fprintf(
			&out,
			"\n## %d. %s\n论点：%s\n承接：%s\n",
			i+1,
			section.Title,
			section.Thesis,
			section.Carries,
		)
		if n := len(section.Evidence); n > 0 {
			fmt.Fprintf(&out, "证据：%d 条\n", n)
		}
		if section.Gap != "" {
			fmt.Fprintf(&out, "待补：%s\n", section.Gap)
		}
	}
	if len(o.Glossary) > 0 {
		out.WriteString("\n## 术语表\n")
		for _, term := range o.Glossary {
			name := term.Name
			if len(term.Aliases) > 0 {
				name += "（" + strings.Join(term.Aliases, "、") + "）"
			}
			fmt.Fprintf(&out, "• %s：%s\n", name, term.Definition)
		}
	}
	return clean(strings.TrimSpace(out.String()))
}

// formatDraft removes file metadata and replaces internal section IDs with
// public headings. Keep the Markdown for the width-aware renderer.
func formatDraft(raw string, status engine.Status) string {
	raw = clean(strings.ReplaceAll(raw, "\r\n", "\n"))
	if status.Stage == manuscript.StageDone {
		if body, ok := strings.CutPrefix(raw, "---\n"); ok {
			if _, body, ok := strings.Cut(body, "\n---\n"); ok {
				raw = body
			}
		}
	}
	sections := make(map[string]int, len(status.Sections))
	if status.Stage != manuscript.StageDone {
		for i, section := range status.Sections {
			if section.Completed {
				sections[section.ID] = i + 1
			}
		}
	}
	lines := []string{}
	var fence string
	for line := range strings.SplitSeq(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if fence != "" {
			if closesFence(trimmed, fence) {
				fence = ""
			}
			lines = append(lines, line)
			continue
		}
		if fence = openingFence(trimmed); fence != "" {
			lines = append(lines, line)
			continue
		}
		if id, ok := strings.CutPrefix(line, "## "); ok && sections[id] > 0 {
			lines = append(lines, fmt.Sprintf("## 第 %d 节", sections[id]))
			delete(sections, id)
			continue
		}
		lines = append(lines, line)
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func wrap(text string, width int) []string {
	width = max(1, width)
	lines := []string{}
	for paragraph := range strings.SplitSeq(text, "\n") {
		var line strings.Builder
		var cells int
		var space string
		for paragraph != "" {
			token, rest, size := wrapToken(paragraph)
			paragraph = rest
			if strings.TrimSpace(token) == "" {
				space = token
				continue
			}
			if size > width {
				// An over-wide word cannot fit intact. Mark it rather than
				// showing a misleading partial identifier.
				token, size = "…", 1
			}
			gap := ansi.StringWidth(space)
			if cells+gap+size > width && cells > 0 {
				lines = append(lines, line.String())
				line.Reset()
				cells, gap, space = 0, 0, ""
			}
			if cells == 0 && gap+size > width {
				gap, space = 0, ""
			}
			line.WriteString(space)
			line.WriteString(token)
			cells += gap + size
			space = ""
		}
		lines = append(lines, line.String())
	}
	return lines
}

// A token is a whitespace run, a CJK grapheme with its trailing punctuation,
// or an intact word (including dots, underscores and hyphens).
func wrapToken(text string) (token, rest string, cells int) {
	first, size := ansi.FirstGraphemeCluster(text, ansi.GraphemeWidth)
	r, _ := utf8.DecodeRuneInString(first)
	space, cjk := unicode.IsSpace(r), isCJK(r)
	n := len(first)
	for n < len(text) {
		r, _ := utf8.DecodeRuneInString(text[n:])
		if space != unicode.IsSpace(r) {
			break
		}
		if cjk && !strings.ContainsRune("、。，！？；：）》」』】", r) {
			break
		}
		if !space && !cjk && isCJK(r) {
			break
		}
		cluster, width := ansi.FirstGraphemeCluster(text[n:], ansi.GraphemeWidth)
		n += len(cluster)
		size += width
	}
	return text[:n], text[n:], size
}

func isCJK(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}

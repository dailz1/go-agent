package tui

import (
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// markdownLines renders the manuscript subset without exposing raw terminal
// control sequences. Wrap before adding styles so paging counts terminal rows.
func markdownLines(text string, width int) []string {
	rows := []string{}
	source := strings.Split(clean(text), "\n")
	for i := 0; i < len(source); i++ {
		line := strings.TrimSpace(source[i])
		if fence := openingFence(line); fence != "" {
			code := []string{}
			for i++; i < len(source) && !closesFence(strings.TrimSpace(source[i]), fence); i++ {
				code = append(code, source[i])
			}
			rows = append(rows, codeLines(code, width)...)
			continue
		}
		marker, body, hasBody := strings.Cut(line, " ")
		isHeading := hasBody && len(marker) <= 6 && marker != "" && strings.Trim(marker, "#") == ""
		switch {
		case isHeading:
			if len(rows) > 0 && rows[len(rows)-1] != "" {
				rows = append(rows, "")
			}
			rows = append(rows, markdownProse(body, "", width, accent)...)
		case strings.HasPrefix(line, ">"):
			rows = append(rows, markdownProse(strings.TrimSpace(line[1:]), "│ ", width, muted)...)
		case hasBody && unorderedBullet(marker):
			rows = append(rows, markdownProse(body, "• ", width, lipgloss.NewStyle())...)
		case hasBody && orderedBullet(marker):
			rows = append(rows, markdownProse(body, marker+" ", width, lipgloss.NewStyle())...)
		default:
			rows = append(rows, markdownProse(line, "", width, lipgloss.NewStyle())...)
		}
	}
	return rows
}

func openingFence(line string) string {
	if !strings.HasPrefix(line, "```") && !strings.HasPrefix(line, "~~~") {
		return ""
	}
	return line[:len(line)-len(strings.TrimLeft(line, line[:1]))]
}

func closesFence(line, fence string) bool {
	return len(line) >= len(fence) && strings.Trim(line, fence[:1]) == ""
}

func unorderedBullet(marker string) bool {
	switch marker {
	case "-", "*", "+", "•":
		return true
	default:
		return false
	}
}

func orderedBullet(marker string) bool {
	if len(marker) < 2 {
		return false
	}
	switch marker[len(marker)-1] {
	case '.', ')':
		return strings.Trim(marker[:len(marker)-1], "0123456789") == ""
	default:
		return false
	}
}

func markdownProse(text, prefix string, width int, style lipgloss.Style) []string {
	prefix = ansi.Truncate(prefix, max(0, width-1), "")
	codeStyle := lipgloss.NewStyle().Foreground(paper).Background(ink)
	// Pair backticks before wrapping; the slim box glyphs still separate
	// inline code when terminal colors are disabled.
	parts := strings.Split(text, "`")
	var body strings.Builder
	for i := range len(parts) / 2 {
		body.WriteString(parts[2*i])
		body.WriteString("⟦" + parts[2*i+1] + "⟧")
	}
	if len(parts)%2 == 0 {
		body.WriteByte('`')
	}
	body.WriteString(parts[len(parts)-1])
	rows := wrap(body.String(), width-ansi.StringWidth(prefix))
	var inCode bool
	for i, row := range rows {
		var rendered strings.Builder
		rendered.WriteString(artifact.Render(prefix))
		for row != "" {
			if inCode {
				code, rest, closed := strings.Cut(row, "⟧")
				if closed {
					code += "⟧"
				}
				rendered.WriteString(codeStyle.Render(code))
				row, inCode = rest, !closed
				continue
			}
			prose, rest, opened := strings.Cut(row, "⟦")
			rendered.WriteString(style.Render(prose))
			if opened {
				rendered.WriteString(codeStyle.Render("⟦"))
			}
			row, inCode = rest, opened
		}
		rows[i] = rendered.String()
		if i == 0 && !strings.HasPrefix(prefix, "│") {
			prefix = strings.Repeat(" ", ansi.StringWidth(prefix))
		}
	}
	return rows
}

func codeLines(code []string, width int) []string {
	if width < 6 {
		return strings.Split(ansi.Hardwrap(strings.Join(code, "\n"), width, true), "\n")
	}
	style := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).
		BorderForeground(slate).Background(ink).Foreground(paper).Padding(0, 1)
	rendered := style.Render(ansi.Hardwrap(strings.Join(code, "\n"), width-style.GetHorizontalFrameSize(), true))
	return strings.Split(rendered, "\n")
}

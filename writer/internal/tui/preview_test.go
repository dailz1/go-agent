package tui

import (
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/dailz1/go-agent/writer/internal/engine"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

func TestModelViewerRendersMarkdown(t *testing.T) {
	t.Parallel()
	m := newModel(&workers{})
	m.status = engine.Status{Slug: "defer", Title: "关于 Go 的 defer 机制", Stage: manuscript.StageDone}
	m.setPreview("# 后进先出\n\n- 调用 `defer`\n> 顺序很重要\n\n```go\n  defer close(done)\n  // 中文\n```\n")
	next, _ := m.Update(tea.KeyPressMsg{Code: 'v', Text: "v"})
	screen := next.View().Content
	if !strings.Contains(screen, accent.Render("后进先出")) || strings.Contains(screen, "```") {
		t.Fatalf("heading or fence was not formatted: %q", screen)
	}
	plain := ansi.Strip(screen)
	for _, want := range []string{
		"稿件 · 关于 Go 的 defer 机制", "• 调用 ⟦defer⟧", "│ 顺序很重要", "╭─",
		"│   defer close(done)", "│   // 中文", "─╯", "Esc/v 对话",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("viewer missing %q:\n%s", want, plain)
		}
	}
}

func TestWrapKeepsIdentifiersIntact(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, text string
		width      int
		want       []string
	}{
		{
			name: "CJK adjacent to dotted identifier", text: "先解释runtime.Goexit再继续", width: 15,
			want: []string{"先解释", "runtime.Goexit", "再继续"},
		},
		{
			name: "identifier fits across the whole line", text: "先讲 runtime.Goexit", width: 14,
			want: []string{"先讲", "runtime.Goexit"},
		},
		{
			name: "identifier wider than pane", text: "调用 runtime.Goexit 即可", width: 8,
			want: []string{"调用 …", "即可"},
		},
		{
			name: "CJK closing punctuation stays attached", text: "甲乙，丙", width: 4,
			want: []string{"甲", "乙，", "丙"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := wrap(tt.text, tt.width)
			if !slices.Equal(got, tt.want) {
				t.Errorf("wrap() = %q, want %q", got, tt.want)
			}
			for _, line := range got {
				if cells := ansi.StringWidth(line); cells > tt.width {
					t.Errorf("%q spans %d cells, exceeds %d", line, cells, tt.width)
				}
			}
		})
	}
}

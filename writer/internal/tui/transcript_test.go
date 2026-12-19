package tui

import (
	"bytes"
	"strings"
	"testing"

	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"

	"github.com/dailz1/go-agent/writer/internal/engine"
)

func TestTranscriptSpeakerStylesAndNoColor(t *testing.T) {
	t.Parallel()
	m := newModel(&workers{})
	m.height = 30
	m.status.Slug = "defer"
	m.turns = []engine.Turn{
		{Role: engine.TurnUser, Text: "请举例。"},
		{Text: "已创建文章：退出与清理"},
		{Role: engine.TurnAssistant, Text: engine.AudienceQuestion},
		{Text: "正在研究资料"},
		{Role: engine.TurnTool, Text: "evidence_list"},
		{Text: "插话已入队。"},
		{Text: "正在写第 3 节"},
		{Role: engine.TurnError, Text: "本次运行已暂停。"},
		{Role: engine.TurnArtifact, Artifact: artifactDelivery},
	}
	view := m.View().Content
	for _, styled := range []string{
		accent.Render("你："),
		speaker.Render("writer："),
		muted.Render("  · 已创建文章：退出与清理"),
		muted.Render("  · 正在研究资料"),
		muted.Render("  调用工具：列出已有证据"),
		muted.Render("  · 插话已入队。"),
		muted.Render("  · 正在写第 3 节"),
		danger.Render("! 本次运行已暂停。"),
		artifact.Render("▸ 文章已交付"),
	} {
		if styled == ansi.Strip(styled) || !strings.Contains(view, styled) {
			t.Errorf("missing styled turn %q", styled)
		}
	}
	const transcript = "你：请举例。\n\n  · 已创建文章：退出与清理\n\nwriter：" +
		"读者已经知道什么？这篇文章要帮他们解决什么问题？\n\n" +
		"  · 正在研究资料\n\n  调用工具：列出已有证据\n\n  · 插话已入队。\n\n  · 正在写第 3 节\n\n" +
		"! 本次运行已暂停。\n\n▸ 文章已交付 —— v 查看"
	for _, tc := range []struct {
		name  string
		env   []string
		color bool
	}{
		{name: "color terminal", env: []string{"TERM=xterm-256color", "TTY_FORCE=1"}, color: true},
		{name: "NO_COLOR terminal", env: []string{"TERM=xterm-256color", "TTY_FORCE=1", "NO_COLOR=1"}},
		{name: "plain output", env: []string{"TERM=dumb"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			w := colorprofile.NewWriter(&buf, tc.env)
			if _, err := w.WriteString(view); err != nil {
				t.Fatal(err)
			}
			got := buf.String()
			if hasColor := strings.Contains(got, "38;5;"); hasColor != tc.color {
				t.Fatalf("foreground color present = %t, want %t: %q", hasColor, tc.color, got)
			}
			if !tc.color && strings.Contains(got, "48;5;") {
				t.Fatalf("background color leaked through %s: %q", tc.name, got)
			}
			plain := ansi.Strip(got)
			if !strings.Contains(plain, transcript) {
				t.Fatalf("speakers or separators not visible: %q", plain)
			}
			for _, obsolete := range []string{"系统", "助手："} {
				if strings.Contains(plain, obsolete) {
					t.Errorf("unexpected speaker %q in:\n%s", obsolete, plain)
				}
			}
			for line := range strings.SplitSeq(plain, "\n") {
				if strings.ContainsAny(line, "╭│╰") && ansi.StringWidth(line) != m.width {
					t.Errorf("misaligned composer border: %q", line)
				}
			}
		})
	}
}

func TestTranscriptArtifactsCollapseToOneLine(t *testing.T) {
	t.Parallel()
	const body = "正文首行\n" + "正文末行"
	for _, tt := range []struct {
		name, heading, text, want string
		kind                      engine.ArtifactKind
		review                    engine.ReviewProgress
	}{
		{
			name: "outline", kind: engine.ArtifactOutline, text: outlineFixture,
			want: "大纲已生成 · 共 1 节 —— v 查看",
		},
		{
			name: "section", kind: engine.ArtifactSection, text: body, heading: "第 2 节",
			want: "第 2 节已写完 —— v 查看",
		},
		{
			name: "passed review", kind: engine.ArtifactReview, text: body,
			review: engine.ReviewProgress{Rounds: 1, LastPass: true}, want: "冷读报告：通过 —— v 查看",
		},
		{
			name: "failed review", kind: engine.ArtifactReview, text: body,
			review: engine.ReviewProgress{Rounds: 2}, want: "冷读报告：未通过 —— v 查看",
		},
		{
			name: "delivered", kind: artifactDelivery, text: body, want: "文章已交付 —— v 查看",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m := model{
				status: engine.Status{Review: tt.review},
				turns: []engine.Turn{
					{Role: engine.TurnArtifact, Artifact: tt.kind, Heading: tt.heading, Text: tt.text},
				},
			}
			// Color boundaries must not change the one-line summary contract.
			if got := m.transcriptLines(80); len(got) != 1 || ansi.Strip(got[0]) != "▸ "+tt.want {
				t.Errorf("transcript = %q, want one summary line %q", got, tt.want)
			}
			const narrow = 20
			lines := m.transcriptLines(narrow)
			if len(lines) != 1 || ansi.StringWidth(lines[0]) > narrow || !strings.HasSuffix(ansi.Strip(lines[0]), "v 查看") {
				t.Errorf("narrow transcript = %q, want one fitting line with viewer hint", lines)
			}
		})
	}
}

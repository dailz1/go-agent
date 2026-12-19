package tui

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/dailz1/go-agent/writer/internal/engine"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

func TestModelEntrySubmit(t *testing.T) {
	t.Parallel()
	const brief = "写一篇数据库锁等待的博客，先给排查步骤"
	for _, tc := range []struct {
		name, text string
		busy, send bool
	}{
		{name: "submit full brief", text: brief, send: true},
		{name: "ignore blank", text: " \t "},
		{name: "do not submit twice while creating", text: brief, busy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := newModel(&workers{})
			if !m.input.Focused() || m.View().Cursor == nil || m.picking {
				t.Fatal("startup did not focus the conversation input")
			}
			m.busy = tc.busy
			m.input.SetValue(tc.text)
			next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			got := next.(model)
			if (cmd != nil) != tc.send {
				t.Fatalf("submitted = %t; want %t", cmd != nil, tc.send)
			}
			if tc.send && (got.pending.action != createArticle || got.pending.text != tc.text) {
				t.Errorf("creation request = %+v; want original brief %q", got.pending, tc.text)
			}
			if tc.send && got.input.Value() != tc.text {
				t.Error("brief cleared before the article was created")
			}
		})
	}
}

func TestModelEntryPicker(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		historyKey rune
		key        rune
		wantAction action
		wantSlug   string
	}{
		{name: "select the most recent article", key: tea.KeyEnter, wantAction: openArticle, wantSlug: "newest"},
		{
			name: "select another article", historyKey: tea.KeyDown, key: tea.KeyEnter,
			wantAction: openArticle, wantSlug: "older",
		},
		{name: "return to focused new conversation", key: tea.KeyEscape},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := newModel(&workers{})
			items := []engine.ArticleMeta{{Slug: "newest"}, {Slug: "older"}}
			next, _ := m.Update(result{request: request{action: loadRecents}, items: items})
			m = next.(model)
			if !strings.Contains(m.View().Content, "newest") {
				t.Fatal("startup does not show recent articles")
			}
			next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
			m = next.(model)
			if cmd == nil || m.pending.action != listArticles || !m.picking || m.input.Focused() {
				t.Fatal("Esc did not open the full picker")
			}
			next, _ = m.Update(result{request: m.pending, items: items})
			m = next.(model)
			if tc.historyKey != 0 {
				next, _ = m.Update(tea.KeyPressMsg{Code: tc.historyKey})
				m = next.(model)
			}
			next, cmd = m.Update(tea.KeyPressMsg{Code: tc.key})
			m = next.(model)
			if tc.wantSlug == "" {
				if m.picking || !m.input.Focused() {
					t.Error("Esc did not return to the focused conversation")
				}
				return
			}
			if cmd == nil || m.pending.action != tc.wantAction || m.pending.slug != tc.wantSlug {
				t.Errorf("opening request = %+v; want article %q", m.pending, tc.wantSlug)
			}
		})
	}
}

func TestModelCreationReceipt(t *testing.T) {
	t.Parallel()
	const brief = "写一篇关于 Go 的博客"
	for _, tc := range []struct {
		name, input, wantInput string
		err                    error
	}{
		{name: "success starts research", input: brief},
		{name: "success preserves later edits", input: "下一句", wantInput: "下一句"},
		{name: "failure leaves brief available for retry", input: brief, wantInput: brief, err: errors.New("disk full")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := newModel(&workers{})
			m.input.SetValue(tc.input)
			m.pending = request{action: createArticle, text: brief, input: brief}
			m.busy = true
			msg := result{request: m.pending, err: tc.err}
			if tc.err == nil {
				msg.status = engine.Status{Slug: "example", Title: "关于 Go", Stage: manuscript.StageResearch}
			}
			next, cmd := m.Update(msg)
			got := next.(model)
			if got.input.Value() != tc.wantInput || (cmd != nil) != (tc.err == nil) {
				t.Fatalf("input/start = %q/%t; want %q/%t", got.input.Value(), cmd != nil, tc.wantInput, tc.err == nil)
			}
			if tc.err != nil {
				return
			}
			if got.pending.action != advance || got.pending.slug != msg.status.Slug || !got.running {
				t.Fatalf("created article did not start: %+v", got.pending)
			}
			if !strings.Contains(got.View().Content, "已创建文章") {
				t.Error("creation receipt missing from conversation")
			}
		})
	}
}

func TestModelTextareaAltEnterThenSubmit(t *testing.T) {
	t.Parallel()
	m := newModel(&workers{})
	m.status = engine.Status{Slug: "defer", Stage: manuscript.StageOutlined}
	m.setPreview(outlineFixture)
	if !strings.Contains(ansi.Strip(m.View().Content), "输入修改意见，或 F6 批准…") {
		t.Fatal("outline composer does not show its placeholder")
	}
	first, _ := m.Update(tea.KeyPressMsg{Code: '先', Text: "先举例"})
	next, cmd := first.Update(tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModAlt})
	if cmd != nil || next.(model).input.Value() != "先举例\n" {
		t.Fatal("Alt+Enter must insert a newline without submitting")
	}
	next, _ = next.Update(tea.KeyPressMsg{Code: '再', Text: "再解释"})
	view := next.View()
	if view.Cursor == nil || view.Cursor.X != 8 || view.Cursor.Y != m.height-4 {
		t.Fatalf("cursor not after second CJK line: %+v", view.Cursor)
	}
	next, cmd = next.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	got := next.(model)
	if cmd == nil || got.pending.action != revise || got.pending.text != "先举例\n再解释" ||
		got.input.Value() != got.pending.text {
		t.Fatalf("Enter must submit both lines and retain input until its receipt: %+v", got.pending)
	}
}

func TestModelBusyHeaderSpinner(t *testing.T) {
	t.Parallel()
	m := newModel(&workers{})
	m.status = engine.Status{Slug: "defer", Title: "关于 Go 的 defer 机制", Stage: manuscript.StageResearch}
	started, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyF5})
	if cmd == nil {
		t.Fatal("F5 did not schedule the run")
	}
	tick := started.(model).spin.Tick()
	before, _, _ := strings.Cut(ansi.Strip(started.View().Content), "\n")
	next, cmd := started.Update(tick)
	after, _, _ := strings.Cut(ansi.Strip(next.View().Content), "\n")
	if cmd == nil || before == after || !strings.Contains(after, "关于 Go 的 defer 机制 · 资料研究") ||
		!strings.Contains(after, "正在研究资料") ||
		!strings.Contains(ansi.Strip(next.View().Content), "插话将排队，下一轮生效…") {
		t.Fatalf("busy header or composer missing after tick: %q", after)
	}
	next, _ = next.Update(result{request: request{action: advance}, status: m.status})
	next, cmd = next.Update(tick)
	if cmd != nil {
		t.Fatal("a late tick must not restart the animation after the run")
	}
	settled, _, _ := strings.Cut(next.View().Content, "\n")
	if strings.Contains(settled, "正在研究资料") {
		t.Fatal("the settled header still indicates a run")
	}
	resumed, _ := next.Update(tea.KeyPressMsg{Code: tea.KeyF5})
	_, cmd = resumed.Update(tick.(spinner.TickMsg))
	if cmd != nil {
		t.Fatal("a stale tick must not animate a later run")
	}
}

func TestModelAudienceAnswer(t *testing.T) {
	t.Parallel()
	const profile = "会写 SQL 的后端新人"
	for _, tc := range []struct {
		name, input, beforeReceipt, afterReceipt string
		submit                                   bool
	}{
		{name: "plain answer", input: profile, submit: true},
		{name: "explicit command", input: ":audience " + profile, submit: true},
		{name: "preserve edited input", input: profile, beforeReceipt: "下一句", afterReceipt: "下一句", submit: true},
		{name: "reject empty command", input: ":audience "},
		{name: "reject blank answer", input: "  "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := newModel(&workers{})
			m.status = engine.Status{Slug: "example", Stage: manuscript.StageResearch}
			waiting, _ := m.Update(result{
				request: request{action: advance, slug: "example"},
				status:  m.status,
				err:     fmt.Errorf("confirm with --audience: %w", manuscript.ErrMissingAudience),
			})
			m = waiting.(model)
			if view := m.View().Content; !strings.Contains(view, audienceQuestion) || strings.Contains(view, "--audience") {
				t.Fatal("missing-reader result did not display the conversational question")
			}
			m.input.SetValue(tc.input)
			next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			got := next.(model)
			if (cmd != nil) != tc.submit || got.input.Value() != tc.input {
				t.Fatalf("submit/input = %t/%q; want %t/%q", cmd != nil, got.input.Value(), tc.submit, tc.input)
			}
			if !tc.submit {
				return
			}
			if got.pending.action != confirmReader || got.pending.text != profile || got.pending.slug != "example" {
				t.Fatalf("confirmation request = %+v; want answer %q for example", got.pending, profile)
			}
			if tc.beforeReceipt != "" {
				got.input.SetValue(tc.beforeReceipt)
			}
			next, _ = got.Update(activity{event: engine.AudienceEvent{}})
			if got := next.(model); got.input.Value() != tc.afterReceipt {
				t.Errorf("input after durable receipt = %q; want %q", got.input.Value(), tc.afterReceipt)
			}
		})
	}
}

func TestModelEnterRoutesByRunState(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, text, wantText string
		stage                manuscript.Stage
		running              bool
		want                 action
		submitted            bool
	}{
		{
			name: "outline discussion cannot approve", text: "我批准；先改第二节", wantText: "我批准；先改第二节",
			stage: manuscript.StageOutlined, want: revise, submitted: true,
		},
		{
			name: "same input during active run steers", text: "我批准；先改第二节", wantText: "我批准；先改第二节",
			stage: manuscript.StageOutlined, running: true, want: steer, submitted: true,
		},
		{
			name: "reader profile must be explicit", text: ":audience 后端新人", wantText: "后端新人",
			stage: manuscript.StageResearch, want: confirmReader, submitted: true,
		},
		{name: "unconfirmed profile stays in box", text: "后端新人", stage: manuscript.StageResearch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := newModel(&workers{})
			m.status = engine.Status{Slug: "example", Stage: tc.stage}
			m.busy, m.running = tc.running, tc.running
			m.input.SetValue(tc.text)
			next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			got := next.(model)
			if (cmd != nil) != tc.submitted {
				t.Fatalf("submitted = %t; want %t", cmd != nil, tc.submitted)
			}
			req := got.pending
			if tc.want == steer {
				req = got.steering
				if req.key == "" {
					t.Error("steering did not carry an idempotency key")
				}
			}
			if tc.submitted && (req.action != tc.want || req.text != tc.wantText || req.slug != "example") {
				t.Errorf("request = %+v; want action %v and text %q", req, tc.want, tc.wantText)
			}
			if got.input.Value() != tc.text {
				t.Errorf("input cleared before confirmation: %q", got.input.Value())
			}
		})
	}
}

func TestModelInputClearsOnlyForItsDurableReceipt(t *testing.T) {
	t.Parallel()
	const original = "重新安排章节"
	const edited = "新的插话"
	const key = "stable-key"
	for _, tc := range []struct {
		name   string
		input  string
		msg    tea.Msg
		wanted string
		retry  bool
	}{
		{
			name: "tool request does not commit", input: original, wanted: original,
			msg: activity{event: engine.ToolEvent{Tool: "submit_outline"}},
		},
		{
			name: "gate revision receipt clears matching comment", input: original,
			msg: activity{event: engine.GateEvent{Outline: []byte("大纲"), Revised: true}},
		},
		{
			name: "gate receipt preserves next input", input: edited, wanted: edited,
			msg: activity{event: engine.GateEvent{Outline: []byte("大纲"), Revised: true}},
		},
		{
			name: "unrelated recovered outline does not acknowledge comment", input: original, wanted: original,
			msg: activity{event: engine.GateEvent{Outline: []byte("大纲")}},
		},
		{
			name: "failed steer keeps input and key", input: edited, wanted: edited, retry: true,
			msg: result{request: request{action: steer, key: key}, err: errors.New("no receipt")},
		},
		{
			name:  "durable steering receipt clears input",
			input: edited, msg: result{request: request{action: steer, key: key}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := newModel(&workers{})
			m.status = engine.Status{Slug: "example", Stage: manuscript.StageOutlined}
			m.pending = request{action: revise, text: original}
			if _, isResult := tc.msg.(result); isResult {
				m.steering, m.sending = request{action: steer, key: key, text: tc.input}, true
			}
			m.input.SetValue(tc.input)
			next, _ := m.Update(tc.msg)
			got := next.(model)
			if got.input.Value() != tc.wanted || (got.steering.key != "") != tc.retry {
				t.Fatalf("input/key = %q/%q, want input %q and retry=%t",
					got.input.Value(), got.steering.key, tc.wanted, tc.retry)
			}
			if tc.retry && got.steering.key != key {
				t.Fatalf("steering key changed: %q", got.steering.key)
			}
		})
	}
}

const outlineFixture = `## questions
- 为什么要理解 runtime.Goexit？

## hidden-key 退出边界
论点: 先建立语义模型，再看退出行为。
承接: 回答退出时会发生什么。
证据:
缺口: 还需要一个可运行示例。

## glossary
- runtime.Goexit | Goexit | hidden-key | 结束当前 goroutine。
`

func TestModelGateRendersOutlineAndApprovesOriginalBytes(t *testing.T) {
	t.Parallel()
	m := newModel(&workers{})
	m.width = 110
	m.status = engine.Status{Slug: "article", Title: "退出与清理"}
	raw := strings.ReplaceAll(outlineFixture, "\n", "\r\n")
	next, _ := m.Update(activity{event: engine.GateEvent{Outline: []byte(raw)}})
	m = next.(model)
	page := ansi.Strip(m.View().Content) // Artifact label and hint are styled separately.
	for _, want := range []string{"退出与清理", "大纲已生成 · 共 1 节 —— v 查看", "F6 批准"} {
		if !strings.Contains(page, want) {
			t.Errorf("conversation missing %q:\n%s", want, page)
		}
	}
	viewer, _ := m.Update(tea.KeyPressMsg{Code: 'v', Text: "v"})
	for _, detail := range []string{
		"大纲 · 共 1 节", "文章要回答的问题", "1. 退出边界", "论点：先建立",
		"承接：回答", "待补：还需要", "术语表", "runtime.Goexit",
	} {
		if strings.Contains(page, detail) || !strings.Contains(viewer.View().Content, detail) {
			t.Errorf("outline detail %q should appear only in the viewer", detail)
		}
	}
	for _, syntax := range []string{"##", "hidden-key", "证据:", "证据：", "缺口:"} {
		if strings.Contains(page, syntax) || strings.Contains(viewer.View().Content, syntax) {
			t.Errorf("outline exposed file syntax %q", syntax)
		}
	}
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyF6})
	if cmd == nil || next.(model).pending.text != raw {
		t.Fatal("approval did not carry the exact preview artifact, including CRLF")
	}
}

func TestModelReopenedArticleShowsTranscript(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status engine.Status
		want   []string
	}{
		{
			name:   "awaiting outline approval",
			status: engine.Status{Stage: manuscript.StageOutlined, Reader: "Go 初学者"},
			want: []string{
				"你：写一篇关于 Go 的博客", "我先解释退出边界。", "大纲已生成 · 共 1 节 —— v 查看", "F6 批准",
			},
		},
		{
			name: "partially drafted and reviewed",
			status: engine.Status{
				Stage: manuscript.StageReviewing, Reader: "Go 初学者", Approved: true,
				Sections: []engine.SectionProgress{
					{ID: "hidden-key", Completed: true}, {ID: "hidden-key-two"},
				},
				Review: engine.ReviewProgress{Rounds: 1, LastPass: true},
			},
			want: []string{"你：Go 初学者", "你：先给例子", "调用工具：提交大纲", "第 1 节已写完 —— v 查看", "冷读审校"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m := newModel(&workers{})
			m.width = 110
			status := tt.status
			status.Slug, status.Title, status.ThreadID = "article", "退出与清理", "art-machine-id"
			turns := []engine.Turn{
				{Role: engine.TurnUser, Text: "写一篇关于 Go 的博客"},
				{Role: engine.TurnAssistant, Text: audienceQuestion},
				{Role: engine.TurnUser, Text: status.Reader},
				{Role: engine.TurnUser, Text: "先给例子"},
				{Role: engine.TurnAssistant, Text: "我先解释退出边界。"},
				{Role: engine.TurnTool, Text: "submit_outline"},
				{Role: engine.TurnArtifact, Artifact: engine.ArtifactOutline, Text: outlineFixture},
			}
			if status.Approved {
				turns = append(turns, engine.Turn{
					Role: engine.TurnArtifact, Artifact: engine.ArtifactSection, Heading: "第 1 节", Text: "示例。",
				})
			}
			m.height = 32
			next, _ := m.Update(result{
				request: request{action: openArticle}, status: status, preview: outlineFixture, turns: turns,
			})
			screen := ansi.Strip(next.View().Content) // Speaker labels and artifact hints are styled separately.
			for _, want := range tt.want {
				if !strings.Contains(screen, want) {
					t.Errorf("reopened article missing %q:\n%s", want, screen)
				}
			}
			if strings.Contains(screen, status.ThreadID) || strings.Contains(screen, "hidden-key") {
				t.Error("reopened article exposed internal identifiers")
			}
		})
	}
}

func TestModelOpenLandsOnConversationTail(t *testing.T) {
	t.Parallel()
	const first = "最早的消息"
	outline := strings.Replace(
		outlineFixture,
		"先建立语义模型，再看退出行为。",
		strings.Repeat("先建立语义模型，再看退出行为。", 40),
		1,
	)
	m := newModel(&workers{})
	m.width, m.height, m.picking = 80, 13, true // Fit four separated turns above the composer.
	m.items = []engine.ArticleMeta{{Slug: "article"}}
	opening, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	next, _ := opening.Update(result{
		request: request{action: openArticle},
		status:  engine.Status{Slug: "article", Title: "退出与清理", Stage: manuscript.StageOutlined, Reader: "Go 初学者"},
		preview: outline,
		turns: []engine.Turn{
			{Role: engine.TurnUser, Text: first},
			{Role: engine.TurnAssistant, Text: "先确定读者。"},
			{Role: engine.TurnUser, Text: "先给例子"},
			{Role: engine.TurnAssistant, Text: "我先解释退出边界。"},
			{Role: engine.TurnTool, Text: "submit_outline"},
			{Role: engine.TurnArtifact, Artifact: engine.ArtifactOutline, Text: outline},
		},
	})
	tail := ansi.Strip(next.View().Content)
	for _, want := range []string{
		"大纲已就绪 —— 输入意见或 F6 批准",
		"你：先给例子\n\nwriter：我先解释退出边界。\n\n  调用工具：提交大纲\n\n▸ 大纲已生成 · 共 1 节 —— v 查看",
	} {
		if !strings.Contains(tail, want) {
			t.Errorf("opening did not show %q:\n%s", want, tail)
		}
	}
	if strings.Contains(tail, first) || strings.Contains(tail, "待补") {
		t.Errorf("opening showed history or outline body rather than the conversation tail:\n%s", tail)
	}
	next, _ = next.Update(tea.KeyPressMsg{Code: tea.KeyPgUp})
	if !strings.Contains(ansi.Strip(next.View().Content), "你："+first) {
		t.Fatal("PgUp did not reveal the oldest turn")
	}
	next, _ = next.Update(tea.KeyPressMsg{Code: tea.KeyPgDown})
	if ansi.Strip(next.View().Content) != tail {
		t.Fatal("PgDn did not return to the landing page")
	}
}

func TestModelHumanErrorsWithDetailsOverlay(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		err  error
		want string
		raw  string
	}{
		{
			name: "provider failure",
			err:  errors.New("run on thread art-machine-id interrupted: iteration 2 (attempt 1/4): provider request failed"),
			want: "模型服务暂时不可用", raw: "art-machine-id",
		},
		{
			name: "invalid outline evidence",
			err:  fmt.Errorf("outline refresh: %w", &manuscript.ParseError{Line: 9, Msg: "证据 ID bad_ID is malformed"}),
			want: "第 9 行『证据』栏需要有效的证据编号", raw: "bad_ID",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m := newModel(&workers{})
			m.width = 160
			m.status = engine.Status{Slug: "article", Stage: manuscript.StageOutlined, Reader: "Go 初学者"}
			m.input.SetValue("接着修改")
			next, _ := m.Update(result{request: request{action: advance}, status: m.status, err: tt.err})
			m = next.(model)
			screen := m.View().Content
			if !strings.Contains(screen, tt.want) || strings.Contains(screen, tt.raw) ||
				!strings.Contains(screen, "Tab 详情") {
				t.Fatalf("unexpected default view:\n%s", screen)
			}
			next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
			m = next.(model)
			if view := m.View(); !strings.Contains(view.Content, tt.raw) || view.Cursor != nil {
				t.Fatalf("diagnostics missing or editor cursor exposed:\n%s", view.Content)
			}
			next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
			m = next.(model)
			if m.View().Content != screen || m.input.Value() != "接着修改" {
				t.Fatal("closing diagnostics did not restore the workspace and its unsent input")
			}
		})
	}
}

func TestModelSingleColumnWrapAndScroll(t *testing.T) {
	t.Parallel()
	const first = "你：最早的消息"
	const fullWidth = "中中中中中中中中中中中中中中中中中中中中中中中中中中中中中中 runtime.Goexit"
	m := newModel(&workers{})
	m.width, m.height = 80, 8
	m.status = engine.Status{Slug: "article", Title: "退出与清理", Stage: manuscript.StageDrafting}
	m.addTurn(engine.Turn{Role: engine.TurnUser, Text: "最早的消息"})
	for i := range 9 {
		m.addTurn(engine.Turn{Role: engine.TurnAssistant, Text: fmt.Sprintf("模型回复 %d", i)})
	}
	m.addTurn(engine.Turn{Role: engine.TurnAssistant, Text: fullWidth})
	m.input.SetValue("输入仍在底部")
	view := m.View()
	plain := ansi.Strip(view.Content)
	// The writer label consumes eight cells; keep the identifier on the continuation row.
	prose, id, _ := strings.Cut(fullWidth, " ")
	if !strings.Contains(plain, "\nwriter："+prose+"\n        "+id+"\n") || strings.Contains(plain, first) {
		t.Fatalf("conversation does not render its wrapped tail:\n%s", view.Content)
	}
	rows := strings.Split(plain, "\n")
	if len(rows) != m.height || view.Cursor == nil || view.Cursor.Y != m.height-3 ||
		!strings.Contains(rows[m.height-3], "│ 输入仍在底部") {
		t.Fatalf("composer is not pinned above the footer: %+v", view)
	}
	for range 7 {
		next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyPgUp})
		m = next.(model)
	}
	if !strings.Contains(ansi.Strip(m.View().Content), first) {
		t.Fatal("PgUp did not reveal the first turn")
	}
	m.appendDelta("后台仍在输出。")
	if !strings.Contains(ansi.Strip(m.View().Content), first) {
		t.Fatal("new output displaced the history page being read")
	}
	for range 8 {
		next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyPgDown})
		m = next.(model)
	}
	next, _ := m.Update(tea.WindowSizeMsg{Width: 30, Height: 8})
	m = next.(model)
	view = m.View()
	if !strings.Contains(view.Content, "runtime.Goexit") || strings.Contains(view.Content, first) {
		t.Fatalf("PgDn/resizing lost the intact identifier or tail:\n%s", view.Content)
	}
	for row := range strings.SplitSeq(view.Content, "\n") {
		if ansi.StringWidth(row) > m.width {
			t.Errorf("row exceeds %d columns: %q", m.width, row)
		}
	}
}

func TestModelFullscreenViewer(t *testing.T) {
	t.Parallel()
	m := newModel(&workers{})
	m.width, m.height = 80, 8
	m.status = engine.Status{Slug: "article", Stage: manuscript.StageDone}
	m.setPreview("---\ndraft: true\n---\n# 交付文章\n" + strings.Repeat("段落。\n", 10) + "最后一行。")
	m.addTurn(engine.Turn{Role: engine.TurnUser, Text: "只在对话里"})
	before := m.View().Content
	if !strings.Contains(before, "v 稿件") {
		t.Fatal("viewer key is not advertised")
	}
	next, _ := m.Update(tea.KeyPressMsg{Code: 'v', Text: "v"})
	if view := next.View(); view.Cursor != nil || !strings.Contains(ansi.Strip(view.Content), "交付稿\n\n交付文章") ||
		strings.Contains(view.Content, "draft: true") || strings.Contains(view.Content, "只在对话里") {
		t.Fatalf("viewer did not replace the conversation with the formatted draft:\n%s", view.Content)
	}
	next, _ = next.Update(tea.KeyPressMsg{Code: tea.KeyPgDown})
	next, _ = next.Update(tea.KeyPressMsg{Code: tea.KeyPgDown})
	if !strings.Contains(next.View().Content, "最后一行。") {
		t.Fatal("viewer did not page to the end")
	}
	next, _ = next.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if view := next.View(); view.Cursor == nil || view.Content != before {
		t.Fatalf("Esc did not return to the same conversation with input focused:\n%s", view.Content)
	}
}

func TestModelLiveStreamingAppends(t *testing.T) {
	t.Parallel()
	m := newModel(&workers{})
	m.width = 110
	m.status = engine.Status{
		Slug: "article", Title: "退出与清理", Stage: manuscript.StageDrafting,
		Sections: []engine.SectionProgress{{ID: "first", Completed: true}, {ID: "second"}},
	}
	started, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyF5})
	next, _ := started.Update(activity{event: engine.ToolEvent{Tool: "evidence_list"}})
	for _, delta := range []string{"先清理", "资源。\n本节仍在写。"} {
		next, _ = next.Update(activity{event: engine.PreviewEvent{Text: delta}})
	}
	if view := ansi.Strip(next.View().Content); !strings.Contains(view, "writer：先清理资源。\n        本节仍在写。") ||
		!strings.Contains(view, "  调用工具：列出已有证据") {
		t.Fatalf("live transcript did not join streamed deltas:\n%s", view)
	}
	next, _ = next.Update(activity{event: engine.ToolEvent{Tool: "save_section"}})
	next, _ = next.Update(activity{event: engine.PreviewEvent{Text: "接下来审校。"}})
	done := m.status
	done.Stage = manuscript.StageDone
	next, _ = next.Update(result{
		request: request{action: advance},
		status:  done,
		preview: "---\nslug: article\ndraft: true\n---\n# 退出与清理\n\n稿件正文。",
	})
	if view := ansi.Strip(next.View().Content); !strings.Contains(view, "  调用工具：保存章节\n\nwriter：接下来审校。") ||
		!strings.Contains(view, "先清理资源。") {
		t.Fatalf("completed run discarded or reordered streamed turns:\n%s", view)
	}
}

func TestModelLiveSectionKeepsStreamVisible(t *testing.T) {
	t.Parallel()
	m := newModel(&workers{})
	m.width, m.height = 80, 17 // Fit the separated turns and fixed composer in the live tail.
	m.status = engine.Status{
		Slug: "article", Stage: manuscript.StageDrafting,
		Sections: []engine.SectionProgress{{ID: "first", Completed: true}, {ID: "second"}, {ID: "third"}},
	}
	body := strings.Repeat("章节正文不应占用对话行。\n", 40)
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyF5})
	next, _ = next.Update(activity{event: engine.PreviewEvent{Text: "第二节先给一个例子。"}})
	next, _ = next.Update(activity{
		event:   engine.SectionEvent{SectionID: "second"},
		preview: "## second\n\n" + body,
		artifact: engine.Turn{
			Role: engine.TurnArtifact, Artifact: engine.ArtifactSection, SectionID: "second", Heading: "第 2 节", Text: body,
		},
	})
	next, _ = next.Update(activity{event: engine.PreviewEvent{Text: "第三节接着写。"}})
	page := ansi.Strip(next.View().Content)
	for _, want := range []string{
		"第二节先给一个例子。",
		"\n▸ 第 2 节已写完 —— v 查看\n\n  · 正在写第 3 节\n\nwriter：第三节接着写。\n",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("section save displaced or reordered live output %q:\n%s", want, page)
		}
	}
	if strings.Contains(page, "章节正文不应占用对话行") {
		t.Error("section body displaced live output")
	}
}

func TestCleanPreservesTextWithoutTerminalControls(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, input, want string }{
		{name: "CSI and OSC", input: "中文\x1b[31m红\x1b[0m\x1b]52;c;private\x07字", want: "中文红字"},
		{name: "C0 and C1", input: "a\x00\r\u0085b\t中\n文", want: "ab 中\n文"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := clean(tc.input); got != tc.want {
				t.Fatalf("clean = %q; want %q", got, tc.want)
			}
		})
	}
}

package tui

import (
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"

	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"

	"github.com/dailz1/go-agent/writer/internal/engine"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

type model struct {
	worker         *workers
	input          textarea.Model
	spin           spinner.Model
	items          []engine.ArticleMeta
	selected       int
	width, height  int
	status         engine.Status
	preview        string
	previewBytes   string
	previewTitle   string
	turns          []engine.Turn
	streaming      bool
	viewing        bool
	viewerOffset   int
	errorDetail    string
	eventDetail    string
	showDetail     bool
	detailOffset   int
	offset         int
	pending        request
	steering       request
	sending        bool
	busy, running  bool
	picking        bool
	awaitingReader bool
}

const audienceQuestion = engine.AudienceQuestion

func newModel(w *workers) model {
	m := model{worker: w, input: newComposer(), width: 80, height: 24}
	m.sizeComposer()
	return m
}

func (m model) Init() tea.Cmd {
	return m.worker.command(request{action: loadRecents})
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.sizeComposer()
		m.offset = min(m.offset, m.maxOffset())
		m.viewerOffset = min(m.viewerOffset, m.viewerMaxOffset())
	case result:
		m.apply(msg)
		if msg.request.action == createArticle && msg.status.Slug != "" {
			return m.start(request{action: advance, slug: m.status.Slug})
		}
		if msg.request.action == openArticle && m.status.Slug != "" {
			m.picking = false
			m.input.Reset()
			return m, m.input.Focus()
		}
	case activity:
		m.applyEvent(msg)
	case spinner.TickMsg:
		if m.running && msg.ID == m.spin.ID() {
			var cmd tea.Cmd
			m.spin, cmd = m.spin.Update(msg)
			return m, cmd
		}
	case tea.KeyPressMsg:
		return m.key(msg)
	default:
		if !m.picking && m.steering.key == "" && !m.sending {
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(msg)
			return m, cmd
		}
	}
	return m, nil
}

func (m model) key(key tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch key.String() {
	case "ctrl+c":
		m.worker.cancel()
		return m, tea.Quit
	case "tab":
		m.showDetail = !m.showDetail
		m.detailOffset = 0
		return m, nil
	}
	if m.showDetail {
		switch key.String() {
		case "esc":
			m.showDetail = false
		case "pgup":
			m.detailOffset = max(0, m.detailOffset-max(1, m.height-2))
		case "pgdown":
			m.detailOffset = min(m.detailMaxOffset(), m.detailOffset+max(1, m.height-2))
		}
		return m, nil
	}
	if m.viewing {
		switch key.String() {
		case "esc", "v", "alt+v":
			m.viewing = false
			return m, m.input.Focus()
		case "pgup":
			m.viewerOffset = max(0, m.viewerOffset-m.viewerPage())
		case "pgdown":
			m.viewerOffset = min(m.viewerMaxOffset(), m.viewerOffset+m.viewerPage())
		}
		return m, nil
	}
	switch key.String() {
	case "esc":
		if m.running {
			m.worker.cancel()
			return m, tea.Quit
		}
		if m.busy || m.sending || m.steering.key != "" {
			return m, nil
		}
		if m.picking {
			m.picking = false
			return m, m.input.Focus()
		}
		if m.status.Slug != "" {
			m.status, m.preview, m.turns, m.offset = engine.Status{}, "", []engine.Turn{}, 0
			m.streaming = false
			m.previewBytes, m.errorDetail, m.eventDetail = "", "", ""
			m.awaitingReader = false
			m.input.Reset()
		}
		m.picking = true
		m.input.Blur()
		return m.start(request{action: listArticles})
	}
	if m.picking {
		return m.pickerKey(key.String())
	}
	viewKey := key.String() == "alt+v" || (key.String() == "v" && m.input.Value() == "")
	if viewKey && m.status.Slug != "" {
		m.viewing, m.viewerOffset = true, 0
		m.input.Blur()
		return m, nil
	}
	switch key.String() {
	case "enter":
		return m.submit()
	case "f5":
		canRun := m.status.Slug != "" && !m.busy && !m.sending
		if canRun && m.steering.key == "" {
			return m.start(request{action: advance, slug: m.status.Slug})
		}
	case "f6":
		if !m.busy && !m.sending && m.status.Stage == manuscript.StageOutlined && m.preview != "" {
			return m.start(request{action: approve, slug: m.status.Slug, text: m.previewBytes})
		}
	case "pgup":
		m.offset = min(m.maxOffset(), m.offset+m.transcriptPage())
	case "pgdown":
		m.offset = max(0, m.offset-m.transcriptPage())
	default:
		if m.steering.key == "" {
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(key)
			return m, cmd
		}
	}
	return m, nil
}

func (m model) pickerKey(key string) (tea.Model, tea.Cmd) {
	if m.busy {
		return m, nil
	}
	switch key {
	case "up":
		m.selected = max(0, m.selected-1)
	case "down":
		m.selected = min(max(0, len(m.items)-1), m.selected+1)
	case "enter":
		if len(m.items) > 0 {
			return m.start(request{action: openArticle, slug: m.items[m.selected].Slug})
		}
	case "f5":
		return m.start(request{action: listArticles})
	}
	return m, nil
}

func (m model) submit() (tea.Model, tea.Cmd) {
	value := m.input.Value()
	if strings.TrimSpace(value) == "" || m.sending {
		return m, nil
	}
	if m.pending.input != "" && value == m.pending.input {
		return m, nil
	}
	if m.status.Slug == "" {
		if m.busy {
			return m, nil
		}
		return m.start(request{action: createArticle, text: value, input: value})
	}
	if m.steering.key != "" {
		m.sending = true
		return m, m.worker.command(m.steering)
	}
	a, text, ok := inputAction(m.status.Stage, m.status.Reader != "", m.running, value)
	if m.awaitingReader && !m.running && !ok && !isAudienceCommand(value) {
		a, text, ok = confirmReader, value, true
	}
	if !ok || m.busy && a != steer {
		m.note("请按底部提示操作。")
		return m, nil
	}
	req := request{action: a, slug: m.status.Slug, text: text, input: value}
	if a == steer {
		req.key = rand.Text()
		m.steering, m.sending = req, true
		return m, m.worker.command(req)
	}
	return m.start(req)
}

func (m model) start(req request) (tea.Model, tea.Cmd) {
	m.busy = true
	m.running = req.action == advance || req.action == revise || req.action == confirmReader
	m.pending = req
	if m.running {
		m.offset = 0
		if req.action == revise {
			m.addTurn(engine.Turn{Role: engine.TurnUser, Text: req.text})
		}
		m.note(m.runLine())
		m.spin = spinner.New(spinner.WithSpinner(spinner.MiniDot))
		return m, tea.Batch(m.worker.command(req), m.spin.Tick)
	}
	return m, m.worker.command(req)
}

func readerProfile(raw string) (string, bool) {
	text, ok := strings.CutPrefix(raw, ":audience ")
	return text, ok && strings.TrimSpace(text) != ""
}

func isAudienceCommand(text string) bool {
	return text == ":audience" || strings.HasPrefix(text, ":audience ")
}

func (m *model) note(text string) {
	if n := len(m.turns); n > 0 && m.turns[n-1] == (engine.Turn{Text: text}) {
		return
	}
	m.addTurn(engine.Turn{Text: text})
}

func (m *model) apply(msg result) {
	switch msg.request.action {
	case loadRecents:
		if m.picking || m.status.Slug != "" {
			return
		}
		m.items = msg.items
		if msg.err != nil && !m.busy {
			m.noteError(msg.err, "暂时无法读取最近文章。")
		}
		return
	case steer:
		m.sending = false
		if msg.err == nil {
			m.addTurn(engine.Turn{Role: engine.TurnUser, Text: msg.request.text})
			m.input.Reset()
			m.steering = request{}
			m.note("插话已入队。")
		} else {
			m.noteError(msg.err, "插话还没保存，请按 Enter 重试。")
		}
		return
	}
	m.busy, m.running, m.pending = false, false, request{}
	m.streaming = false
	switch msg.request.action {
	case listArticles:
		m.items, m.selected = msg.items, 0
		if msg.err == nil {
			m.turns, m.errorDetail, m.eventDetail = []engine.Turn{}, "", ""
		}
	case createArticle:
		if msg.status.Slug != "" {
			m.status = msg.status
			if m.input.Value() == msg.request.input {
				m.input.Reset()
			}
			m.addTurn(engine.Turn{Role: engine.TurnUser, Text: msg.request.text})
			m.note("已创建文章：" + msg.status.Title)
		}
	case openArticle:
		if msg.status.Slug != "" {
			m.status = msg.status
			m.turns, m.offset = slices.Clone(msg.turns), 0
			m.setPreview(msg.preview)
			if m.status.Stage == manuscript.StageDone {
				m.addTurn(engine.Turn{Role: engine.TurnArtifact, Artifact: artifactDelivery})
			}
			if m.status.Stage == manuscript.StageNeedsReview {
				m.setError(reviewIssue(m.status.NeedsReviewReason), m.status.NeedsReviewReason)
			}
		}
	default:
		if msg.status.Slug != "" {
			m.status = msg.status
			if msg.status.Reader != "" || msg.status.Stage != manuscript.StageResearch {
				m.awaitingReader = false
			}
		}
		if msg.preview != "" || msg.err == nil || errors.Is(msg.err, manuscript.ErrOutlineChanged) {
			m.setPreview(msg.preview)
		}
		if msg.request.action == approve && msg.err == nil {
			m.note("大纲已批准，按 F5 开始写作。")
		}
	}
	missingReader := errors.Is(msg.err, manuscript.ErrMissingAudience)
	openedResearch := msg.request.action == openArticle && m.status.Stage == manuscript.StageResearch
	if missingReader && !m.awaitingReader {
		m.addTurn(engine.Turn{Role: engine.TurnAssistant, Text: audienceQuestion})
	}
	if missingReader || (openedResearch && m.status.Reader == "") {
		m.awaitingReader = true
	}
	if msg.err != nil && !missingReader {
		switch msg.request.action {
		case listArticles:
			m.noteError(msg.err, "暂时无法读取文章列表，请按 F5 重载。")
		case openArticle:
			m.noteError(msg.err, "暂时无法读取已保存的内容。")
		case createArticle:
			m.noteError(msg.err, "文章还没创建，请按 Enter 重试。")
		case approve:
			m.noteError(msg.err, "大纲还没批准，请确认预览后再试。")
		default:
			m.noteError(msg.err, "本次运行已暂停，请按 F5 继续。")
		}
	}
}

func (m *model) setPreview(text string) {
	m.previewBytes = text
	title, text, err := formatPreview(text, m.status)
	m.previewTitle = title
	if m.preview != text {
		m.preview = text
		m.viewerOffset = min(m.viewerOffset, m.viewerMaxOffset())
	}
	if err != nil {
		m.noteError(err, "暂时无法显示大纲。")
	}
}

func (m *model) applyEvent(msg activity) {
	switch ev := msg.event.(type) {
	case engine.AudienceEvent:
		matchesAnswer := m.pending.action == confirmReader && m.input.Value() == m.pending.input
		if matchesAnswer && m.steering.key == "" {
			m.input.Reset()
		}
		m.awaitingReader = false
		if m.pending.action == confirmReader && m.pending.text != "" {
			m.addTurn(engine.Turn{Role: engine.TurnUser, Text: m.pending.text})
		}
		m.pending.text, m.pending.input = "", ""
		m.note("读者画像已保存。")
	case engine.StageEvent:
		m.status.Stage = ev.To
		m.eventDetail = fmt.Sprintf("%s → %s: %s", ev.From, ev.To, ev.Reason)
		if ev.To == manuscript.StageReviewing {
			m.note("冷读审校中")
		}
	case engine.ToolEvent:
		m.eventDetail = ev.Tool + "\n" + string(ev.Args)
		m.addTurn(engine.Turn{Role: engine.TurnTool, Text: ev.Tool})
	case engine.PreviewEvent:
		m.appendDelta(ev.Text)
	case engine.GateEvent:
		m.status.Stage = manuscript.StageOutlined
		changed := m.previewBytes != string(ev.Outline)
		m.setPreview(string(ev.Outline))
		if changed && m.preview != "" {
			m.addTurn(engine.Turn{Role: engine.TurnArtifact, Artifact: engine.ArtifactOutline, Text: string(ev.Outline)})
		}
		if ev.Revised && m.pending.text != "" {
			if m.input.Value() == m.pending.text && m.steering.key == "" {
				m.input.Reset()
			}
			m.pending.text, m.pending.input = "", ""
		}
		switch {
		case ev.Refreshed:
			m.note("已刷新磁盘大纲。")
		case ev.Revised:
			m.note("大纲已修改，等你确认。")
		default:
			m.note("大纲已就绪，等你确认。")
		}
	case engine.SectionEvent:
		for i, section := range m.status.Sections {
			if section.ID == ev.SectionID {
				section.Completed = true
				// Update a fresh slice so previous model values remain immutable.
				m.status.Sections = append([]engine.SectionProgress{}, m.status.Sections...)
				m.status.Sections[i] = section
				m.note(fmt.Sprintf("已保存第 %d 节", i+1))
				break
			}
		}
		if msg.artifact.Role != "" {
			m.addTurn(msg.artifact)
		}
		if msg.err != nil {
			m.noteError(msg.err, "章节已保存，暂时无法更新预览。")
		} else {
			m.setPreview(msg.preview)
		}
		if _, next := sectionProgress(m.status); next > 0 && m.status.Stage == manuscript.StageDrafting {
			m.note(m.runLine())
		}
	case engine.ReviewEvent:
		m.note(reviewLine(ev.Round, ev.Pass))
		if msg.artifact.Role != "" {
			msg.artifact.Heading = reviewSummary(engine.ReviewProgress{Rounds: ev.Round, LastPass: ev.Pass})
			m.addTurn(msg.artifact)
		}
		if msg.err != nil {
			m.noteError(msg.err, "暂时无法显示冷读报告。")
		}
	case engine.ClosedEvent:
		switch ev.Outcome {
		case engine.OutcomeDone:
			m.addTurn(engine.Turn{Role: engine.TurnArtifact, Artifact: artifactDelivery})
		case engine.OutcomeNeedsReview:
			m.setError(reviewIssue(ev.Reason), ev.Reason)
		}
	case engine.EvidenceGapEvent:
		m.eventDetail = ev.SectionID + ": " + ev.Gap
		m.note("本节还有资料待补，写作时会注明。")
	}
}

func (m *model) addTurn(turn engine.Turn) {
	// An offset from the tail normally follows new content. When reading
	// history, grow it by the added height to leave the current page in place.
	if m.offset > 0 {
		m.offset += 1 + len(m.turnLines(turn, m.width))
	}
	m.turns = append(m.turns, turn)
	m.streaming = false
}

func (m *model) appendDelta(text string) {
	if text == "" {
		return
	}
	if !m.streaming {
		m.addTurn(engine.Turn{Role: engine.TurnAssistant, Text: text})
		m.streaming = true
		return
	}
	last := len(m.turns) - 1
	before := m.turns[last]
	m.turns = slices.Clone(m.turns)
	m.turns[last].Text += text
	if m.offset > 0 {
		delta := len(m.turnLines(m.turns[last], m.width)) - len(m.turnLines(before, m.width))
		m.offset = max(0, m.offset+delta)
	}
}

package tui

import (
	"context"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/dailz1/go-agent/writer/internal/engine"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

type action uint8

const (
	listArticles action = iota
	loadRecents
	openArticle
	createArticle
	advance
	revise
	confirmReader
	approve
	steer
)

type request struct {
	action          action
	slug, text, key string
	input           string
}

type result struct {
	request request
	items   []engine.ArticleMeta
	status  engine.Status
	preview string
	turns   []engine.Turn
	err     error
}

type activity struct {
	event    engine.Event
	preview  string
	artifact engine.Turn
	err      error
}

type workers struct {
	ctx      context.Context
	cancel   context.CancelFunc
	engine   engine.Engine
	main     chan request
	steering chan request
	creation []engine.NewOption
}

func (w *workers) command(req request) tea.Cmd {
	return func() tea.Msg {
		queue := w.main
		if req.action == steer {
			queue = w.steering
		}
		select {
		case <-w.ctx.Done():
		case queue <- req:
		}
		return nil
	}
}

func (w *workers) serve(input <-chan request, send func(tea.Msg)) {
	for {
		select {
		case <-w.ctx.Done():
			return
		case req := <-input:
			if w.ctx.Err() != nil {
				return
			}
			send(w.perform(req, send))
		}
	}
}

func (w *workers) perform(req request, send func(tea.Msg)) result {
	out := result{request: req}
	switch req.action {
	case listArticles, loadRecents:
		out.items, out.err = w.engine.List(w.ctx)
		return out
	case createArticle:
		title := articleTitle(req.text)
		opts := append(
			slices.Clone(w.creation),
			engine.WithTitle(title),
			engine.WithResearchBrief(req.text),
		)
		slug, err := w.engine.NewArticle(w.ctx, opts...)
		out.err = err
		if err == nil {
			out.status = engine.Status{Slug: slug, Title: title, Stage: manuscript.StageResearch}
		}
		return out
	case steer:
		_, out.err = w.engine.Steer(w.ctx, req.slug, req.key, req.text)
		return out
	case openArticle:
	case approve:
		_, out.err = w.engine.ApprovePreview(w.ctx, req.slug, req.text)
	case advance, revise, confirmReader:
		out.err = w.run(req, send)
	}
	if w.ctx.Err() != nil {
		return out
	}
	status, err := w.engine.Status(w.ctx, req.slug)
	if err != nil && out.err == nil {
		out.err = err
	}
	out.status = status
	out.preview, err = w.engine.Preview(w.ctx, req.slug)
	if out.err == nil && err != nil {
		out.err = err
	}
	if req.action == openArticle {
		out.turns, err = w.engine.Transcript(w.ctx, req.slug)
		if out.err == nil {
			out.err = err
		}
	}
	return out
}

func (w *workers) run(req request, send func(tea.Msg)) error {
	opts := []engine.RunOption{}
	switch req.action {
	case revise:
		opts = append(opts, engine.WithComment(req.text))
	case confirmReader:
		opts = append(opts, engine.WithAudience(req.text))
	}
	for {
		progress, closed := false, false
		for event, err := range w.engine.Run(w.ctx, req.slug, opts...) {
			if err != nil {
				return err
			}
			if err := w.ctx.Err(); err != nil {
				return err
			}
			msg := activity{event: event}
			switch ev := event.(type) {
			case engine.SectionEvent:
				progress = true
				msg.preview, msg.err = w.engine.Preview(w.ctx, req.slug)
				turns, err := w.engine.Transcript(w.ctx, req.slug)
				if msg.err == nil {
					msg.err = err
				}
				for _, turn := range turns {
					if turn.Artifact == engine.ArtifactSection && turn.SectionID == ev.SectionID {
						msg.artifact = turn
						break
					}
				}
			case engine.ReviewEvent:
				turns, err := w.engine.Transcript(w.ctx, req.slug)
				msg.err = err
				for _, turn := range turns {
					if turn.Artifact == engine.ArtifactReview {
						msg.artifact = turn
					}
				}
			case engine.ClosedEvent:
				closed = true
			}
			send(msg)
		}
		if w.ctx.Err() != nil {
			return w.ctx.Err()
		}
		if closed || !progress {
			return nil
		}
		opts = opts[:0]
	}
}

func articleTitle(brief string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(clean(brief)), "\n")
	title := strings.TrimSpace(line)
	if topic, ok := strings.CutPrefix(title, "写一篇"); ok {
		topic, _, _ = strings.Cut(topic, "的博客")
		if topic = strings.TrimSpace(topic); topic != "" {
			title = topic
		}
	}
	runes := []rune(title)
	if len(runes) > 48 {
		return string(runes[:48]) + "…"
	}
	if title == "" {
		return "未命名文章"
	}
	return title
}

func inputAction(stage manuscript.Stage, reader, running bool, text string) (action, string, bool) {
	if running {
		return steer, text, true
	}
	if !reader && stage == manuscript.StageResearch {
		profile, ok := readerProfile(text)
		return confirmReader, profile, ok
	}
	if stage == manuscript.StageOutlined {
		return revise, text, true
	}
	return advance, "", false
}

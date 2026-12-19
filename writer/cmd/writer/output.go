package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/dailz1/go-agent/writer/internal/engine"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

func (cmd command) advance(ctx context.Context, e engine.Engine, stdio streams) error {
	slug := cmd.args[0]
	opts := []engine.RunOption{}
	if cmd.audienceSet {
		opts = append(opts, engine.WithAudience(cmd.audience))
	}
	if cmd.commentSet {
		opts = append(opts, engine.WithComment(cmd.comment))
	}
	if cmd.auto {
		opts = append(opts, engine.WithAutoApproval())
	}
	for {
		var closed *engine.ClosedEvent
		var progressed bool
		for event, err := range e.Run(ctx, slug, opts...) {
			if err != nil {
				if errors.Is(err, manuscript.ErrMissingAudience) {
					fmt.Fprintf(stdio.err, "answer with: writer run %s --audience '…'\n", slug)
				}
				if errors.Is(err, manuscript.ErrOutlineChanged) {
					fmt.Fprintf(stdio.err, "refresh with: writer run %s\n", slug)
				}
				return err
			}
			switch ev := event.(type) {
			case engine.StageEvent:
				fmt.Fprintf(stdio.err, "%s → %s: %s\n", ev.From, ev.To, ev.Reason)
			case engine.ToolEvent:
				fmt.Fprintf(stdio.err, "tool requested: %q\n", ev.Tool)
			case engine.GateEvent:
				if err := printOutline(stdio, slug, ev); err != nil {
					return err
				}
			case engine.SectionEvent:
				progressed = true
				fmt.Fprintf(stdio.err, "section committed: %s\n", ev.SectionID)
			case engine.ReviewEvent:
				fmt.Fprintf(stdio.err, "review %d: pass=%t\n", ev.Round, ev.Pass)
			case engine.EvidenceGapEvent:
				fmt.Fprintf(stdio.err, "evidence gap %s: %q\n", ev.SectionID, ev.Gap)
			case engine.ClosedEvent:
				closed = &ev
			}
		}
		if closed != nil {
			_, err := fmt.Fprintf(stdio.out, "%s\t%s\n", slug, closed.Outcome)
			if closed.Outcome == engine.OutcomeNeedsReview {
				return errors.Join(err, fmt.Errorf("draft needs review: %s", closed.Reason))
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !progressed {
			return errors.New("writer engine stopped without a gate or a section commit")
		}
		// The engine owns one durable section job per invocation.
		opts = opts[:0]
	}
}

func printOutline(stdio streams, slug string, event engine.GateEvent) error {
	if event.Refreshed {
		fmt.Fprintln(stdio.err, "outline refreshed from disk; still awaiting approval")
	}
	fmt.Fprintf(
		stdio.err,
		"outline gate: writer approve %s or writer run %s --comment '…'\n",
		slug,
		slug,
	)
	outline := strings.TrimSuffix(string(event.Outline), "\n")
	_, err := fmt.Fprintln(stdio.out, outline)
	return err
}

func printStatus(out io.Writer, s engine.Status) error {
	_, err := fmt.Fprintf(
		out,
		"slug: %s\ntitle: %q\nstage: %s\napproved: %t\naudience: %q\nreview: %d/%d last_pass=%t\n",
		s.Slug,
		s.Title,
		s.Stage,
		s.Approved,
		s.Reader,
		s.Review.Rounds,
		s.Review.MaxRound,
		s.Review.LastPass,
	)
	if err != nil {
		return err
	}
	if s.NeedsReviewReason != "" {
		if _, err := fmt.Fprintln(out, "needs_review:", s.NeedsReviewReason); err != nil {
			return err
		}
	}
	for _, section := range s.Sections {
		if _, err := fmt.Fprintf(
			out,
			"section: %s completed=%t revision=%d\n",
			section.ID,
			section.Completed,
			section.Revision,
		); err != nil {
			return err
		}
	}
	return nil
}

func printList(ctx context.Context, e engine.Engine, out io.Writer, resumeOnly bool) error {
	items, err := e.List(ctx)
	if err != nil {
		return err
	}
	for _, item := range items {
		if resumeOnly && item.Stage == manuscript.StageDone {
			continue
		}
		if _, err := fmt.Fprintf(out, "%s\t%s\t%q\n", item.Slug, item.Stage, item.Title); err != nil {
			return err
		}
	}
	return nil
}

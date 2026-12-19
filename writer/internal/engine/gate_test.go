//go:build linux

package engine

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

func TestOutlineRefreshRegistersExactBytesWithoutModel(t *testing.T) {
	t.Parallel()
	cfg := fixtureConfig(t)
	calls := 0
	cfg.Source = fakeSource(func(ctx context.Context, _ JobRequest) error {
		calls++
		return requireTool(ctx, "submit_outline", outlineArgs{Markdown: demoOutline})
	})
	e, slug := createArticle(t, cfg, WithInitialAudience("Engineers"))
	ctx := t.Context()
	if _, err := collect(e.Run(ctx, slug)); err != nil {
		t.Fatal(err)
	}
	statePath := manuscript.StatePath(cfg.Root, slug)
	before, err := manuscript.LoadState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	path := manuscript.OutlinePath(cfg.Root, slug)
	edited := strings.Replace(demoOutline, "## first First", "## manual Hand edit", 1)
	if err := os.WriteFile(path, []byte(strings.Replace(edited, "证据:", "证据: unknown", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = collect(e.Run(ctx, slug))
	var parseErr *manuscript.ParseError
	if !errors.As(err, &parseErr) || parseErr.Line == 0 {
		t.Fatalf("invalid refresh = %v; want line-located parse error", err)
	}
	after, err := manuscript.LoadState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if before.Outline.JobID != after.Outline.JobID || after.Stage != manuscript.StageOutlined {
		t.Fatalf("invalid refresh changed submission: %+v", after.Outline)
	}
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Approve(ctx, slug); !errors.Is(err, manuscript.ErrOutlineChanged) {
		t.Fatalf("unrefreshed approval = %v", err)
	}
	events, err := collect(e.Run(ctx, slug, WithAutoApproval()))
	if err != nil || len(events) != 2 {
		t.Fatalf("refresh events = %#v, %v", events, err)
	}
	gate, ok := events[0].(GateEvent)
	if !ok || !gate.Refreshed || string(gate.Outline) != edited {
		t.Fatalf("refresh did not display exact registered bytes: %#v", events)
	}
	after, err = manuscript.LoadState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if before.Outline.JobID == after.Outline.JobID || after.Stage != manuscript.StageOutlined || calls != 1 {
		t.Fatalf("refresh state = %s, submission = %+v, model calls = %d", after.Stage, after.Outline, calls)
	}
	events, err = collect(e.Run(ctx, slug))
	if err != nil || len(events) != 2 {
		t.Fatalf("unchanged gate = %#v, %v", events, err)
	}
	if gate, ok = events[0].(GateEvent); !ok || gate.Refreshed || calls != 1 {
		t.Fatalf("unchanged gate called the model or refreshed: %#v, calls=%d", events, calls)
	}
	if _, err := e.ApprovePreview(ctx, slug, demoOutline); !errors.Is(err, manuscript.ErrOutlineChanged) {
		t.Fatalf("approval of stale preview = %v", err)
	}
	status, err := e.ApprovePreview(ctx, slug, edited)
	if err != nil || !status.Approved || len(status.Sections) != 1 || status.Sections[0].ID != "manual" {
		t.Fatalf("approval did not bind new section order: %+v, %v", status, err)
	}
}

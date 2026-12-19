package engine

import (
	"testing"

	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

// TestRunSpecOptions pins the per-run option semantics: each option sets
// its field, repeated options take the last value, nil options are
// skipped, and the zero spec carries no overrides.
func TestRunSpecOptions(t *testing.T) {
	spec := newRunSpec(nil)
	if spec.audienceSet || spec.autoSet || spec.commentSet || spec.outputSet {
		t.Fatal("empty option list produced a non-zero spec")
	}

	spec = newRunSpec([]RunOption{
		WithAudience("a backend newcomer"),
		WithComment("move the fence section first"),
		WithAutoApproval(),
		WithOutputDir("/tmp/blog"),
	})
	if spec.audience != "a backend newcomer" || !spec.audienceSet {
		t.Fatalf("audience = (%q, %v)", spec.audience, spec.audienceSet)
	}
	if spec.comment != "move the fence section first" || !spec.commentSet {
		t.Fatalf("comment = (%q, %v)", spec.comment, spec.commentSet)
	}
	if !spec.auto || !spec.autoSet {
		t.Fatalf("auto = (%v, %v)", spec.auto, spec.autoSet)
	}
	if spec.outputDir != "/tmp/blog" || !spec.outputSet {
		t.Fatalf("outputDir = (%q, %v)", spec.outputDir, spec.outputSet)
	}

	spec = newRunSpec([]RunOption{
		WithAudience("first"),
		nil,
		WithAudience("second"),
	})
	if spec.audience != "second" {
		t.Fatalf("repeated option = %q, want the last value %q", spec.audience, "second")
	}
}

// TestNewSpecOptions pins the creation option semantics.
func TestNewSpecOptions(t *testing.T) {
	spec := newNewSpec([]NewOption{
		WithInitialAudience("a backend newcomer"),
		WithInitialOutputDir("/tmp/blog"),
	})
	if spec.audience != "a backend newcomer" || !spec.audienceSet {
		t.Fatalf("audience = (%q, %v)", spec.audience, spec.audienceSet)
	}
	if spec.outputDir != "/tmp/blog" || !spec.outputSet {
		t.Fatalf("outputDir = (%q, %v)", spec.outputDir, spec.outputSet)
	}

	spec = newNewSpec([]NewOption{
		WithInitialAudience("first"),
		WithInitialAudience("second"),
	})
	if spec.audience != "second" {
		t.Fatalf("repeated option = %q, want the last value %q", spec.audience, "second")
	}
}

// TestEventVocabulary pins the sealed event kinds as machine values.
func TestEventVocabulary(t *testing.T) {
	events := []Event{
		StageEvent{},
		PreviewEvent{},
		ToolEvent{},
		GateEvent{},
		SectionEvent{},
		ReviewEvent{},
		ClosedEvent{},
	}
	want := []string{"stage", "preview", "tool", "gate", "section", "review", "closed"}
	for i, ev := range events {
		if got := ev.eventType(); got != want[i] {
			t.Errorf("event %d kind = %q, want %q", i, got, want[i])
		}
	}

	source := []SourceEvent{
		SourceTextEvent{},
		SourceToolEvent{},
		SourceRunClosedEvent{},
	}
	wantSource := []string{"text", "tool", "closed"}
	for i, ev := range source {
		if got := ev.sourceEventType(); got != wantSource[i] {
			t.Errorf("source event %d kind = %q, want %q", i, got, wantSource[i])
		}
	}
}

// TestFailureInjectorStructuralCompat checks the engine seam and the
// manuscript seam are structurally identical, so one injector value
// serves both without an adapter.
type staticInjector struct{ err error }

// Fail returns the fixed error.
func (f staticInjector) Fail(step string) error { return f.err }

func TestFailureInjectorStructuralCompat(t *testing.T) {
	injector := staticInjector{err: nil}
	var engineSeam FailureInjector = injector
	var manuscriptSeam manuscript.FailureInjector = injector
	if engineSeam.Fail("any-step") != nil || manuscriptSeam.Fail("any-step") != nil {
		t.Fatal("static injector returned an unexpected error")
	}
}

package codemode

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/dailz1/go-agent/tool"
)

type discoveryConcreteEmbed struct {
	*GojaExecutor
	runs    int
	batches [][]string
}

func (e *discoveryConcreteEmbed) RenderAPI(tools []ToolDescriptor) (APIDocument, error) {
	e.batches = append(e.batches, descriptorNames(tools))
	return e.GojaExecutor.RenderAPI(tools)
}

func (e *discoveryConcreteEmbed) Run(ctx context.Context, req RunRequest) (RunOutcome, error) {
	e.runs++
	return e.GojaExecutor.Run(ctx, req)
}

type discoveryStaticEmbed struct{ Executor }

type discoveryBatchRecorder struct {
	Executor
	batches [][]string
}

func (e *discoveryBatchRecorder) RenderAPI(tools []ToolDescriptor) (APIDocument, error) {
	e.batches = append(e.batches, descriptorNames(tools))
	return e.Executor.RenderAPI(tools)
}

func descriptorNames(tools []ToolDescriptor) []string {
	names := make([]string, len(tools))
	for i, t := range tools {
		names[i] = t.Name
	}
	return names
}

type discoveryOptIn struct {
	discoveryConcreteEmbed
}

// Literal legacy advertisement (68bfea5), with only the long fixture
// purpose supplied separately to avoid duplicating 2,300 identical runes.
func legacyDiscoveryFixtureDescription(purpose string) string {
	return `Executes a JavaScript (ECMAScript subset; no Node APIs) script against the business tools. async function body; top-level await and return
Call business tools inside the script via tools["name"]({json object args}); each call returns a Promise of {value, content, data?, images?, status?}. Intermediate results stay in the script; only the script's return value (plus images you explicitly pass to output(value, images)) is shown to the conversation. Prefer output(value, imageRefs) for images; console.log accepts strings only.
Recoverable call failures reject the promise with {kind, message, result?}; catch them to branch. Tool names map exactly: tools["exact-registered-name"].
Catalog gen-1. Tools exposed: 2. Declarations follow.
Declaration notes: 1 schema constructs are degraded (kept conservative, originals preserved).
Business tools live on the frozen "tools" object: await tools["exact-registered-name"]({objectArgs}). Each call resolves to {value, content, data?, images?, status?}: data mirrors the tool's structured result when present, otherwise value is the content text. Recoverable failures reject with an object carrying {kind, message, result?} — catch them to branch. Call output(value, imageRef...) to attach explicitly selected images to the return; a plain return sends value only (strings become text, other JSON-compatible values are JSON-encoded; undefined, functions and cyclic objects fail the result). console.log accepts strings only. There are no file, network or timer APIs.
Declaration notes: [alpha] integer constraints are not enforced in declarations.
// ` + purpose + `
tools["alpha"](args: { "count"?: number; [k: string]: string; }): Promise<ToolValue>;
// small
tools["zeta"](args: { }): Promise<ToolValue>;
`
}

func (e *discoveryOptIn) RunWithDiscovery(ctx context.Context, req RunRequest, catalog []DiscoveryTool, rank DiscoveryRank) (RunOutcome, error) {
	// Write through the handed-out directory and notes, then use the rank
	// callback. It must still return names and descriptions from the original.
	saved := cloneDiscovery(catalog)
	catalog[0].Name = "mutated"
	catalog[0].Notes[0] = "mutated"
	matches, failure, stopped := rank("needle", 5)
	if failure != nil || stopped || len(matches) != 1 || matches[0].Name != saved[0].Name || matches[0].Description != saved[0].Description {
		return RunOutcome{}, errors.New("discovery rank did not use original snapshot")
	}
	return e.GojaExecutor.RunWithDiscovery(ctx, req, saved, rank)
}

func TestDiscoveryExecutorOptIn(t *testing.T) {
	src := tool.NewRegistry()
	src.MustRegister(&refreshTestTool{name: "zeta", description: "small"})
	alpha := diagnosticDiscoveryTool("alpha", true)
	alpha.info.Parameters.Properties["count"] = tool.Param("integer", "")
	src.MustRegister(alpha)
	g := NewGojaExecutor()
	concrete := &discoveryConcreteEmbed{GojaExecutor: g}
	recorder := &discoveryBatchRecorder{Executor: g}
	static := &discoveryStaticEmbed{Executor: recorder}
	explicit := &discoveryOptIn{discoveryConcreteEmbed: discoveryConcreteEmbed{GojaExecutor: g}}
	wantDescription := legacyDiscoveryFixtureDescription(alpha.info.Description)
	for _, tc := range []struct {
		name    string
		backend Executor
		batches *[][]string
	}{
		{"concrete embed", concrete, &concrete.batches},
		{"static embed", static, &recorder.batches},
		{"explicit without option", explicit, &explicit.batches},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := discoveryFixture(t, src, Config{DescriptionBudget: 8192}, WithExecutor(tc.backend))
			desc := ref.ToolInfo().Description
			if ref.owned.gen.discovery != nil || desc != wantDescription {
				prefix := 0
				for prefix < min(len(desc), len(wantDescription)) && desc[prefix] == wantDescription[prefix] {
					prefix++
				}
				t.Fatalf("legacy description differs at byte %d: got %q, want %q", prefix,
					desc[prefix:min(prefix+80, len(desc))], wantDescription[prefix:min(prefix+80, len(wantDescription))])
			}
			if res := runScript(t, ref.owned, `return typeof searchTools;`); res.IsError() || res.Content != "undefined" {
				t.Fatalf("legacy script: %s", res.Content)
			}
			n := utf8.RuneCountInString(wantDescription)
			_, err := Connect(t.Context(), src, tool.NewRegistry(), Config{DescriptionBudget: n - 1}, WithExecutor(tc.backend))
			wantErr := fmt.Sprintf("codemode description needs %d runes, over the %d-rune budget (WithToolFilter or a larger DescriptionBudget required)", n, n-1)
			var budget *descriptionBudgetError
			if !errors.As(err, &budget) || budget.headOnly || err.Error() != wantErr {
				t.Fatalf("legacy overflow = %v, want %q", err, wantErr)
			}
			if want := [][]string{{"alpha", "zeta"}, {"alpha", "zeta"}}; !reflect.DeepEqual(*tc.batches, want) {
				t.Fatalf("legacy batches = %v, want %v", *tc.batches, want)
			}
		})
	}
	if concrete.runs != 1 || explicit.runs != 1 {
		t.Fatalf("legacy dispatch: runs=%d/%d", concrete.runs, explicit.runs)
	}
	explicit.batches = nil
	m := discoveryFixture(t, src, Config{DescriptionBudget: 3000}, WithExecutor(explicit), WithExecutorDiscovery())
	if !reflect.DeepEqual(explicit.batches, [][]string{{"alpha"}, {"zeta"}}) ||
		!strings.Contains(m.ToolInfo().Description, "1 listed, 1 omitted") {
		t.Fatalf("opt-in singleton/omission: batches=%v", explicit.batches)
	}
	for range 2 {
		res := runScript(t, m.owned, `return [describeTool("alpha").notes.length,searchTools("needle")[0].name];`)
		if res.IsError() || res.Content != `[2,"alpha"]` {
			t.Fatal(res.Content)
		}
	}
	if len(explicit.batches) != 2 || explicit.runs != 1 || m.owned.gen.discovery[0].Notes[0] == "mutated" {
		t.Fatal("runtime used legacy entry, rendered, or modified generation notes")
	}
	exposed := tool.NewRegistry()
	_, err := Connect(t.Context(), src, exposed, Config{DescriptionBudget: 3000}, WithExecutor(static), WithExecutorDiscovery())
	if err == nil || !strings.Contains(err.Error(), "does not implement DiscoveryExecutor") || len(exposed.List()) != 0 {
		t.Fatalf("expected interface error and no registration, got %v", err)
	}
}

type omittedFailureRenderer struct {
	*GojaExecutor
	blank bool
	seen  []string
}

func (e *omittedFailureRenderer) RenderAPI(tools []ToolDescriptor) (APIDocument, error) {
	e.seen = append(e.seen, descriptorNames(tools)...)
	if len(tools) == 1 && tools[0].Name == "zeta" {
		if e.blank {
			return APIDocument{Declarations: " \n"}, nil
		}
		bad := tools[0]
		bad.InputSchema = []byte(`{"type":"array"}`)
		return e.GojaExecutor.RenderAPI([]ToolDescriptor{bad})
	}
	return e.GojaExecutor.RenderAPI(tools)
}

func TestDiscoveryRejectsBrokenOmittedRenderer(t *testing.T) {
	const budget = 3000
	src := tool.NewRegistry()
	src.MustRegister(&refreshTestTool{name: "alpha", description: "small"})
	src.MustRegister(diagnosticDiscoveryTool("zeta", true))
	ref := discoveryFixture(t, src, Config{DescriptionBudget: budget})
	if !strings.Contains(ref.owned.gen.docs.Declarations, `tools["alpha"]`) ||
		strings.Contains(ref.owned.gen.docs.Declarations, `tools["zeta"]`) ||
		!strings.Contains(ref.ToolInfo().Description, "1 listed, 1 omitted") {
		t.Fatal("control generation must inline only alpha")
	}
	for _, name := range []string{"blank declaration", "render API"} {
		t.Run(name, func(t *testing.T) {
			exposed := tool.NewRegistry()
			renderer := &omittedFailureRenderer{GojaExecutor: NewGojaExecutor(), blank: name == "blank declaration"}
			_, err := Connect(t.Context(), src, exposed, Config{DescriptionBudget: budget}, WithExecutor(renderer), WithExecutorDiscovery())
			if err == nil || !strings.Contains(err.Error(), name) || len(exposed.List()) != 0 ||
				!reflect.DeepEqual(renderer.seen, []string{"alpha", "zeta"}) {
				t.Fatalf("expected omitted renderer failure and no registration; order=%v, err=%v", renderer.seen, err)
			}
		})
	}
}

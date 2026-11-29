package toolsearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"reflect"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/tool"
)

type registryState struct {
	owned   map[string]*forwardTool
	handles map[string]tool.Tool
	infos   []tool.ToolInfo
}

func snapshotState(s *Search) registryState {
	state := registryState{
		owned: maps.Clone(s.owned), handles: make(map[string]tool.Tool),
		infos: s.exposed.List(),
	}
	for _, info := range state.infos {
		state.handles[info.Name], _ = s.exposed.Get(info.Name)
	}
	return state
}

// assertState pins identity, not just content: owned wrappers and exposed
// handles must be the same pointers as the snapshot, so a copied-but-equal
// forwardTool swapped into owned would fail here.
func assertState(t *testing.T, s *Search, want registryState) {
	t.Helper()
	if got := sortedOwnedNames(s.owned); !equalStrings(got, sortedOwnedNames(want.owned)) {
		t.Fatalf("owned names changed:\n got %v\nwant %v", got, sortedOwnedNames(want.owned))
	}
	for name, wrapper := range want.owned {
		if s.owned[name] != wrapper {
			t.Fatalf("owned wrapper identity changed for %q", name)
		}
	}
	if got := s.exposed.List(); !reflect.DeepEqual(got, want.infos) {
		t.Fatalf("exposed infos changed:\n got %+v\nwant %+v", got, want.infos)
	}
	for name, handle := range want.handles {
		if current, ok := s.exposed.Get(name); !ok || current != handle {
			t.Fatalf("exposed handle identity changed for %q", name)
		}
	}
}

type applyBatch struct {
	removed []string
	added   []string
}

func spyApply(t *testing.T) *[]applyBatch {
	t.Helper()
	old := applyHook
	var batches []applyBatch
	applyHook = func(r *tool.Registry, removed []string, added []tool.Tool) error {
		batch := applyBatch{removed: append([]string(nil), removed...)}
		for _, entry := range added {
			batch.added = append(batch.added, entry.Info().Name)
		}
		batches = append(batches, batch)
		return r.Apply(removed, added)
	}
	t.Cleanup(func() { applyHook = old })
	return &batches
}

func mustReplace(t *testing.T, r *tool.Registry, entry tool.Tool) {
	t.Helper()
	if err := r.Replace(entry); err != nil {
		t.Fatal(err)
	}
}

func loadNames(t *testing.T, s *Search, st tool.Tool, names ...string) {
	t.Helper()
	for _, name := range names {
		s.source.MustRegister(newStub(name, "catalog "+name))
		if result := callSearch(t, st, `{"query":"`+name+`"}`); result.IsError() {
			t.Fatal(result.Content)
		}
	}
}

func refreshOK(t *testing.T, s *Search) *RefreshSummary {
	t.Helper()
	summary, err := s.Refresh(context.Background())
	if err != nil || summary == nil {
		t.Fatalf("Refresh = %+v, %v", summary, err)
	}
	return summary
}

func TestRefreshRemovesAndUpdatesOnlyTrackedNames(t *testing.T) {
	for _, field := range []string{"description", "parameters", "approval"} {
		t.Run(field, func(t *testing.T) {
			var logs bytes.Buffer
			s, exposed, st := connectTest(t, WithLogger(slog.New(slog.NewJSONHandler(&logs, nil))))
			loadNames(t, s, st, "alpha", "beta")
			old := s.owned["beta"]
			s.source.Unregister("alpha")
			changed := newStub("beta", "catalog beta")
			switch field {
			case "description":
				changed.info.Description = "updated beta"
			case "parameters":
				changed.info.Parameters.Properties["path"] = tool.Param("string", "path")
			case "approval":
				changed.info.RequiresApproval = true
			}
			mustReplace(t, s.source, changed)
			// Refresh ignores both untracked names and the search catalog budget.
			s.source.MustRegister(newStub("unloaded", strings.Repeat("x", defaultCatalogLimit+1)))
			batches := spyApply(t)
			logs.Reset()
			got := refreshOK(t, s)
			want := &RefreshSummary{Removed: []string{"alpha"}, Updated: []string{"beta"}}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("summary = %+v, want %+v", got, want)
			}
			if len(*batches) != 1 || !equalStrings((*batches)[0].removed, []string{"alpha", "beta"}) ||
				!equalStrings((*batches)[0].added, []string{"beta"}) {
				t.Fatalf("batches = %+v", *batches)
			}
			current, _ := exposed.Get("beta")
			if current == tool.Tool(old) || current != tool.Tool(s.owned["beta"]) ||
				!reflect.DeepEqual(current.Info(), s.source.List()[0]) {
				t.Fatalf("beta did not receive the complete new frozen definition: %+v", current.Info())
			}
			if len(s.owned) != 1 || len(exposed.List()) != 2 || logs.Len() != 0 {
				t.Fatalf("owned=%v exposed=%v logs=%s", sortedOwnedNames(s.owned), names(exposed.List()), &logs)
			}
			encoded, err := json.Marshal(got)
			if err != nil || string(encoded) != `{"removed":["alpha"],"updated":["beta"]}` {
				t.Fatalf("summary JSON = %s, %v", encoded, err)
			}
		})
	}
}

func TestRefreshConflictsPrecedeSourceRemoval(t *testing.T) {
	for _, vanished := range []bool{false, true} {
		t.Run(map[bool]string{false: "source present", true: "source vanished"}[vanished], func(t *testing.T) {
			s, exposed, st := connectTest(t, WithLogger(nil))
			loadNames(t, s, st, "alpha", "beta", "delta")
			host := newStub("alpha", "host replacement")
			mustReplace(t, exposed, host)
			exposed.Unregister("beta")
			if vanished {
				s.source.Unregister("alpha")
				s.source.Unregister("beta")
			}
			mustReplace(t, s.source, newStub("delta", "changed"))
			batches := spyApply(t)
			got := refreshOK(t, s)
			want := &RefreshSummary{Updated: []string{"delta"}, Conflicts: []string{"alpha", "beta"}}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("summary = %+v, want %+v", got, want)
			}
			if len(*batches) != 1 || !equalStrings((*batches)[0].removed, []string{"delta"}) ||
				!equalStrings(sortedOwnedNames(s.owned), []string{"delta"}) {
				t.Fatalf("batches=%+v owned=%v", *batches, sortedOwnedNames(s.owned))
			}
			if current, _ := exposed.Get("alpha"); current != host {
				t.Fatal("host replacement overwritten")
			}
			if _, ok := exposed.Get("beta"); ok {
				t.Fatal("host removal undone")
			}
			if !vanished {
				if result := callSearch(t, st, `{"query":"beta"}`); result.IsError() {
					t.Fatalf("empty slot could not be searched again: %s", result.Content)
				}
				if result := callSearch(t, st, `{"query":"alpha"}`); !result.IsError() {
					t.Fatal("host slot was reclaimed")
				}
			}
		})
	}
}

func TestRefreshApplyFailureRecomputesEntirePlan(t *testing.T) {
	s, exposed, st := connectTest(t, WithLogger(nil))
	loadNames(t, s, st, "alpha", "beta", "delta")
	s.source.Unregister("alpha")
	host := newStub("beta", "host")
	mustReplace(t, exposed, host)
	mustReplace(t, s.source, newStub("delta", "first update"))
	before := snapshotState(s)
	sentinel := errors.New("refresh apply sentinel")
	oldApply := applyHook
	applyHook = func(*tool.Registry, []string, []tool.Tool) error { return sentinel }
	t.Cleanup(func() { applyHook = oldApply })
	summary, err := s.Refresh(context.Background())
	if summary != nil || !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "apply toolsearch refresh") {
		t.Fatalf("Refresh = %+v, %v", summary, err)
	}
	assertState(t, s, before)
	s.source.MustRegister(newStub("alpha", "catalog alpha"))
	mustReplace(t, s.source, newStub("delta", "latest update"))
	s.source.MustRegister(newStub("untracked", "new"))
	applyHook = oldApply
	got := refreshOK(t, s)
	if !reflect.DeepEqual(got, &RefreshSummary{Updated: []string{"delta"}, Conflicts: []string{"beta"}}) {
		t.Fatalf("retry summary = %+v", got)
	}
	if s.owned["alpha"] != before.owned["alpha"] || s.owned["delta"].Info().Description != "latest update" {
		t.Fatal("retry replayed old removal or stale metadata")
	}
	if current, _ := exposed.Get("beta"); current != host {
		t.Fatal("retry overwrote host")
	}
}

// Planner-only evidence: malformed metadata cannot enter a valid Registry.
// Public Refresh failure atomicity is tested through the Apply seam above.
func TestRefreshPlannerEncodingFailure(t *testing.T) {
	s, _, st := connectTest(t, WithLogger(nil))
	loadNames(t, s, st, "alpha", "beta", "delta")
	s.source.Unregister("alpha")
	s.exposed.Unregister("beta")
	before := snapshotState(s)
	invalid := newStub("delta", "invalid").info
	invalid.Parameters.Keywords = []tool.SchemaKeyword{{Name: "default", Value: json.RawMessage(`!`)}}
	batches := spyApply(t)
	plan, err := planRefresh([]tool.ToolInfo{invalid}, s.owned, s.exposed.Get)
	var syntax *json.SyntaxError
	if plan != nil || !errors.As(err, &syntax) || !strings.Contains(err.Error(), `marshal toolsearch tool "delta"`) {
		t.Fatalf("plan = %+v, error = %v", plan, err)
	}
	if len(*batches) != 0 {
		t.Fatalf("planner called Apply: %+v", *batches)
	}
	assertState(t, s, before)
	_, soft := planPublication(s, []rankedTool{{name: "delta", info: invalid}}, s.owned)
	if soft == nil || !soft.IsError() || !strings.Contains(soft.Content, `cannot load "delta"`) {
		t.Fatalf("candidate encoding error = %+v", soft)
	}
	assertState(t, s, before)
}

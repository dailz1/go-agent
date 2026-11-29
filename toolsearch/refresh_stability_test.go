package toolsearch

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/tool"
)

func TestReconciliationSemanticStability(t *testing.T) {
	cases := []struct {
		name    string
		before  string
		after   string
		changed bool
	}{
		{"number spelling", `1`, `1.0`, false},
		{"object order", `{"a":1,"b":2}`, `{"b":2.0,"a":1.0}`, false},
		{"large integer spelling", `9007199254740993`, `9007199254740993.0`, false},
		{"large integer change", `9007199254740993`, `9007199254740992`, true},
		{"array order", `[1,2]`, `[2,1]`, true},
	}
	for _, refresh := range []bool{false, true} {
		for _, tc := range cases {
			method := "search/"
			if refresh {
				method = "refresh/"
			}
			t.Run(method+tc.name, func(t *testing.T) {
				s, exposed, st := connectTest(t, WithLogger(nil))
				entry := func(raw string) *stubTool {
					stub := newStub("alpha", "alpha")
					stub.info.Parameters.Keywords = []tool.SchemaKeyword{{Name: "default", Value: json.RawMessage(raw)}}
					return stub
				}
				s.source.MustRegister(entry(tc.before))
				if result := callSearch(t, st, `{"query":"alpha"}`); result.IsError() {
					t.Fatal(result.Content)
				}
				before := snapshotState(s)
				replacement := entry(tc.after)
				replacement.run = func(context.Context, json.RawMessage) (*tool.ToolResult, error) {
					return tool.NewTextResult("new implementation"), nil
				}
				mustReplace(t, s.source, replacement)
				batches := spyApply(t)
				if refresh {
					want := &RefreshSummary{}
					if tc.changed {
						want.Updated = []string{"alpha"}
					}
					if got := refreshOK(t, s); !reflect.DeepEqual(got, want) {
						t.Fatalf("summary = %+v, want %+v", got, want)
					}
				} else if result := callSearch(t, st, `{"query":"alpha"}`); result.IsError() {
					t.Fatal(result.Content)
				}
				if !tc.changed {
					assertState(t, s, before)
					if len(*batches) != 0 {
						t.Fatalf("equivalent definitions called Apply: %+v", *batches)
					}
				} else if len(*batches) != 1 || s.owned["alpha"] == before.owned["alpha"] {
					t.Fatalf("real change was not published: %+v", *batches)
				}
				current, _ := exposed.Get("alpha")
				result, err := current.Execute(context.Background(), json.RawMessage(`{}`))
				if err != nil || result.IsError() || result.Content != "new implementation" {
					t.Fatalf("live source forwarding = %+v, %v", result, err)
				}
			})
		}
	}
}

func TestRefreshStableIgnoresUntrackedBudget(t *testing.T) {
	s, _, st := connectTest(t, WithCatalogLimit(30), WithLogger(nil))
	loadNames(t, s, st, "alpha")
	s.source.MustRegister(newStub("untracked", strings.Repeat("x", 31)))
	before := snapshotState(s)
	batches := spyApply(t)
	if got := refreshOK(t, s); !reflect.DeepEqual(got, &RefreshSummary{}) {
		t.Fatalf("stable summary = %+v", got)
	}
	if len(*batches) != 0 {
		t.Fatalf("stable Refresh called Apply: %+v", *batches)
	}
	assertState(t, s, before)
}

func TestRefreshPureConflictsSkipsApply(t *testing.T) {
	s, exposed, st := connectTest(t, WithLogger(nil))
	loadNames(t, s, st, "alpha", "beta")
	host := newStub("alpha", "host")
	mustReplace(t, exposed, host)
	exposed.Unregister("beta")
	batches := spyApply(t)
	got := refreshOK(t, s)
	if !reflect.DeepEqual(got, &RefreshSummary{Conflicts: []string{"alpha", "beta"}}) ||
		len(*batches) != 0 || len(s.owned) != 0 {
		t.Fatalf("summary=%+v batches=%+v owned=%v", got, *batches, sortedOwnedNames(s.owned))
	}
	if current, _ := exposed.Get("alpha"); current != host {
		t.Fatal("host replacement changed")
	}
	if _, ok := exposed.Get("beta"); ok {
		t.Fatal("empty slot restored")
	}
}

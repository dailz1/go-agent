package toolsearch

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"reflect"
	"strings"
	"testing"
)

func loadLog(t *testing.T, logs *bytes.Buffer) map[string]any {
	t.Helper()
	var record map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &record); err != nil {
		t.Fatalf("expected exactly one JSON log: %v\n%s", err, logs)
	}
	return record
}

func TestSearchReclaimsVanishedNames(t *testing.T) {
	for _, mode := range []string{"add", "zero hit", "empty source"} {
		t.Run(mode, func(t *testing.T) {
			var logs bytes.Buffer
			s, exposed, st := connectTest(t, WithMaxLoaded(1),
				WithLogger(slog.New(slog.NewJSONHandler(&logs, nil))))
			loadNames(t, s, st, "alpha")
			s.source.Unregister("alpha")
			query := "missing"
			switch mode {
			case "add":
				s.source.MustRegister(newStub("beta", "beta"))
				query = "beta"
			case "zero hit":
				s.source.MustRegister(newStub("beta", "beta"))
			}
			batches := spyApply(t)
			logs.Reset()
			result := callSearch(t, st, `{"query":"`+query+`"}`)
			if result.IsError() {
				t.Fatal(result.Content)
			}
			out := decodeOutput(t, result)
			wantAdded := []string(nil)
			wantTotal := float64(0)
			wantMessage := "No matching tools; try different task keywords."
			if mode == "add" {
				wantAdded = []string{"beta"}
				wantTotal = 1
				wantMessage = "Tools are available next round; use their advertised schemas."
				if len(out.Matches) != 1 || out.Matches[0].Name != "beta" || !out.Matches[0].NewlyLoaded {
					t.Fatalf("matches = %+v", out.Matches)
				}
			} else if len(out.Matches) != 0 {
				t.Fatalf("empty search matches = %+v", out.Matches)
			}
			if mode == "empty source" {
				wantMessage = "No deferred tools are available."
			}
			if out.Message != wantMessage || len(*batches) != 1 ||
				!equalStrings((*batches)[0].removed, []string{"alpha"}) ||
				!equalStrings((*batches)[0].added, wantAdded) {
				t.Fatalf("result=%+v batches=%+v", out, *batches)
			}
			if _, ok := exposed.Get("alpha"); ok || s.owned["alpha"] != nil {
				t.Fatal("vanished alpha still loaded")
			}
			record := loadLog(t, &logs)
			if record["msg"] != "toolsearch loaded" || record["loaded_total"] != wantTotal ||
				!reflect.DeepEqual(record["removed_names"], []any{"alpha"}) {
				t.Fatalf("log = %+v", record)
			}
		})
	}
}

func TestSearchSilentlyDetracksHostSlots(t *testing.T) {
	for _, takeover := range []bool{false, true} {
		for _, delta := range []bool{false, true} {
			label := "empty"
			if takeover {
				label = "takeover"
			}
			if delta {
				label += " with delta"
			}
			t.Run(label, func(t *testing.T) {
				var logs bytes.Buffer
				s, exposed, st := connectTest(t, WithLogger(slog.New(slog.NewJSONHandler(&logs, nil))))
				loadNames(t, s, st, "alpha", "beta")
				s.source.Unregister("alpha")
				host := newStub("alpha", "host")
				if takeover {
					mustReplace(t, exposed, host)
				} else {
					exposed.Unregister("alpha")
				}
				if delta {
					s.source.Unregister("beta")
					s.source.MustRegister(newStub("gamma", "gamma"))
				}
				before, existed := exposed.Get("alpha")
				logs.Reset()
				batches := spyApply(t)
				result := callSearch(t, st, `{"query":"gamma"}`)
				if result.IsError() || s.owned["alpha"] != nil {
					t.Fatalf("silent de-track = %s, owned=%v", result.Content, sortedOwnedNames(s.owned))
				}
				if current, exists := exposed.Get("alpha"); exists != existed || current != before {
					t.Fatal("host slot changed")
				}
				if !delta {
					if len(*batches) != 0 || logs.Len() != 0 {
						t.Fatalf("pure de-track batches=%+v logs=%s", *batches, &logs)
					}
				} else {
					if len(*batches) != 1 || !equalStrings((*batches)[0].removed, []string{"beta"}) {
						t.Fatalf("batch = %+v", *batches)
					}
					if record := loadLog(t, &logs); !reflect.DeepEqual(record["removed_names"], []any{"beta"}) {
						t.Fatalf("host slot incorrectly reported unloaded: %+v", record)
					}
				}
			})
		}
	}
}

func TestSearchAbandonsAllCleanupOnSoftFailure(t *testing.T) {
	for _, mode := range []string{"owned takeover", "owned empty", "unowned collision", "budget", "tokens", "capacity", "arguments"} {
		t.Run(mode, func(t *testing.T) {
			var logs bytes.Buffer
			s, exposed, st := connectTest(t, WithMaxLoaded(3), WithCatalogLimit(200),
				WithLogger(slog.New(slog.NewJSONHandler(&logs, nil))))
			loadNames(t, s, st, "alpha", "beta", "delta")
			s.source.Unregister("alpha")
			s.source.Unregister("beta")
			mustReplace(t, exposed, newStub("beta", "host"))
			query := `{"query":"target"}`
			want := ""
			switch mode {
			case "owned takeover":
				mustReplace(t, exposed, newStub("delta", "host"))
				query, want = `{"query":"delta"}`, "taken over or removed outside"
			case "owned empty":
				exposed.Unregister("delta")
				query, want = `{"query":"delta"}`, "taken over or removed outside"
			case "unowned collision":
				s.source.MustRegister(newStub("gamma", "target"))
				exposed.MustRegister(newStub("gamma", "host"))
				want = "registered outside"
			case "budget":
				s.source.MustRegister(newStub("gamma", strings.Repeat("target ", 40)))
				want = "exceeding the 200 limit"
			case "tokens":
				query, want = `{"query":"the and"}`, "no search tokens"
			case "capacity":
				for _, name := range []string{"gamma", "epsilon", "zeta"} {
					s.source.MustRegister(newStub(name, "target"))
				}
				want = "MaxLoaded"
			case "arguments":
				query, want = `{"query":" "}`, "non-empty string"
			}
			before := snapshotState(s)
			batches := spyApply(t)
			logs.Reset()
			result := callSearch(t, st, query)
			if !result.IsError() || !strings.Contains(result.Content, want) {
				t.Fatalf("search = %q, want soft error containing %q", result.Content, want)
			}
			assertState(t, s, before)
			if len(*batches) != 0 || logs.Len() != 0 {
				t.Fatalf("abandoned plan batches=%+v logs=%s", *batches, &logs)
			}
		})
	}
}

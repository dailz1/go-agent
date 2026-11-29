package toolsearch

import (
	"bytes"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/tool"
)

func TestSearchApplyFailureRecomputesCleanupAndCandidates(t *testing.T) {
	var logs bytes.Buffer
	s, exposed, st := connectTest(t, WithLogger(slog.New(slog.NewJSONHandler(&logs, nil))))
	loadNames(t, s, st, "alpha", "beta", "delta")
	s.source.Unregister("alpha")
	s.source.Unregister("beta")
	host := newStub("beta", "host")
	mustReplace(t, exposed, host)
	s.source.MustRegister(newStub("charlie", "target"))
	mustReplace(t, s.source, newStub("delta", "target first"))
	before := snapshotState(s)
	logs.Reset()
	sentinel := errors.New("search apply sentinel")
	oldApply := applyHook
	var removed, added []string
	applyHook = func(_ *tool.Registry, drops []string, tools []tool.Tool) error {
		removed = append(removed, drops...)
		for _, entry := range tools {
			added = append(added, entry.Info().Name)
		}
		return sentinel
	}
	t.Cleanup(func() { applyHook = oldApply })
	result := callSearch(t, st, `{"query":"target"}`)
	if !result.IsError() || !strings.Contains(result.Content, sentinel.Error()) ||
		!sameNames(removed, []string{"alpha", "delta"}) ||
		!sameNames(added, []string{"charlie", "delta"}) {
		t.Fatalf("search=%q removed=%v added=%v", result.Content, removed, added)
	}
	assertState(t, s, before)
	if logs.Len() != 0 {
		t.Fatalf("failed publication logged success: %s", &logs)
	}

	s.source.MustRegister(newStub("alpha", "catalog alpha"))
	s.source.Unregister("charlie")
	s.source.MustRegister(newStub("epsilon", "target"))
	mustReplace(t, s.source, newStub("delta", "target latest"))
	applyHook = oldApply
	batches := spyApply(t)
	result = callSearch(t, st, `{"query":"target"}`)
	if result.IsError() {
		t.Fatal(result.Content)
	}
	if len(*batches) != 1 || !equalStrings((*batches)[0].removed, []string{"delta"}) ||
		!sameNames((*batches)[0].added, []string{"delta", "epsilon"}) {
		t.Fatalf("retry batches=%+v", *batches)
	}
	if s.owned["alpha"] != before.owned["alpha"] || s.owned["beta"] != nil ||
		s.owned["charlie"] != nil || s.owned["epsilon"] == nil ||
		s.owned["delta"].Info().Description != "target latest" {
		t.Fatalf("retry owned = %+v", s.owned)
	}
	if current, _ := exposed.Get("beta"); current != host {
		t.Fatal("host slot overwritten on retry")
	}
	record := loadLog(t, &logs)
	if !reflect.DeepEqual(record["tool_names"], []any{"epsilon"}) ||
		!reflect.DeepEqual(record["refreshed_names"], []any{"delta"}) ||
		record["removed_names"] != nil || record["loaded_total"] != float64(3) {
		t.Fatalf("retry log=%+v", record)
	}
}

func TestSearchMergesRemovalUpdateAndLoadWithSortedLog(t *testing.T) {
	var logs bytes.Buffer
	s, exposed, st := connectTest(t, WithLogger(slog.New(slog.NewJSONHandler(&logs, nil))))
	loadNames(t, s, st, "alpha", "beta", "delta", "epsilon")
	s.source.Unregister("alpha")
	s.source.Unregister("delta")
	mustReplace(t, s.source, newStub("beta", "target target"))
	mustReplace(t, s.source, newStub("epsilon", "target target target"))
	s.source.MustRegister(newStub("gamma", "target"))
	s.source.MustRegister(newStub("zeta", "target target"))
	batches := spyApply(t)
	logs.Reset()
	result := callSearch(t, st, `{"query":"target"}`)
	if result.IsError() {
		t.Fatal(result.Content)
	}
	if len(*batches) != 1 ||
		!sameNames((*batches)[0].removed, []string{"alpha", "beta", "delta", "epsilon"}) ||
		!sameNames((*batches)[0].added, []string{"beta", "epsilon", "gamma", "zeta"}) {
		t.Fatalf("batches=%+v", *batches)
	}
	record := loadLog(t, &logs)
	if !reflect.DeepEqual(record["tool_names"], []any{"gamma", "zeta"}) ||
		!reflect.DeepEqual(record["refreshed_names"], []any{"beta", "epsilon"}) ||
		!reflect.DeepEqual(record["removed_names"], []any{"alpha", "delta"}) ||
		record["loaded_total"] != float64(4) {
		t.Fatalf("log=%+v", record)
	}
	if !equalStrings(sortedOwnedNames(s.owned), []string{"beta", "epsilon", "gamma", "zeta"}) ||
		!equalStrings(names(exposed.List()), []string{"beta", "epsilon", "gamma", DefaultToolName, "zeta"}) {
		t.Fatalf("owned=%v exposed=%v", sortedOwnedNames(s.owned), names(exposed.List()))
	}
}

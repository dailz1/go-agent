package codemode

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/dailz1/go-agent/tool"
)

type gojaDiscoveryOptIn struct{ *GojaExecutor }

func TestAutoRefreshWithDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name         string
		headOverflow bool
	}{{"declaration growth", false}, {"head overflow", true}} {
		t.Run(tc.name, func(t *testing.T) {
			src, exposed := tool.NewRegistry(), tool.NewRegistry()
			var original tool.Tool = &refreshTestTool{name: "work", description: "short", property: "old"}
			var next tool.Tool = &refreshTestTool{name: "work", description: "new " + strings.Repeat("x", 6400), property: "new"}
			budget := 3200
			if tc.headOverflow {
				for i := range 9 {
					src.MustRegister(diagnosticDiscoveryTool(fmt.Sprintf("tool%02d", i), true))
				}
				original, next = diagnosticDiscoveryTool("work", false), diagnosticDiscoveryTool("work", true)
			}
			src.MustRegister(original)
			opts := []Option{WithExecutor(&gojaDiscoveryOptIn{NewGojaExecutor()}), WithExecutorDiscovery()}
			if tc.headOverflow {
				ref := discoveryFixture(t, src, Config{DescriptionBudget: budget}, opts...)
				if ref.owned.gen.docs.Declarations != "" || len(ref.owned.gen.docs.Diagnostics) != 9 {
					t.Fatal("expected nine diagnostics and no inline declarations")
				}
				budget = utf8.RuneCountInString(ref.ToolInfo().Description)
			}
			trace, clock := newHostTrace(), newManualClock()
			events := make(chan CallEvent, 64)
			m, err := connectWithRuntime(t.Context(), src, exposed, Config{DescriptionBudget: budget},
				hostRuntime{Clock: clock, Events: trace},
				append(opts, WithAutoRefresh(), WithCallObserver(func(e CallEvent) { events <- e }))...)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(m.Close)
			old := m.owned
			if err := src.Replace(next); err != nil {
				t.Fatal(err)
			}
			refreshText(t, refreshSubmit(t, old, refreshCatch, old.gen.version), "catalog_stale")
			trace.until(t, "auto_refresh_timer_created", "", 1)
			clock.Advance(autoRefreshWindow)
			trace.until(t, "after_auto_refresh_attempt", "", 1)
			m.Close() // joins the observer, permitting a non-timed negative assertion
			var failures []CallEvent
			for len(events) != 0 {
				if e := <-events; e.State == CallRefreshFailed {
					failures = append(failures, e)
				}
			}
			if tc.headOverflow {
				if len(failures) != 1 || m.owned != old {
					t.Fatalf("fixed-head overflow: events=%v, gen=%s", failures, m.owned.gen.version)
				}
				refreshFailureEvent(t, failures[0], m.name, "catalog exceeds DescriptionBudget")
			} else if len(failures) != 0 || m.owned == old || !strings.Contains(m.owned.gen.description, "0 listed, 1 omitted") {
				t.Fatalf("declaration growth: events=%v, gen=%s", failures, m.owned.gen.version)
			}
		})
	}
}

type snapshotDiscoveryExecutor struct {
	*GojaExecutor
	entered chan struct{}
	gate    <-chan struct{}
}

func (e *snapshotDiscoveryExecutor) RunWithDiscovery(ctx context.Context, req RunRequest, catalog []DiscoveryTool, rank DiscoveryRank) (RunOutcome, error) {
	e.entered <- struct{}{}
	select {
	case <-e.gate:
	case <-ctx.Done():
		return RunOutcome{}, ctx.Err()
	}
	if _, f := req.Host.Submit("c", []byte(`{}`)); f == nil || f.Kind != FailureNotFound {
		return RunOutcome{}, fmt.Errorf("direct submit for new name did not return not_found: %v", f)
	}
	return e.GojaExecutor.RunWithDiscovery(ctx, req, catalog, rank)
}

func TestDiscoverySnapshotAndStaleness(t *testing.T) {
	src, exposed := tool.NewRegistry(), tool.NewRegistry()
	src.MustRegister(&refreshTestTool{name: "b", description: "legacy", property: "old"})
	gate, release := testGate(t)
	defer release()
	trace := newHostTrace()
	exec := &snapshotDiscoveryExecutor{GojaExecutor: NewGojaExecutor(), entered: make(chan struct{}, 1), gate: gate}
	m, err := connectWithRuntime(t.Context(), src, exposed, Config{}, hostRuntime{Clock: newManualClock(), Events: trace},
		WithExecutor(exec), WithExecutorDiscovery(), WithAutoRefresh())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	old := m.owned
	reply := executeAsync(t.Context(), old, backgroundRunArgs(`
		const result = [searchTools("legacy")[0].name, describeTool("b").description, typeof tools.c];
		try { describeTool("c"); } catch (e) { result[3] = e.kind; }
		return result;`, old.gen.version))
	receive(t, exec.entered)
	src.MustRegister(&refreshTestTool{name: "c", description: "modern"})
	if err := src.Replace(&refreshTestTool{name: "b", description: "modern", property: "new"}); err != nil {
		t.Fatal(err)
	}
	if err := m.Refresh(); err != nil {
		t.Fatal(err)
	}
	release()
	refreshText(t, receive(t, reply), `["b","legacy","undefined","not_found"]`)
	m.lifeWG.Wait()
	if count, _ := trace.count("before_auto_refresh_notify_send", ""); count != 0 {
		t.Fatalf("not_found triggered %d refresh notifications", count)
	}
	res := runScript(t, old, `try { await tools.b({old:"x"}); } catch (e) { return [e.kind,describeTool("b").description]; }`)
	if res.IsError() || res.Content != `["catalog_stale","legacy"]` {
		t.Fatalf("old snapshot and live schema: %s", res.Content)
	}
}

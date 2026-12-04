package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dailz1/go-agent/tool"
)

type refreshTestTool struct {
	name, property, description, result string
	approval                            bool
	wrongName                           atomic.Bool
	calls                               atomic.Int32
	gate                                <-chan struct{}
	entered                             chan struct{}
}

func (x *refreshTestTool) Info() tool.ToolInfo {
	name := x.name
	if x.wrongName.Load() {
		name += "_changed"
	}
	params := tool.NewParameterSchema()
	if x.property != "" {
		params.Properties[x.property] = tool.Property{Type: "string"}
		params.Required = []string{x.property}
	}
	return tool.ToolInfo{Name: name, Description: x.description, Parameters: params, RequiresApproval: x.approval}
}

func (x *refreshTestTool) Execute(ctx context.Context, _ json.RawMessage) (*tool.ToolResult, error) {
	x.calls.Add(1)
	if x.entered != nil {
		x.entered <- struct{}{}
		select {
		case <-x.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return tool.NewTextResult(x.result), nil
}

type refreshTestExecutor struct {
	Executor
	builds, active, peak atomic.Int32
	render               func(int32) error
}

func (x *refreshTestExecutor) RenderAPI(descs []ToolDescriptor) (APIDocument, error) {
	n := x.builds.Add(1)
	active := x.active.Add(1)
	defer x.active.Add(-1)
	for peak := x.peak.Load(); active > peak; peak = x.peak.Load() {
		if x.peak.CompareAndSwap(peak, active) {
			break
		}
	}
	if x.render != nil {
		if err := x.render(n); err != nil {
			return APIDocument{}, err
		}
	}
	return x.Executor.RenderAPI(descs)
}

type refreshFixture struct {
	m               *CodeMode
	old             *runCodeTool
	source, exposed *tool.Registry
	clock           *manualClock
	trace           *hostTrace
	exec            *refreshTestExecutor
	original        *refreshTestTool
	events          chan CallEvent
}

func newRefreshFixture(ex Executor) *refreshFixture {
	if ex == nil {
		ex = NewGojaExecutor()
	}
	return &refreshFixture{
		source: tool.NewRegistry(), exposed: tool.NewRegistry(),
		clock: newManualClock(), trace: newHostTrace(),
		exec: &refreshTestExecutor{Executor: ex}, events: make(chan CallEvent, 128),
		original: &refreshTestTool{name: "work", property: "old", result: "old", approval: true},
	}
}

func (f *refreshFixture) connect(t *testing.T, cfg Config, opts ...Option) {
	t.Helper()
	f.source.MustRegister(f.original)
	opts = append([]Option{
		WithExecutor(f.exec),
		WithCallObserver(func(ev CallEvent) { f.events <- ev }),
	}, opts...)
	m, err := connectWithRuntime(t.Context(), f.source, f.exposed, cfg, hostRuntime{Clock: f.clock, Events: f.trace}, opts...)
	if err != nil {
		t.Fatal(err)
	}
	f.m = m
	f.old = f.wrapper(t).(*runCodeTool)
}

func (f *refreshFixture) wrapper(t *testing.T) tool.Tool {
	t.Helper()
	w, ok := f.exposed.Get(f.m.name)
	if !ok {
		t.Fatal("missing run_code")
	}
	return w
}

func (f *refreshFixture) replace(t *testing.T, x *refreshTestTool) {
	t.Helper()
	if err := f.source.Replace(x); err != nil {
		t.Fatal(err)
	}
}

func (f *refreshFixture) drift(t *testing.T) *refreshTestTool {
	t.Helper()
	x := &refreshTestTool{name: "work", property: "newKey", result: "healed"}
	f.replace(t, x)
	return x
}

const refreshCatch = `try { await tools.work({old:"x"}); return "ran"; } catch (e) { return e.kind; }`

func refreshSubmit(t *testing.T, w *runCodeTool, code, version string) toolReply {
	t.Helper()
	return receive(t, executeAsync(t.Context(), w, backgroundRunArgs(code, version)))
}

func refreshText(t *testing.T, got toolReply, want string) {
	t.Helper()
	if got.err != nil || got.result == nil || got.result.IsError() || got.result.Content != want {
		t.Fatalf("want %q, got %+v / %v", want, got.result, got.err)
	}
}

func (f *refreshFixture) stale(t *testing.T) {
	t.Helper()
	refreshText(t, refreshSubmit(t, f.old, refreshCatch, f.old.gen.version), "catalog_stale")
	f.m.lifeWG.Wait()
}

func (f *refreshFixture) event(t *testing.T, state CallState) CallEvent {
	t.Helper()
	for {
		ev := receive(t, f.events)
		if ev.State == state {
			return ev
		}
	}
}

func (f *refreshFixture) advanceWindow(t *testing.T, n int) {
	t.Helper()
	f.trace.until(t, "auto_refresh_timer_created", "", n)
	f.clock.Advance(500 * time.Millisecond)
}

func (f *refreshFixture) published(t *testing.T, n int, release func(), old tool.Tool) *runCodeTool {
	t.Helper()
	f.trace.until(t, "after_refresh_replace_before_get", "", n)
	w := f.wrapper(t).(*runCodeTool)
	if w == old {
		t.Fatal("refresh did not publish a new wrapper")
	}
	release()
	if f.m.CatalogVersion() != w.gen.version {
		t.Fatal("published wrapper not recorded by instance")
	}
	return w
}

func refreshEntryRejected(t *testing.T, got toolReply) {
	t.Helper()
	if got.err != nil || got.result == nil || !got.result.IsError() ||
		!strings.Contains(got.result.Content, "re-read the run_code description") {
		t.Fatalf("expected entry rejection, got %+v / %v", got.result, got.err)
	}
}

func TestAutoRefreshTriggers(t *testing.T) {
	testAutoRefreshTriggers(t, nil)
}

func testAutoRefreshTriggers(t *testing.T, ex Executor) {
	for _, tc := range []struct {
		name                    string
		auto, background, wrong bool
	}{
		{name: "off_foreground"},
		{name: "off_post_yield", background: true},
		{name: "schema_foreground", auto: true},
		{name: "schema_post_yield", auto: true, background: true},
		{name: "name_foreground", auto: true, wrong: true},
		{name: "name_post_yield", auto: true, background: true, wrong: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRefreshFixture(ex)
			defer func() {
				if f.m != nil {
					f.m.Close()
				}
			}()
			var approvals atomic.Int32
			opts := []Option{WithApproval(func(tool.ToolInfo, json.RawMessage) bool {
				approvals.Add(1)
				return true
			})}
			if tc.auto {
				opts = append(opts, WithAutoRefresh())
			}
			code := refreshCatch
			var release func()
			if tc.background {
				gate, open := testGate(t)
				release = open
				defer release()
				f.source.MustRegister(&refreshTestTool{name: "gate", gate: gate, entered: make(chan struct{}, 1)})
				opts = append(opts, WithBackground(t.Context()))
				code = `await tools.gate({}); ` + code
			}
			f.connect(t, Config{}, opts...)
			live := f.original
			if tc.wrong {
				live.wrongName.Store(true)
			} else {
				live = &refreshTestTool{name: "work", property: "newKey", approval: true}
				f.replace(t, live)
			}
			response := executeAsync(t.Context(), f.old, backgroundRunArgs(code, f.old.gen.version))
			if tc.background {
				id := f.trace.until(t, "observation_timer_created", "", 1)
				f.clock.Advance(DefaultYieldAfter)
				checkReply(t, receive(t, response), "running", "")
				f.trace.until(t, "ownership_transferred", id, 1)
				release()
				f.trace.until(t, "terminal_published", id, 1)
				// Inspect the saved result without invoking wait_code.
				f.m.liveMu.Lock()
				record := f.m.bg.records[id]
				f.m.liveMu.Unlock()
				if record == nil {
					t.Fatal("missing retained background result")
				}
				record.mu.Lock()
				var got string
				if record.terminal != nil {
					got = string(record.terminal.value)
				}
				record.mu.Unlock()
				if got != `"catalog_stale"` {
					t.Fatalf("background result = %s", got)
				}
			} else {
				refreshText(t, receive(t, response), "catalog_stale")
			}
			f.m.lifeWG.Wait()
			ev := f.event(t, CallCatalogStale)
			if ev.ExecID == "" || ev.Generation != f.old.gen.version || ev.CallID == 0 || ev.Tool != "work" ||
				approvals.Load() != 0 || live.calls.Load() != 0 || f.original.calls.Load() != 0 {
				t.Fatalf("rejection did not precede admission: %+v, approvals=%d, calls=%d", ev, approvals.Load(), live.calls.Load())
			}
			if !tc.auto {
				starts, _ := f.trace.count("before_auto_refresh_start", "")
				if n, _ := f.trace.count("auto_refresh_timer_created", ""); n != 0 || starts != 0 ||
					f.m.autoRefresh != nil || f.exec.builds.Load() != 1 || f.wrapper(t) != f.old {
					t.Fatal("default mode tried an automatic refresh")
				}
				if err := f.m.Refresh(); err != nil {
					t.Fatal(err)
				}
				w := f.wrapper(t).(*runCodeTool)
				if w == f.old || !strings.Contains(w.Info().Description, "newKey") {
					t.Fatal("manual refresh did not recover")
				}
				return
			}
			publish := f.trace.pause(t, "after_refresh_replace_before_get")
			defer publish()
			f.advanceWindow(t, 1)
			f.published(t, 1, publish, f.old)
			if f.exec.builds.Load() != 2 {
				t.Fatalf("want one automatic build, got %d total", f.exec.builds.Load())
			}
		})
	}
}

func TestAutoRefreshRegistrationAndNonTriggers(t *testing.T) {
	for _, name := range []string{"partial_publication", "not_found", "denied", "result_limit", "entry_version"} {
		t.Run(name, func(t *testing.T) {
			f := newRefreshFixture(nil)
			if name == "partial_publication" {
				release := f.trace.pause(t, "before_wait_register")
				defer release()
				type outcome struct {
					m   *CodeMode
					err error
				}
				out := make(chan outcome, 1)
				go func() {
					m, err := connectWithRuntime(t.Context(), f.source, f.exposed, Config{},
						hostRuntime{Clock: f.clock, Events: f.trace}, WithAutoRefresh(), WithBackground(t.Context()))
					out <- outcome{m, err}
				}()
				f.trace.until(t, "before_wait_register", "", 1)
				w, ok := f.exposed.Get(DefaultToolName)
				if !ok || w.(*runCodeTool).mode.autoRefresh == nil {
					t.Fatal("submission wrapper and auto-refresh state should already be visible")
				}
				external := &refreshTestTool{name: DefaultWaitToolName}
				f.exposed.MustRegister(external)
				release()
				got := receive(t, out)
				if got.m != nil || got.err == nil || !strings.Contains(got.err.Error(), "register wait_code:") {
					t.Fatalf("unexpected Connect outcome: %+v", got)
				}
				_, submission := f.exposed.Get(DefaultToolName)
				wait, _ := f.exposed.Get(DefaultWaitToolName)
				starts, _ := f.trace.count("before_auto_refresh_start", "")
				if submission || wait != external || starts != 0 {
					t.Fatalf("rollback: submission=%t, wait=%v, worker starts=%d", submission, wait, starts)
				}
				return
			}
			f.original.approval = name == "denied"
			f.original.result = strings.Repeat("x", 200)
			f.connect(t, Config{HostResultBytes: 64}, WithAutoRefresh())
			defer f.m.Close()
			switch name {
			case "not_found":
				f.source.Unregister("work")
				refreshText(t, refreshSubmit(t, f.old, refreshCatch, f.old.gen.version), "not_found")
			case "denied":
				refreshText(t, refreshSubmit(t, f.old, refreshCatch, f.old.gen.version), "denied")
			case "result_limit":
				refreshText(t, refreshSubmit(t, f.old, refreshCatch, f.old.gen.version), "bridge_result_limit")
				if f.original.calls.Load() != 1 {
					t.Fatal("oversize result must come from an actual tool execution")
				}
			case "entry_version":
				if err := f.m.Refresh(); err != nil {
					t.Fatal(err)
				}
				current := f.wrapper(t).(*runCodeTool)
				refreshEntryRejected(t, refreshSubmit(t, current, refreshCatch, f.old.gen.version))
				if f.original.calls.Load() != 0 {
					t.Fatal("entry rejection executed the script")
				}
			}
			f.m.lifeWG.Wait()
			f.m.Close()
			builds := int32(1)
			if name == "entry_version" {
				builds++
			}
			if n, _ := f.trace.count("before_auto_refresh_notify_send", ""); n != 0 ||
				len(f.m.autoRefresh.request) != 0 || f.exec.builds.Load() != builds {
				t.Fatal("non-stale branch requested refresh")
			}
		})
	}
}

func TestAutoRefreshWindowAndReplay(t *testing.T) {
	for _, name := range []string{"coalescing_and_rate_bound", "in_run_no_retry", "retrigger_after_publication"} {
		t.Run(name, func(t *testing.T) {
			f := newRefreshFixture(nil)
			defer func() {
				if f.m != nil {
					f.m.Close()
				}
			}()
			gate, release := testGate(t)
			defer release()
			entered := make(chan struct{}, 1)
			if name == "coalescing_and_rate_bound" {
				f.exec.render = func(n int32) error {
					if n == 2 {
						entered <- struct{}{}
						<-gate
					}
					return nil
				}
			} else {
				f.source.MustRegister(&refreshTestTool{name: "gate", gate: gate, entered: entered})
			}
			f.connect(t, Config{}, WithAutoRefresh())
			live := f.drift(t)
			publish := f.trace.pause(t, "after_refresh_replace_before_get")
			defer publish()
			if name == "coalescing_and_rate_bound" {
				f.stale(t)
				f.trace.until(t, "auto_refresh_timer_created", "", 1)
				f.clock.Advance(499 * time.Millisecond)
				for range 4 {
					f.stale(t)
				}
				f.clock.Advance(time.Millisecond)
				receive(t, entered)
				if len(f.m.autoRefresh.request) != 0 {
					t.Fatal("first attempt did not merge pending requests")
				}
				for range 4 {
					f.stale(t)
				}
				f.clock.Advance(2 * time.Second)
				if len(f.m.autoRefresh.request) != 1 || f.exec.builds.Load() != 2 {
					t.Fatal("requests during build did not remain in one slot")
				}
				release()
				g2 := f.published(t, 1, publish, f.old)
				publish2 := f.trace.pause(t, "after_refresh_replace_before_get")
				defer publish2()
				f.trace.until(t, "auto_refresh_timer_created", "", 2)
				f.clock.mu.Lock()
				now := f.clock.now
				timerCount := len(f.clock.timers)
				for _, deadline := range f.clock.timers {
					if deadline.Sub(now) != 500*time.Millisecond {
						f.clock.mu.Unlock()
						t.Fatalf("second window duration: %v", deadline.Sub(now))
					}
				}
				f.clock.mu.Unlock()
				if timerCount != 1 || f.exec.builds.Load() != 2 {
					t.Fatal("second build did not wait for its own full window")
				}
				f.clock.Advance(500 * time.Millisecond)
				f.published(t, 2, publish2, g2)
				f.m.Close()
				if f.exec.peak.Load() != 1 || f.exec.builds.Load() != 3 {
					t.Fatalf("render peak=%d builds=%d", f.exec.peak.Load(), f.exec.builds.Load())
				}
				return
			}
			const code = `async function attempt() {
  try { await tools.work({old:"x"}); return "ran"; } catch (e) { return e.kind; }
}
const first = await attempt();
await tools.gate({});
return [first, await attempt()];`
			result := executeAsync(t.Context(), f.old, backgroundRunArgs(code, f.old.gen.version))
			receive(t, entered)
			f.advanceWindow(t, 1)
			g2 := f.published(t, 1, publish, f.old)
			if live.calls.Load() != 0 {
				t.Fatal("publication retried the rejected tool")
			}
			release()
			refreshText(t, receive(t, result), `["catalog_stale","catalog_stale"]`)
			f.m.lifeWG.Wait()
			if live.calls.Load() != 0 {
				t.Fatal("old execution used the new catalog")
			}
			if name == "retrigger_after_publication" {
				publish2 := f.trace.pause(t, "after_refresh_replace_before_get")
				defer publish2()
				f.advanceWindow(t, 2)
				f.published(t, 2, publish2, g2)
				return
			}
			refreshEntryRejected(t, refreshSubmit(t, g2, refreshCatch, f.old.gen.version))
			refreshText(t, refreshSubmit(t, g2, `return (await tools.work({newKey:"x"})).content;`, g2.gen.version), "healed")
			if live.calls.Load() != 1 {
				t.Fatalf("new tool executed %d times, want 1", live.calls.Load())
			}
		})
	}
}

func TestAutoRefreshFailures(t *testing.T) {
	for _, tc := range []struct{ name, note string }{
		{"long_error", "catalog build failed"},
		{"panic", "catalog refresh panicked"},
		{"takeover_before_publish", "wrapper ownership lost before Replace"},
		{"takeover_after_publish", "wrapper ownership lost after Replace"},
		{"registry_replace_error", "wrapper Replace failed"},
		{"schema_budget", "catalog exceeds DescriptionBudget"},
		{"description_budget", "catalog exceeds DescriptionBudget"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRefreshFixture(nil)
			defer func() {
				if f.m != nil {
					f.m.Close()
				}
			}()
			const marker = "sensitive-render-payload"
			payload := strings.Repeat(marker, 300)
			renderEntered := make(chan struct{}, 1)
			gate, releaseRender := testGate(t)
			defer releaseRender()
			f.exec.render = func(n int32) error {
				if n != 2 {
					return nil
				}
				switch tc.name {
				case "long_error":
					return errors.New(payload)
				case "panic":
					panic(payload)
				case "takeover_before_publish":
					renderEntered <- struct{}{}
					<-gate
				}
				return nil
			}
			const stable = "stable"
			const legacyBudget = 4096
			f.source.MustRegister(&refreshTestTool{name: stable})
			f.connect(t, Config{DescriptionBudget: legacyBudget}, WithAutoRefresh(), WithToolName("run_custom"))
			oldDescription := f.old.Info().Description
			external := &refreshTestTool{name: f.m.name}
			switch tc.name {
			case "schema_budget":
				f.replace(t, &refreshTestTool{name: "work", property: strings.Repeat("x", legacyBudget+1)})
			case "description_budget":
				f.replace(t, &refreshTestTool{name: stable, description: payload})
				f.drift(t)
			default:
				f.drift(t)
			}
			var release func()
			switch tc.name {
			case "takeover_after_publish":
				release = f.trace.pause(t, "after_refresh_replace_before_get")
			case "registry_replace_error":
				release = f.trace.pause(t, "before_refresh_replace")
			}
			if release != nil {
				defer release()
			}
			attemptFinished := f.trace.pause(t, "after_auto_refresh_attempt")
			defer attemptFinished()
			f.stale(t)
			f.advanceWindow(t, 1)
			switch tc.name {
			case "takeover_before_publish", "takeover_after_publish":
				if tc.name == "takeover_before_publish" {
					receive(t, renderEntered)
					if f.wrapper(t) != f.old {
						t.Fatal("wrapper changed before build completed")
					}
					release = releaseRender
				} else {
					f.trace.until(t, "after_refresh_replace_before_get", "", 1)
					if f.wrapper(t) == f.old {
						t.Fatal("new wrapper is not yet visible")
					}
				}
				if err := f.exposed.Replace(external); err != nil {
					t.Fatal(err)
				}
				release()
			case "registry_replace_error":
				f.trace.until(t, "before_refresh_replace", "", 1)
				if !f.exposed.Unregister(f.m.name) {
					t.Fatal("expected old wrapper to unregister")
				}
				release()
			}
			refreshFailureEvent(t, f.event(t, CallRefreshFailed), f.m.name, tc.note)
			f.trace.until(t, "after_auto_refresh_attempt", "", 1)
			timers, _ := f.trace.count("auto_refresh_timer_created", "")
			if queued := len(f.m.autoRefresh.request); queued != 0 || timers != 1 {
				t.Fatalf("failed attempt scheduled a retry: queued=%d timers=%d", queued, timers)
			}
			attemptFinished()
			if f.m.CatalogVersion() != f.old.gen.version || f.m.ToolInfo().Description != oldDescription {
				t.Fatal("failed attempt changed the recorded generation")
			}
			expect := tool.Tool(f.old)
			switch tc.name {
			case "takeover_before_publish", "takeover_after_publish":
				expect = external
			case "registry_replace_error":
				expect = nil
			}
			if got, _ := f.exposed.Get(f.m.name); got != expect {
				t.Fatalf("failed attempt changed the registry: got %v, want %v", got, expect)
			}
			wantBuilds, wantTimers := int32(2), 1
			if tc.note == "catalog exceeds DescriptionBudget" {
				err := f.m.Refresh()
				var budget *descriptionBudgetError
				if !errors.As(err, &budget) || budget.needed <= budget.limit ||
					err.Error() != fmt.Sprintf("codemode description needs %d runes, over the %d-rune budget (WithToolFilter or a larger DescriptionBudget required)", budget.needed, budget.limit) {
					t.Fatalf("manual budget error changed: %v", err)
				}
				f.drift(t)
				f.replace(t, &refreshTestTool{name: stable})
				publish := f.trace.pause(t, "after_refresh_replace_before_get")
				defer publish()
				f.stale(t)
				f.advanceWindow(t, 2)
				f.published(t, 1, publish, f.old)
				wantBuilds, wantTimers = 4, 2
			}
			f.m.Close()
			if count, _ := f.trace.count("auto_refresh_timer_created", ""); count != wantTimers || f.exec.builds.Load() != wantBuilds {
				t.Fatalf("unexpected retries: timers=%d builds=%d", count, f.exec.builds.Load())
			}
			for len(f.events) != 0 {
				if ev := <-f.events; ev.State == CallRefreshFailed {
					t.Fatalf("unexpected duplicate diagnostic: %+v", ev)
				}
			}
			if got, _ := f.exposed.Get(f.m.name); expect == external && got != external || expect != external && got != nil {
				t.Fatalf("unexpected registry after Close: %v", got)
			}
		})
	}
}

func refreshFailureEvent(t *testing.T, ev CallEvent, name, note string) {
	t.Helper()
	if ev.State != CallRefreshFailed || ev.Note != note || len(ev.Note) > 128 ||
		ev.ExecID != "" || ev.Generation != "" || ev.CallID != 0 || ev.Tool != name || ev.Seq == 0 {
		t.Fatalf("invalid refresh failure event: %+v", ev)
	}
}

func closeRefreshAsync(m *CodeMode) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		m.Close()
		close(done)
	}()
	return done
}

func assertRefreshDone(t *testing.T, m *CodeMode) {
	t.Helper()
	select {
	case <-m.autoRefresh.done:
	default:
		t.Fatal("Close advanced without joining the refresh worker")
	}
}

func TestAutoRefreshClose(t *testing.T) {
	for _, name := range []string{"build_wins", "close_wins", "idle", "pending", "notify_past_closed_check"} {
		t.Run(name, func(t *testing.T) {
			f := newRefreshFixture(nil)
			defer func() {
				if f.m != nil {
					f.m.Close()
				}
			}()
			render, releaseRender := testGate(t)
			defer releaseRender()
			renderEntered := make(chan struct{}, 1)
			f.exec.render = func(n int32) error {
				if n == 2 && name == "build_wins" {
					renderEntered <- struct{}{}
					<-render
				}
				return nil
			}
			f.connect(t, Config{}, WithAutoRefresh())
			f.drift(t)
			var wantBuilds int32 = 1
			switch name {
			case "build_wins":
				publish := f.trace.pause(t, "after_refresh_replace_before_get")
				defer publish()
				closeGate := f.trace.pause(t, "close_gate_closed")
				defer closeGate()
				f.stale(t)
				f.advanceWindow(t, 1)
				receive(t, renderEntered)
				if f.m.lifecycleMu.TryLock() {
					f.m.lifecycleMu.Unlock()
					t.Fatal("building refresh does not hold lifecycleMu")
				}
				closed := closeRefreshAsync(f.m)
				releaseRender()
				f.trace.until(t, "after_refresh_replace_before_get", "", 1)
				g2 := f.wrapper(t)
				if g2 == f.old || f.m.closed.Load() {
					t.Fatal("Close took the catalog before the in-flight refresh published")
				}
				publish()
				f.trace.until(t, "close_gate_closed", "", 1)
				if f.wrapper(t) != g2 || tool.Tool(f.m.owned) != g2 {
					t.Fatal("Close did not see the final publication")
				}
				closeGate()
				receive(t, closed)
				if _, exists := f.exposed.Get(f.m.name); exists {
					t.Fatal("Close left the published wrapper registered")
				}
				wantBuilds = 2
			case "close_wins":
				attempt := f.trace.pause(t, "before_auto_refresh")
				defer attempt()
				joined := f.trace.pause(t, "auto_refresh_joined")
				defer joined()
				f.stale(t)
				f.advanceWindow(t, 1)
				f.trace.until(t, "before_auto_refresh", "", 1)
				closed := closeRefreshAsync(f.m)
				f.trace.until(t, "close_gate_closed", "", 1)
				select {
				case <-f.m.autoRefresh.done:
					t.Fatal("refresh worker exited while its attempt was parked")
				default:
				}
				attempt()
				refreshFailureEvent(t, f.event(t, CallRefreshFailed), f.m.name, "codemode is closed")
				f.trace.until(t, "auto_refresh_joined", "", 1)
				assertRefreshDone(t, f.m)
				if f.wrapper(t) != f.old {
					t.Fatal("Close unregistered the wrapper before joining the refresh worker")
				}
				joined()
				receive(t, closed)
				if _, exists := f.exposed.Get(f.m.name); exists {
					t.Fatal("Close left the old wrapper registered")
				}
			case "idle", "pending":
				if name == "pending" {
					f.stale(t)
					f.trace.until(t, "auto_refresh_timer_created", "", 1)
					f.stale(t)
					if len(f.m.autoRefresh.request) != 1 {
						t.Fatal("expected a queued duplicate while waiting for the timer")
					}
				}
				gate := f.trace.pause(t, "close_gate_closed")
				defer gate()
				closed := closeRefreshAsync(f.m)
				repeated := closeRefreshAsync(f.m)
				f.trace.until(t, "close_gate_closed", "", 1)
				f.m.notifyAutoRefresh()
				gate()
				receive(t, closed)
				receive(t, repeated)
				f.clock.mu.Lock()
				timers := len(f.clock.timers)
				f.clock.mu.Unlock()
				wantQueued := 0
				if name == "pending" {
					wantQueued = 1
				}
				if timers != 0 || len(f.m.autoRefresh.request) != wantQueued {
					t.Fatalf("Close left timers=%d, queued tokens=%d", timers, len(f.m.autoRefresh.request))
				}
			case "notify_past_closed_check":
				send := f.trace.pause(t, "before_auto_refresh_notify_send")
				defer send()
				notifier := make(chan struct{})
				go func() {
					f.m.notifyAutoRefresh()
					close(notifier)
				}()
				f.trace.until(t, "before_auto_refresh_notify_send", "", 1)
				receive(t, closeRefreshAsync(f.m))
				assertRefreshDone(t, f.m)
				send()
				receive(t, notifier)
				if len(f.m.autoRefresh.request) != 1 {
					t.Fatal("the late notifier did not leave exactly one token")
				}
			}
			assertRefreshDone(t, f.m)
			attempts, _ := f.trace.count("before_auto_refresh", "")
			wantAttempts := 0
			if name == "build_wins" || name == "close_wins" {
				wantAttempts = 1
			}
			if attempts != wantAttempts || f.exec.builds.Load() != wantBuilds {
				t.Fatalf("attempts=%d builds=%d; want %d / %d", attempts, f.exec.builds.Load(), wantAttempts, wantBuilds)
			}
		})
	}
}

func TestAutoRefreshObserver(t *testing.T) {
	for _, name := range []string{"saturated_queue"} {
		t.Run(name, func(t *testing.T) {
			f := newRefreshFixture(nil)
			defer func() {
				if f.m != nil {
					f.m.Close()
				}
			}()
			gate, release := testGate(t)
			defer release()
			entered := make(chan struct{})
			var delivered, stale atomic.Uint64
			f.connect(t, Config{}, WithAutoRefresh(), WithCallObserver(func(ev CallEvent) {
				if delivered.Add(1) == 1 {
					close(entered)
					<-gate
				}
				if ev.State == CallCatalogStale {
					stale.Add(1)
				}
			}))
			f.m.emit(CallEvent{State: CallQueued})
			receive(t, entered)
			for range cap(f.m.obsQueue) {
				f.m.emit(CallEvent{State: CallQueued})
			}
			live := f.drift(t)
			f.stale(t)
			f.trace.until(t, "auto_refresh_timer_created", "", 1)
			// Force one merge and one dropped refresh token while every real
			// observer event from the scripts also encounters a full queue.
			f.stale(t)
			f.stale(t)
			if len(f.m.autoRefresh.request) != 1 {
				t.Fatal("duplicate requests did not share one slot")
			}
			publish := f.trace.pause(t, "after_refresh_replace_before_get")
			defer publish()
			f.advanceWindow(t, 1)
			f.published(t, 1, publish, f.old)
			if live.calls.Load() != 0 || f.m.Snapshot().DroppedEvents == 0 {
				t.Fatal("expected stale calls to settle without execution and with observer drops")
			}
			release()
			f.m.Close()
			// The sequence also allocates execution IDs, one per admission.
			admitted, _ := f.trace.count("wall_timer_created", "")
			emitted := f.m.seq.Load() - uint64(admitted)
			if stale.Load() != 0 || f.m.Snapshot().DroppedEvents != emitted-delivered.Load() {
				t.Fatalf("stale deliveries=%d, drops=%d, emitted=%d, delivered=%d",
					stale.Load(), f.m.Snapshot().DroppedEvents, emitted, delivered.Load())
			}
		})
	}
}

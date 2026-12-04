package codemode

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dailz1/go-agent/tool"
)

type discoveryStopControl struct {
	nopControl
	checks, stopAt, settled int
}

type gatedDiscoveryStartup struct {
	*GojaExecutor
	entered chan struct{}
	gate    <-chan struct{}
}

func (g *gatedDiscoveryStartup) RunWithDiscovery(ctx context.Context, req RunRequest, catalog []DiscoveryTool, rank DiscoveryRank) (RunOutcome, error) {
	close(g.entered)
	<-g.gate
	return g.GojaExecutor.RunWithDiscovery(ctx, req, catalog, rank)
}

func TestDiscoveryStartupStopKeepsSlotUntilExit(t *testing.T) {
	synctest.Test(t, testDiscoveryStartupStopKeepsSlotUntilExit)
}

func testDiscoveryStartupStopKeepsSlotUntilExit(t *testing.T) {
	source, exposed := tool.NewRegistry(), tool.NewRegistry()
	business := &refreshTestTool{name: "business", description: strings.Repeat(" ", 5000)}
	source.MustRegister(business)
	gate, release := testGate(t)
	defer release()
	exec := &gatedDiscoveryStartup{GojaExecutor: NewGojaExecutor(), entered: make(chan struct{}), gate: gate}
	clock, trace := newManualClock(), newHostTrace()
	const window = time.Second
	m, err := connectWithRuntime(t.Context(), source, exposed, Config{MaxLiveRuns: 1, WallClock: window, VMExitTimeout: window, HostDrainTimeout: window},
		hostRuntime{Clock: clock, Events: trace}, WithExecutor(exec), WithExecutorDiscovery())
	if err != nil {
		t.Fatal(err)
	}
	w := m.owned
	reply := executeAsync(t.Context(), w, backgroundRunArgs(`await tools.business({});`, w.gen.version))
	receive(t, exec.entered)
	id := trace.until(t, "wall_timer_created", "", 1)
	clock.Advance(window)
	for _, point := range []hostPoint{"vm_drain_timer_created", "host_drain_timer_created", "drain_bound_timer_created"} {
		trace.until(t, point, id, 1)
	}
	clock.Advance(window)
	result := receive(t, reply)
	if result.err != nil || !result.result.IsError() || !strings.Contains(result.result.Content, "timeout") {
		t.Fatalf("stopped startup: %+v / %v", result.result, result.err)
	}
	busy := runScript(t, w, `return 0;`)
	if !busy.IsError() || !strings.Contains(busy.Content, "MaxLiveRuns") {
		t.Fatalf("slot released before real exit: %s", busy.Content)
	}
	closed := make(chan struct{})
	go func() { m.Close(); close(closed) }()
	trace.until(t, "before_live_join", "", 1)
	synctest.Wait()
	if added, done := m.lifeWG.totals(); added != 1 || done != 0 || m.Snapshot().LiveRuns != 1 {
		t.Fatalf("Close join before release: added=%d done=%d snapshot=%+v", added, done, m.Snapshot())
	}
	if count, _ := trace.count("after_live_join", ""); count != 0 {
		t.Fatal("Close passed the join before initialization was released")
	}
	select {
	case <-closed:
		t.Fatal("Close did not wait for initialization")
	default:
	}
	release()
	trace.until(t, "after_live_join", "", 1)
	if added, done := m.lifeWG.totals(); added != 1 || done != 1 || m.Snapshot().LiveRuns != 0 {
		t.Fatalf("Close join after release: added=%d done=%d snapshot=%+v", added, done, m.Snapshot())
	}
	receive(t, closed)
	if business.calls.Load() != 0 {
		t.Fatal("script started after stop was registered")
	}
}

func (c *discoveryStopControl) StopRequested() bool {
	c.checks++
	return c.checks >= c.stopAt
}

func (c *discoveryStopControl) ScriptSettled() { c.settled++ }

func TestGuestDiscoveryInitializationStop(t *testing.T) {
	wide := make(map[string]map[string]string, 256)
	for i := range 256 {
		wide[fmt.Sprintf("param%04d", i)] = map[string]string{"type": "string"}
	}
	raw, err := json.Marshal(map[string]any{"type": "object", "properties": wide})
	if err != nil {
		t.Fatal(err)
	}
	for _, stopAt := range []int{1, 3, 6, 10} {
		t.Run(fmt.Sprint(stopAt), func(t *testing.T) {
			host := &fakeHost{}
			control := &discoveryStopControl{stopAt: stopAt}
			req := RunRequest{
				Source: `await tools.a({}); return true;`, Limits: fakeLimits(), Host: host, Control: control,
				Tools: []ToolDescriptor{
					{Name: "a", Description: strings.Repeat(" ", 5000), InputSchema: json.RawMessage(`{"type":"object"}`)},
					{Name: "b", Description: strings.Repeat("描述 ", 3000), InputSchema: raw},
				},
			}
			outcome, err := NewGojaExecutor().RunGuestWithDiscovery(t.Context(), req, []string{"a", "b"})
			if err != nil || outcome.Failure != nil || host.nextID != 0 || control.settled != 0 {
				t.Fatalf("stopped guest ran or reported a fault: %+v %v submits=%d settled=%d", outcome, err, host.nextID, control.settled)
			}
		})
	}
}

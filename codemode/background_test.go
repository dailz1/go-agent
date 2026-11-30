package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dailz1/go-agent/tool"
)

type manualClock struct {
	mu     sync.Mutex
	now    time.Time
	timers map[*manualTimer]time.Time
}

type manualTimer struct {
	owner *manualClock
	tick  chan time.Time
}

func newManualClock() *manualClock {
	return &manualClock{now: time.Unix(0, 0), timers: make(map[*manualTimer]time.Time)}
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) NewTimer(d time.Duration) hostTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &manualTimer{owner: c, tick: make(chan time.Time, 1)}
	if d <= 0 {
		t.tick <- c.now
	} else {
		c.timers[t] = c.now.Add(d)
	}
	return t
}

func (c *manualClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	for t, end := range c.timers {
		if !c.now.Before(end) {
			delete(c.timers, t)
			t.tick <- c.now
		}
	}
}

func (t *manualTimer) C() <-chan time.Time { return t.tick }

func (t *manualTimer) Stop() bool {
	c := t.owner
	c.mu.Lock()
	defer c.mu.Unlock()
	_, alive := c.timers[t]
	delete(c.timers, t)
	return alive
}

type traceEntry struct {
	point hostPoint
	id    string
}

type hostTrace struct {
	mu                  sync.Mutex
	entries             []traceEntry
	changed             chan struct{}
	gates               map[hostPoint]<-chan struct{}
	beforeObserverClose func()
}

func newHostTrace() *hostTrace {
	return &hostTrace{changed: make(chan struct{}), gates: make(map[hostPoint]<-chan struct{})}
}

func (s *hostTrace) Reach(point hostPoint, id string) {
	if point == "before_observer_close" && s.beforeObserverClose != nil {
		s.beforeObserverClose()
	}
	s.mu.Lock()
	gate := s.gates[point]
	delete(s.gates, point)
	s.entries = append(s.entries, traceEntry{point, id})
	close(s.changed)
	s.changed = make(chan struct{})
	s.mu.Unlock()
	if gate != nil {
		<-gate
	}
}

func testGate(t *testing.T) (<-chan struct{}, func()) {
	t.Helper()
	ch := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(ch) }) }
	t.Cleanup(release)
	return ch, release
}

func (s *hostTrace) pause(t *testing.T, point hostPoint) func() {
	t.Helper()
	ch, release := testGate(t)
	s.mu.Lock()
	s.gates[point] = ch
	s.mu.Unlock()
	return release
}

func (s *hostTrace) count(point hostPoint, id string) (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.countLocked(point, id)
}

func (s *hostTrace) countLocked(point hostPoint, id string) (n, last int) {
	for i, e := range s.entries {
		if e.point == point && (id == "" || id == e.id) {
			n, last = n+1, i+1
		}
	}
	return
}

func (s *hostTrace) until(t *testing.T, point hostPoint, id string, want int) string {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		s.mu.Lock()
		n, last := s.countLocked(point, id)
		if n >= want {
			got := s.entries[last-1].id
			s.mu.Unlock()
			return got
		}
		change := s.changed
		s.mu.Unlock()
		select {
		case <-change:
		case <-timer.C:
			t.Fatalf("wanted %s/%s %d time(s), observed %d", point, id, want, n)
		}
	}
}

type backgroundExecutor struct {
	*GojaExecutor
	run func(context.Context, RunRequest) (RunOutcome, error)
}

func (e backgroundExecutor) Run(ctx context.Context, req RunRequest) (RunOutcome, error) {
	return e.run(ctx, req)
}

type backgroundFixture struct {
	mode  *CodeMode
	clock *manualClock
	trace *hostTrace
	run   tool.Tool
	wait  tool.Tool
}

func connectBackgroundTest(t *testing.T, source *tool.Registry, cfg Config, opts ...Option) backgroundFixture {
	t.Helper()
	if source == nil {
		source = tool.NewRegistry()
	}
	clock, trace := newManualClock(), newHostTrace()
	exposed := tool.NewRegistry()
	opts = append([]Option{WithBackground(t.Context())}, opts...)
	mode, err := connectWithRuntime(t.Context(), source, exposed, cfg, hostRuntime{clock, trace}, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mode.Close)
	run, _ := exposed.Get(mode.name)
	wait, _ := exposed.Get(mode.bg.wait.name)
	return backgroundFixture{mode, clock, trace, run, wait}
}

func backgroundRunArgs(code, gen string) json.RawMessage {
	raw, _ := json.Marshal(outerArgs{code, gen})
	return raw
}

func backgroundWaitArgs(id string, ms int, terminate bool) json.RawMessage {
	return fmt.Appendf(nil, `{"run_id":%q,"wait_ms":%d,"terminate":%t}`, id, ms, terminate)
}

type toolReply struct {
	result *tool.ToolResult
	err    error
}

func executeAsync(ctx context.Context, tool tool.Tool, args json.RawMessage) <-chan toolReply {
	out := make(chan toolReply, 1)
	go func() {
		res, err := tool.Execute(ctx, args)
		out <- toolReply{res, err}
	}()
	return out
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for test synchronization")
		var zero T
		return zero
	}
}

type checkedReply struct {
	observationEnvelope
	Effect string      `json:"effect"`
	Cause  *runFailure `json:"cause"`
	Retry  *int64      `json:"retry_after_ms"`
}

func checkReply(t *testing.T, reply toolReply, status, kind string) checkedReply {
	t.Helper()
	var v checkedReply
	if reply.err != nil || reply.result == nil || reply.result.Data != nil ||
		json.Unmarshal([]byte(reply.result.Content), &v) != nil || v.Status != status {
		t.Fatalf("want status %q, got %+v / %v", status, reply.result, reply.err)
	}
	if kind != "" && (v.Error == nil || v.Error.Kind != kind) {
		t.Fatalf("want kind %q, got %s", kind, reply.result.Content)
	}
	return v
}

func (f backgroundFixture) submit(ctx context.Context, code string) <-chan toolReply {
	return executeAsync(ctx, f.run, backgroundRunArgs(code, f.mode.CatalogVersion()))
}

func (f backgroundFixture) lookup(t *testing.T, id string, ms int, terminate bool, status, kind string) checkedReply {
	t.Helper()
	return checkReply(t, receive(t, executeAsync(t.Context(), f.wait, backgroundWaitArgs(id, ms, terminate))), status, kind)
}

func TestBackgroundPublicationVersusYield(t *testing.T) {
	for _, successFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("success_first=%t", successFirst), func(t *testing.T) {
			var gate <-chan struct{}
			var runs atomic.Int32
			var backgroundEvents atomic.Int32
			printed := make(chan struct{})
			ex := backgroundExecutor{NewGojaExecutor(), func(_ context.Context, req RunRequest) (RunOutcome, error) {
				runs.Add(1)
				req.Control.PrintString("first\n")
				close(printed)
				<-gate
				req.Control.ScriptSettled()
				return RunOutcome{Value: json.RawMessage(`42`)}, nil
			}}
			f := connectBackgroundTest(t, nil, Config{}, WithExecutor(ex), WithCallObserver(func(event CallEvent) {
				if event.State == CallBackgroundStarted {
					backgroundEvents.Add(1)
				}
			}))
			var finish func()
			gate, finish = testGate(t)
			point := hostPoint("before_terminal_publish")
			if successFirst {
				point = "before_observation_encode"
			}
			unpause := f.trace.pause(t, point)
			initial := f.submit(t.Context(), "fake")
			receive(t, printed)
			id := f.trace.until(t, "observation_timer_created", "", 1)
			if successFirst {
				f.clock.Advance(DefaultYieldAfter)
				f.trace.until(t, point, id, 1)
				finish()
				f.trace.until(t, "terminal_published", id, 1)
				unpause()
				v := checkReply(t, receive(t, initial), "completed", "")
				if v.Stdout != "first\n" || string(v.Result) != "42" || v.From != 0 || v.To != 6 {
					t.Fatalf("unexpected terminal projection: %+v", v)
				}
			} else {
				finish()
				f.trace.until(t, point, id, 1)
				f.clock.Advance(DefaultYieldAfter)
				v := checkReply(t, receive(t, initial), "running", "")
				if v.Stdout != "first\n" || v.From != 0 || v.To != 6 || len(v.Result) != 0 {
					t.Fatalf("unexpected yield: %+v", v)
				}
				f.trace.until(t, "observation_committed", id, 1)
				unpause()
				f.trace.until(t, "terminal_published", id, 1)
				v = f.lookup(t, id, 0, false, "completed", "")
				if v.Stdout != "" || string(v.Result) != "42" || v.From != 6 || v.To != 6 {
					t.Fatalf("unexpected terminal delta: %+v", v)
				}
			}
			f.trace.until(t, "record_released", id, 1)
			f.mode.Close()
			want := 1
			transfers := 0
			if !successFirst {
				want, transfers = 2, 1
			}
			for point, want := range map[hostPoint]int{
				"observation_committed": want, "stdout_cursor_advanced": want, "record_released": 1,
				"ownership_transferred": transfers, "terminal_published": 1,
			} {
				if n, _ := f.trace.count(point, id); n != want {
					t.Errorf("%s = %d, want %d", point, n, want)
				}
			}
			if runs.Load() != 1 || backgroundEvents.Load() != int32(transfers) {
				t.Fatalf("Run invoked %d times, background events %d", runs.Load(), backgroundEvents.Load())
			}
		})
	}
}

func assertTrackedJoinsAtShutdown(t *testing.T, f backgroundFixture, life, supervisors, operations int) {
	t.Helper()
	f.trace.beforeObserverClose = func() {
		for _, tc := range []struct {
			name  string
			group *joinGroup
			want  int
		}{
			{"live", &f.mode.lifeWG, life},
			{"supervisors", &f.mode.bg.supervisors, supervisors},
			{"operations", &f.mode.bg.operations, operations},
		} {
			if add, done := tc.group.totals(); add != tc.want || done != tc.want {
				t.Errorf("%s at observer shutdown: Add=%d Done=%d, want %d each", tc.name, add, done, tc.want)
			}
		}
	}
}

func TestBackgroundWaitRegistrationVersusClose(t *testing.T) {
	for _, tc := range []struct{ closeFirst, terminate bool }{{true, false}, {false, false}, {true, true}, {false, true}} {
		t.Run(fmt.Sprintf("close_first=%t/terminate=%t", tc.closeFirst, tc.terminate), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				closeFirst, terminate := tc.closeFirst, tc.terminate
				ex := backgroundExecutor{NewGojaExecutor(), func(ctx context.Context, req RunRequest) (RunOutcome, error) {
					<-ctx.Done()
					return RunOutcome{}, nil
				}}
				f := connectBackgroundTest(t, nil, Config{}, WithExecutor(ex))
				wantOps, wantObservations := 1, 1
				if !closeFirst {
					wantOps++
					if !terminate {
						wantObservations++
					}
				}
				assertTrackedJoinsAtShutdown(t, f, 1, 1, wantOps)
				initial := f.submit(t.Context(), "fake")
				id := f.trace.until(t, "observation_timer_created", "", 1)
				f.clock.Advance(DefaultYieldAfter)
				checkReply(t, receive(t, initial), "running", "")
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				point, hit := hostPoint("wait_open_checked"), 1
				if !closeFirst {
					point, hit = "before_observation_commit", 2
					if terminate {
						point = "operation_registered"
					}
				}
				unpause := f.trace.pause(t, point)
				wait := executeAsync(ctx, f.wait, backgroundWaitArgs(id, 0, terminate))
				f.trace.until(t, point, id, hit)
				closed := make(chan struct{})
				go func() { f.mode.Close(); close(closed) }()
				f.trace.until(t, "close_gate_closed", "", 1)
				if closeFirst {
					receive(t, closed)
					unpause()
					checkReply(t, receive(t, wait), "unavailable", "codemode_closed")
				} else {
					f.trace.until(t, "before_operations_join", "", 1)
					synctest.Wait()
					if n, _ := f.trace.count("before_observer_close", ""); n != 0 {
						t.Error("Close crossed a registered, uncommitted operation")
					}
					if !terminate {
						cancel()
					}
					unpause()
					receive(t, closed)
					if !terminate {
						checkReply(t, receive(t, wait), "unavailable", "observation_cancelled")
					} else {
						v := checkReply(t, receive(t, wait), "control", "")
						if v.Effect != "already_terminal" {
							t.Errorf("registered control did not finish before Close cleared records: %+v", v)
						}
					}
				}
				_, queueClose := f.trace.count("before_observer_close", "")
				for point, want := range map[hostPoint]int{
					"operation_registered": wantOps, "operation_done": wantOps, "observation_registered": wantObservations,
					"observation_committed": wantObservations, "stdout_cursor_advanced": 1, "before_supervisor_exit": 1,
				} {
					n, last := f.trace.count(point, id)
					if n != want || last >= queueClose {
						t.Errorf("%s: count=%d last=%d queue close=%d; wanted count=%d before queue close", point, n, last, queueClose, want)
					}
				}
			})
		})
	}
}

func TestBackgroundRealExitVersusAdmission(t *testing.T) {
	for _, workerFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("worker_first=%t", workerFirst), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				src := tool.NewRegistry()
				var ownerGate, workerGate <-chan struct{}
				var runs atomic.Int32
				workerStarted := make(chan struct{})
				registerBackgroundHost(t, src, "hold", func(context.Context, json.RawMessage) (*tool.ToolResult, error) {
					close(workerStarted)
					<-workerGate
					return &tool.ToolResult{Content: "ignored"}, nil
				})
				ex := backgroundExecutor{NewGojaExecutor(), func(_ context.Context, req RunRequest) (RunOutcome, error) {
					if runs.Add(1) == 1 {
						req.Host.Submit("hold", json.RawMessage(`{}`))
						<-ownerGate
					}
					return RunOutcome{Value: json.RawMessage(`1`)}, nil
				}}
				f := connectBackgroundTest(t, src, Config{MaxLiveRuns: 1, MaxRunRecords: 8}, WithExecutor(ex))
				assertTrackedJoinsAtShutdown(t, f, 2, 2, 3)
				var finishOwner, finishWorker func()
				ownerGate, finishOwner = testGate(t)
				workerGate, finishWorker = testGate(t)
				holdRelease := f.trace.pause(t, "before_live_release")
				initial := f.submit(t.Context(), "fake")
				receive(t, workerStarted)
				id := f.trace.until(t, "observation_timer_created", "", 1)
				f.clock.Advance(DefaultYieldAfter)
				checkReply(t, receive(t, initial), "running", "")
				f.lookup(t, id, 0, true, "control", "")
				if workerFirst {
					finishWorker()
					f.trace.until(t, "workers_joined", id, 1)
				} else {
					finishOwner()
					f.trace.until(t, "owner_joined", id, 1)
				}
				checkReply(t, receive(t, f.submit(t.Context(), "busy")), "unavailable", "busy")
				if runs.Load() != 1 {
					t.Fatal("Run started before both joins")
				}
				var endSupervisor func()
				if !workerFirst {
					endSupervisor = f.trace.pause(t, "before_supervisor_exit")
				}
				finishOwner()
				finishWorker()
				f.trace.until(t, "before_live_release", id, 1)
				checkReply(t, receive(t, f.submit(t.Context(), "still busy")), "unavailable", "busy")
				if runs.Load() != 1 {
					t.Fatal("Run started before live deletion")
				}
				if endSupervisor != nil {
					f.trace.until(t, "before_supervisor_exit", id, 1)
				}
				holdRelease()
				f.trace.until(t, "after_live_release", id, 1)
				second := checkReply(t, receive(t, f.submit(t.Context(), "admitted")), "completed", "")
				if runs.Load() != 2 || second.RunID == id {
					t.Fatalf("new run not admitted after live release: %+v", second)
				}
				closed := make(chan struct{})
				go func() { f.mode.Close(); close(closed) }()
				f.trace.until(t, "close_gate_closed", "", 1)
				if endSupervisor != nil {
					f.trace.until(t, "before_supervisors_join", "", 1)
					synctest.Wait()
					if n, _ := f.trace.count("before_observer_close", ""); n != 0 {
						t.Error("Close ignored the old supervisor after live release")
					}
					endSupervisor()
				}
				receive(t, closed)
				_, queueClose := f.trace.count("before_observer_close", "")
				for _, handle := range []string{id, second.RunID} {
					for _, p := range []hostPoint{"after_live_release", "live_done", "before_supervisor_exit"} {
						if n, last := f.trace.count(p, handle); n != 1 || last >= queueClose {
							t.Errorf("%s/%s count %d, last %d, observer close %d", p, handle, n, last, queueClose)
						}
					}
				}
			})
		})
	}
}

func TestBackgroundReadScriptsDoNotFillRecords(t *testing.T) {
	f := connectBackgroundTest(t, nil, Config{})
	for i := 0; i < DefaultMaxRunRecords+1; i++ {
		v := checkReply(t, receive(t, f.submit(t.Context(), "return 1")), "completed", "")
		if string(v.Result) != "1" {
			t.Fatalf("script %d: wrong result %+v", i+1, v)
		}
		f.trace.until(t, "after_live_release", v.RunID, 1)
		f.trace.until(t, "record_released", v.RunID, 1)
		if got := f.mode.Snapshot(); got.LiveRuns != 0 || got.RetainedResults != 0 {
			t.Fatalf("script %d left a record or live run: %+v", i+1, got)
		}
		f.lookup(t, v.RunID, 0, false, "unavailable", "run_unavailable")
	}
}

func registerBackgroundHost(t *testing.T, r *tool.Registry, name string, exec func(context.Context, json.RawMessage) (*tool.ToolResult, error)) {
	t.Helper()
	if err := r.Register(&backgroundHost{info: tool.ToolInfo{Name: name, Parameters: tool.NewParameterSchema()}, exec: exec}); err != nil {
		t.Fatal(err)
	}
}

type backgroundHost struct {
	info tool.ToolInfo
	exec func(context.Context, json.RawMessage) (*tool.ToolResult, error)
}

func (b *backgroundHost) Info() tool.ToolInfo { return b.info }
func (b *backgroundHost) Execute(ctx context.Context, args json.RawMessage) (*tool.ToolResult, error) {
	return b.exec(ctx, args)
}

func TestBackgroundTerminateAndExpiredLive(t *testing.T) {
	const retention = 20 * time.Second
	var interrupted atomic.Int32
	var finish <-chan struct{}
	ex := backgroundExecutor{NewGojaExecutor(), func(_ context.Context, req RunRequest) (RunOutcome, error) {
		req.Control.RegisterInterrupt(func() { interrupted.Add(1) })
		<-finish
		return RunOutcome{}, nil
	}}
	f := connectBackgroundTest(t, nil, Config{ResultRetention: retention}, WithExecutor(ex))
	var exit func()
	finish, exit = testGate(t)
	initial := f.submit(t.Context(), "fake")
	id := f.trace.until(t, "observation_timer_created", "", 1)
	f.clock.Advance(DefaultYieldAfter)
	checkReply(t, receive(t, initial), "running", "")
	a := executeAsync(t.Context(), f.wait, backgroundWaitArgs(id, 10000, false))
	f.trace.until(t, "observation_timer_created", id, 2)
	f.lookup(t, id, 0, false, "unavailable", "observation_busy")
	for _, effect := range []string{"requested", "already_stopping", "already_stopping"} {
		v := f.lookup(t, id, 10000, true, "control", "")
		if v.Effect != effect || v.Cause == nil || v.Cause.Kind != "cancelled" {
			t.Fatalf("want %s/cancelled, got %+v", effect, v)
		}
	}
	if v := checkReply(t, receive(t, a), "running", "cancelled"); !v.Stopping {
		t.Fatalf("wait did not wake with stopping status: %+v", v)
	}
	if n, _ := f.trace.count("stdout_cursor_advanced", id); n != 2 {
		t.Fatalf("terminate advanced cursor: %d advances including initial and wait", n)
	}
	f.trace.until(t, "drain_bound_timer_created", id, 1)
	f.clock.Advance(DefaultHostDrainTimeout)
	f.trace.until(t, "terminal_published", id, 1)
	f.trace.until(t, "expiry_timer_created", "", 1)
	if v := f.lookup(t, id, 0, true, "control", ""); v.Effect != "already_terminal" {
		t.Fatal(v)
	}
	unpause := f.trace.pause(t, "before_observation_encode")
	pinned := executeAsync(t.Context(), f.wait, backgroundWaitArgs(id, 0, false))
	f.trace.until(t, "before_observation_encode", id, 3)
	f.clock.Advance(retention)
	for _, terminate := range []bool{false, true} {
		v := f.lookup(t, id, 0, terminate, "unavailable", "result_expired")
		if v.Cause == nil || v.Cause.Kind != "cancelled" || v.Cleanup == nil || v.Cleanup.Complete {
			t.Fatalf("wrong expired live metadata: %+v", v)
		}
	}
	unpause()
	checkReply(t, receive(t, pinned), "failed", "cancelled")
	exit()
	f.trace.until(t, "after_live_release", id, 1)
	f.lookup(t, id, 0, true, "unavailable", "run_unavailable")
	if interrupted.Load() != 1 {
		t.Fatalf("Interrupt executed %d times", interrupted.Load())
	}
}

func TestBackgroundHardFaultFirstGoThenSoft(t *testing.T) {
	hard := errors.New("unavailable backend")
	var trigger <-chan struct{}
	ex := backgroundExecutor{NewGojaExecutor(), func(_ context.Context, req RunRequest) (RunOutcome, error) {
		<-trigger
		req.Control.ExecutorFailed(hard)
		return RunOutcome{}, nil
	}}
	terminal := make(chan CallEvent, 1)
	f := connectBackgroundTest(t, nil, Config{}, WithExecutor(ex), WithCallObserver(func(ev CallEvent) {
		if ev.State == CallTerminalRecorded {
			terminal <- ev
		}
	}))
	var fail func()
	trigger, fail = testGate(t)
	initial := f.submit(t.Context(), "fake")
	id := f.trace.until(t, "observation_timer_created", "", 1)
	f.clock.Advance(DefaultYieldAfter)
	checkReply(t, receive(t, initial), "running", "")
	fail()
	f.trace.until(t, "terminal_published", id, 1)
	f.trace.until(t, "after_live_release", id, 1)
	if ev := receive(t, terminal); ev.ExecID != id || ev.Note != "internal" {
		t.Fatalf("wrong terminal event %+v", ev)
	}
	f.lookup(t, id, 0, true, "control", "")
	reply := receive(t, executeAsync(t.Context(), f.wait, backgroundWaitArgs(id, 0, false)))
	if reply.result != nil || !errors.Is(reply.err, hard) {
		t.Fatalf("first query did not propagate original hard fault: %+v", reply)
	}
	v := f.lookup(t, id, 0, false, "failed", "internal")
	if !v.HardFault || !v.HardErrorDelivered {
		t.Fatalf("missing hard-delivery metadata: %+v", v)
	}
	f.lookup(t, id, 0, false, "unavailable", "run_unavailable")
}

func TestBackgroundStrictWaitArgumentsAndIsolation(t *testing.T) {
	f := connectBackgroundTest(t, nil, Config{})
	other := connectBackgroundTest(t, nil, Config{})
	unknown := "cm-" + strings.Repeat("a", 32) + "-" + strings.Repeat("b", 32)
	for _, args := range []string{
		`{}`, `null`, `[]`, `{"run_id":"invalid"}`,
		fmt.Sprintf(`{"run_id":%q,"run_id":%q}`, unknown, unknown),
		fmt.Sprintf(`{"run_id":%q,"wait_ms":1.0}`, unknown),
		fmt.Sprintf(`{"run_id":%q,"wait_ms":10001}`, unknown),
		fmt.Sprintf(`{"run_id":%q,"terminate":null}`, unknown),
		fmt.Sprintf(`{"run_id":%q,"code":"return 1"}`, unknown),
		fmt.Sprintf(`{"run_id":%q} {}`, unknown),
	} {
		checkReply(t, receive(t, executeAsync(t.Context(), f.wait, json.RawMessage(args))), "unavailable", "args_invalid")
	}
	v := checkReply(t, receive(t, f.submit(t.Context(), "return 0")), "completed", "")
	for _, terminate := range []bool{false, true} {
		first := receive(t, executeAsync(t.Context(), f.wait, backgroundWaitArgs(unknown, 0, terminate)))
		second := receive(t, executeAsync(t.Context(), other.wait, backgroundWaitArgs(v.RunID, 0, terminate)))
		want := strings.ReplaceAll(first.result.Content, unknown, v.RunID)
		if second.err != nil || second.result.Content != want {
			t.Fatalf("other instance leaked state: %s != %s", second.result.Content, want)
		}
	}
}

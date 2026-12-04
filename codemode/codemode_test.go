package codemode

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dailz1/go-agent/tool"
)

type listIssuesTool struct{}

func (t *listIssuesTool) Info() tool.ToolInfo {
	ps := tool.NewParameterSchema()
	ps.Properties["projectId"] = tool.Property{Type: "string"}
	ps.Required = []string{"projectId"}
	return tool.ToolInfo{Name: "listIssues", Description: "lists issues for a project", Parameters: ps}
}

func (t *listIssuesTool) Execute(_ context.Context, args json.RawMessage) (*tool.ToolResult, error) {
	var in struct {
		ProjectID string `json:"projectId"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return tool.NewErrorResult("bad args"), nil
	}
	items := []map[string]string{{"status": "closed"}}
	if in.ProjectID == "P1" {
		items = []map[string]string{{"status": "open"}, {"status": "closed"}}
	}
	return tool.NewDataResult("found issues", map[string]any{"items": items})
}

type applyTagTool struct{ calls int }

const (
	approvalCall = `tools["applyTag"]({projectId:"P1",tag:"x"})`
	approvalPark = `await new Promise(() => {});`
)

type approvalGateTool struct {
	applyTagTool
	beforeInfo func()
}

func (t *approvalGateTool) Info() tool.ToolInfo {
	if t.beforeInfo != nil {
		t.beforeInfo()
	}
	return t.applyTagTool.Info()
}

func approvalTestSource(t *testing.T, sensitive tool.Tool) *tool.Registry {
	t.Helper()
	r := tool.NewRegistry()
	if err := r.Register(sensitive); err != nil {
		t.Fatal(err)
	}
	return r
}

type approvalForegroundFixture struct {
	mode   *CodeMode
	run    tool.Tool
	clock  *manualClock
	trace  *hostTrace
	events chan CallEvent
}

func connectApprovalForeground(t *testing.T, sensitive tool.Tool, cfg Config, approve ApprovalFunc, opts ...Option) approvalForegroundFixture {
	t.Helper()
	clock, trace := newManualClock(), newHostTrace()
	events := make(chan CallEvent, 128)
	exposed := tool.NewRegistry()
	opts = append(opts, WithApproval(approve), WithCallObserver(func(ev CallEvent) { events <- ev }))
	mode, err := connectWithRuntime(t.Context(), approvalTestSource(t, sensitive), exposed, cfg, hostRuntime{clock, trace}, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mode.Close)
	run, _ := exposed.Get(mode.name)
	return approvalForegroundFixture{mode, run, clock, trace, events}
}

func TestAutoDeniedInboxSettledOnStop(t *testing.T) {
	for _, reserve := range []bool{false, true} {
		t.Run(fmt.Sprintf("reserved=%t", reserve), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var callback <-chan struct{}
				var take <-chan struct{}
				reserved := make(chan CallReply, 1)
				ex := backgroundExecutor{NewGojaExecutor(), func(ctx context.Context, req RunRequest) (RunOutcome, error) {
					if _, failure := req.Host.Submit("applyTag", json.RawMessage(`{}`)); failure != nil {
						return RunOutcome{}, failure
					}
					if reserve {
						<-take
						reply, ok := req.Host.Reserve()
						if ok {
							reserved <- reply
							<-ctx.Done()
							req.Host.FinishDelivery(reply.CallID)
						}
					}
					<-ctx.Done()
					return RunOutcome{}, nil
				}}
				f := connectApprovalForeground(t, &applyTagTool{}, Config{ApprovalWaitTimeout: 100 * time.Millisecond},
					func(tool.ToolInfo, json.RawMessage) bool { <-callback; return true }, WithExecutor(ex))
				var releaseCallback, permitReserve func()
				callback, releaseCallback = testGate(t)
				take, permitReserve = testGate(t)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				response := f.submit(ctx, "custom executor")
				id := f.trace.until(t, "approval_countdown_created", "", 1)
				e := approvalLiveExecution(t, f.mode, id)
				synctest.Wait()
				f.clock.Advance(100 * time.Millisecond)
				synctest.Wait()
				checkApprovalCounts(t, e, 0, 1, 1)
				if len(e.inbox) != 1 {
					t.Fatal("auto-denial must be queued before stop")
				}
				if reserve {
					permitReserve()
					got := receive(t, reserved)
					if got.Failure == nil || got.Failure.Kind != FailureDenied || e.deliveriesSnapshot() != 1 {
						t.Fatalf("denial must be reserved before stop: %+v", got)
					}
				}
				cancel()
				receive(t, e.stopCh)
				releaseCallback()
				approvalSoftReply(t, receive(t, response), "cancelled")
				synctest.Wait()
				checkApprovalCounts(t, e, 0, 0, 0)
				if len(e.inbox) != 0 || e.deliveriesSnapshot() != 0 || f.mode.Snapshot().LiveRuns != 0 {
					t.Fatal("stop left queued or reserved work after real exit")
				}
			})
		})
	}
}

func TestApprovalPanicAfterAutoDenial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gate <-chan struct{}
		f := connectApprovalForeground(t, &applyTagTool{}, Config{ApprovalWaitTimeout: 100 * time.Millisecond},
			func(tool.ToolInfo, json.RawMessage) bool { <-gate; panic("late approval panic") })
		var release func()
		gate, release = testGate(t)
		reply := f.submit(t.Context(), `try { await `+approvalCall+`; } catch(e) { return e.kind; }`)
		id := f.trace.until(t, "approval_countdown_created", "", 1)
		e := approvalLiveExecution(t, f.mode, id)
		synctest.Wait()
		f.clock.Advance(100 * time.Millisecond)
		f.trace.until(t, "host_drain_timer_created", id, 1)
		release()
		got := receive(t, reply)
		if got.err != nil || got.result == nil || got.result.IsError() || got.result.Content != "denied" {
			t.Fatalf("late panic changed denial: %+v / %v", got.result, got.err)
		}
		synctest.Wait()
		checkApprovalCounts(t, e, 0, 0, 0)
		var late int
		for _, event := range drainApprovalEvents(f.events) {
			if event.State == CallLateFinished && event.CallID == 1 &&
				strings.Contains(event.Note, "panicked after auto-denial") {
				late++
			}
		}
		if late != 1 {
			t.Fatalf("want one panic diagnostic, got %d", late)
		}
	})
}

func TestStopPreemptsDeliveredApprovalCountdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gate <-chan struct{}
		f := connectApprovalForeground(t, &applyTagTool{}, Config{ApprovalWaitTimeout: 100 * time.Millisecond},
			func(tool.ToolInfo, json.RawMessage) bool { <-gate; return true })
		var release func()
		gate, release = testGate(t)
		releaseTick := f.trace.pause(t, "approval_countdown_fired")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		reply := f.submit(ctx, `await `+approvalCall)
		id := f.trace.until(t, "approval_countdown_created", "", 1)
		e := approvalLiveExecution(t, f.mode, id)
		synctest.Wait()
		f.clock.Advance(100 * time.Millisecond)
		f.trace.until(t, "approval_countdown_fired", id, 1)
		cancel()
		receive(t, e.stopCh)
		releaseTick()
		synctest.Wait()
		checkApprovalCounts(t, e, 1, 1, 1)
		e.mu.Lock()
		registered, abandoned := len(e.callbackCountdowns), len(e.abandonedCalls)
		e.mu.Unlock()
		if registered != 0 || abandoned != 0 {
			t.Fatalf("stop must only remove the due registration: registered=%d abandoned=%d", registered, abandoned)
		}
		release()
		approvalSoftReply(t, receive(t, reply), "cancelled")
		synctest.Wait()
		checkApprovalCounts(t, e, 0, 0, 0)
		for _, event := range drainApprovalEvents(f.events) {
			if event.State == CallDenied {
				t.Fatalf("denied after stop: %+v", event)
			}
		}
	})
}

func TestCountdownWinsAfterSlotBeforeCallbackAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var prompts atomic.Int32
		f := connectApprovalForeground(t, &applyTagTool{}, Config{ApprovalWaitTimeout: 100 * time.Millisecond},
			func(tool.ToolInfo, json.RawMessage) bool { prompts.Add(1); return true })
		releaseAdmission := f.trace.pause(t, "before_approval_callback_admission")
		reply := f.submit(t.Context(), `try { await `+approvalCall+`; } catch(e) { return e.kind; }`)
		id := f.trace.until(t, "before_approval_callback_admission", "", 1)
		e := approvalLiveExecution(t, f.mode, id)
		f.clock.Advance(100 * time.Millisecond)
		f.trace.until(t, "host_drain_timer_created", id, 1)
		checkApprovalCounts(t, e, 0, 0, 1)
		releaseAdmission()
		got := receive(t, reply)
		if prompts.Load() != 0 || got.err != nil || got.result == nil || got.result.Content != "denied" {
			t.Fatalf("call already denied at admission: prompts=%d result=%+v err=%v", prompts.Load(), got.result, got.err)
		}
		synctest.Wait()
		checkApprovalCounts(t, e, 0, 0, 0)
	})
}

func TestCallbackAdmissionInvalidatesDeliveredQueueTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var callback <-chan struct{}
		f := connectApprovalForeground(t, &applyTagTool{}, Config{ApprovalWaitTimeout: 100 * time.Millisecond},
			func(tool.ToolInfo, json.RawMessage) bool { <-callback; return true })
		var releaseCallback func()
		callback, releaseCallback = testGate(t)
		releaseAdmission := f.trace.pause(t, "before_approval_callback_admission")
		releaseQueuedTick := f.trace.pause(t, "approval_countdown_fired")
		reply := f.submit(t.Context(), `try { await `+approvalCall+`; } catch(e) { return e.kind; }`)
		id := f.trace.until(t, "before_approval_callback_admission", "", 1)
		e := approvalLiveExecution(t, f.mode, id)
		synctest.Wait()
		f.clock.Advance(100 * time.Millisecond)
		f.trace.until(t, "approval_countdown_fired", id, 1)
		releaseCallbackTick := f.trace.pause(t, "approval_countdown_fired")
		releaseAdmission()
		synctest.Wait()
		e.mu.Lock()
		queued, inFlight := len(e.countdowns), len(e.callbackCountdowns)
		e.mu.Unlock()
		if queued != 0 || inFlight != 1 {
			t.Fatalf("want one admitted countdown: queued=%d in-flight=%d", queued, inFlight)
		}
		releaseQueuedTick()
		f.trace.until(t, "approval_countdown_fired", id, 2)
		checkApprovalCounts(t, e, 1, 1, 1)
		releaseCallbackTick()
		f.trace.until(t, "host_drain_timer_created", id, 1)
		checkApprovalCounts(t, e, 0, 0, 1)
		releaseCallback()
		got := receive(t, reply)
		if got.err != nil || got.result == nil || got.result.Content != "denied" {
			t.Fatalf("admitted callback did not keep its countdown: %+v / %v", got.result, got.err)
		}
		synctest.Wait()
		checkApprovalCounts(t, e, 0, 0, 0)
	})
}

func TestApprovalCallbackCommitVersusCountdown(t *testing.T) {
	for _, markFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("mark_first=%t", markFirst), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var callback <-chan struct{}
				var prompts atomic.Int32
				entered := make(chan struct{}, 1)
				sensitive := &applyTagTool{}
				f := connectApprovalForeground(t, sensitive, Config{ApprovalWaitTimeout: 100 * time.Millisecond},
					func(tool.ToolInfo, json.RawMessage) bool {
						prompts.Add(1)
						entered <- struct{}{}
						<-callback
						return true
					})
				var releaseCallback func()
				callback, releaseCallback = testGate(t)
				releaseCommit := f.trace.pause(t, "before_approval_callback_commit")
				reply := f.submit(t.Context(), `try { await `+approvalCall+`; } catch(e) { return e.kind; }`)
				id := f.trace.until(t, "before_approval_callback_commit", "", 1)
				e := approvalLiveExecution(t, f.mode, id)
				if !markFirst {
					releaseCommit()
					receive(t, entered)
				}

				f.clock.Advance(100 * time.Millisecond)
				f.trace.until(t, "approval_countdown_fired", id, 1)
				synctest.Wait()
				if markFirst {
					e.mu.Lock()
					entry, registered := e.callbackCountdowns[1]
					_, abandoned := e.abandonedCalls[1]
					e.mu.Unlock()
					if !registered || entry.callback != approvalDeadlinePassed || abandoned || prompts.Load() != 0 {
						t.Fatalf("uncommitted callback should only be marked: registered=%v state=%v abandoned=%v prompts=%d",
							registered, entry.callback, abandoned, prompts.Load())
					}
					checkApprovalCounts(t, e, 1, 1, 1)
					releaseCommit()
				} else {
					f.trace.until(t, "host_drain_timer_created", id, 1)
					checkApprovalCounts(t, e, 0, 0, 1)
					releaseCallback()
				}

				got := receive(t, reply)
				synctest.Wait()
				checkApprovalCounts(t, e, 0, 0, 0)
				var wantPrompts int32
				if !markFirst {
					wantPrompts = 1
				}
				if got.err != nil || got.result == nil || got.result.IsError() || got.result.Content != "denied" ||
					prompts.Load() != wantPrompts || sensitive.calls != 0 {
					t.Fatalf("result=%+v err=%v prompts=%d tool_calls=%d", got.result, got.err, prompts.Load(), sensitive.calls)
				}
				var denied, late int
				for _, event := range drainApprovalEvents(f.events) {
					if event.CallID != 1 {
						continue
					}
					switch event.State {
					case CallDenied:
						denied++
						if !strings.Contains(event.Note, "auto-denied (approval_wait_ms=100)") {
							t.Fatalf("wrong denial note: %+v", event)
						}
					case CallLateFinished:
						late++
					}
				}
				if denied != 1 || int32(late) != wantPrompts {
					t.Fatalf("denials=%d late exits=%d", denied, late)
				}
			})
		})
	}
}

func TestStaggeredCountdownsThenCancelAbandonedQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var callback <-chan struct{}
		var prompts, infos atomic.Int32
		sensitive := &approvalGateTool{}
		f := connectApprovalForeground(t, sensitive, Config{ApprovalWaitTimeout: 100 * time.Millisecond},
			func(tool.ToolInfo, json.RawMessage) bool { prompts.Add(1); <-callback; return true })
		var releaseCallback func()
		callback, releaseCallback = testGate(t)
		info, releaseInfo := testGate(t)
		sensitive.beforeInfo = func() {
			if infos.Add(1) == 2 {
				<-info
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		reply := f.submit(ctx, `await Promise.allSettled([`+approvalCall+`,`+approvalCall+`]);`+approvalPark)
		id := f.trace.until(t, "approval_countdown_created", "", 1)
		e := approvalLiveExecution(t, f.mode, id)
		synctest.Wait()
		f.clock.Advance(40 * time.Millisecond)
		releaseInfo()
		f.trace.until(t, "approval_countdown_created", id, 2)
		synctest.Wait()

		f.clock.Advance(60 * time.Millisecond)
		synctest.Wait()
		checkApprovalCounts(t, e, 1, 1, 2)
		e.mu.Lock()
		window, timer := e.wallWindow, e.wallTimer
		e.mu.Unlock()
		if window.IsZero() || timer != nil {
			t.Fatal("expiring the first of two calls closed the shared window")
		}
		f.clock.Advance(40 * time.Millisecond)
		f.trace.until(t, "wall_rearmed", id, 1)
		synctest.Wait()
		checkApprovalCounts(t, e, 0, 0, 2)
		cancel()
		receive(t, e.stopCh)
		synctest.Wait()
		checkApprovalCounts(t, e, 0, 0, 1)
		if len(f.mode.approvalSlot) != 1 || prompts.Load() != 1 {
			t.Fatal("queued abandoned worker must exit on cancellation while slot is still held")
		}
		releaseCallback()
		approvalSoftReply(t, receive(t, reply), "cancelled")
		synctest.Wait()
		checkApprovalCounts(t, e, 0, 0, 0)
		var denied, late int
		for _, event := range drainApprovalEvents(f.events) {
			if event.State == CallDenied {
				denied++
			}
			if event.State == CallLateFinished && strings.Contains(event.Note, "after auto-denial") {
				late++
			}
		}
		if denied != 2 || late != 2 {
			t.Fatalf("expected two denials and two late exits, got %d and %d", denied, late)
		}
	})
}
func (f approvalForegroundFixture) submit(ctx context.Context, code string) <-chan toolReply {
	return executeAsync(ctx, f.run, backgroundRunArgs(code, f.mode.CatalogVersion()))
}

func approvalLiveExecution(t *testing.T, m *CodeMode, id string) *execution {
	t.Helper()
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	for e := range m.live {
		if id == "" || e.id == id {
			return e
		}
	}
	t.Fatalf("missing live execution %q", id)
	return nil
}

func drainApprovalEvents(events chan CallEvent) (out []CallEvent) {
	for {
		select {
		case event := <-events:
			out = append(out, event)
		default:
			return out
		}
	}
}

func approvalSoftReply(t *testing.T, reply toolReply, texts ...string) {
	t.Helper()
	if reply.err != nil || reply.result == nil || !reply.result.IsError() {
		t.Fatalf("want soft failure, got %+v / %v", reply.result, reply.err)
	}
	for _, text := range texts {
		if !strings.Contains(reply.result.Content, text) {
			t.Fatalf("want %q in %q", text, reply.result.Content)
		}
	}
}

func checkApprovalCounts(t *testing.T, e *execution, approving, pending, host int) {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.wallApproving != approving || e.pendingCalls != pending || e.hostOutstanding != host {
		t.Fatalf("approving=%d pending=%d host=%d; want %d/%d/%d", e.wallApproving, e.pendingCalls, e.hostOutstanding,
			approving, pending, host)
	}
}

func TestWallClockApprovalCredit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gate <-chan struct{}
		f := connectApprovalForeground(t, &applyTagTool{}, Config{WallClock: 200 * time.Millisecond},
			func(tool.ToolInfo, json.RawMessage) bool { <-gate; return true })
		var release func()
		gate, release = testGate(t)
		reply := f.submit(t.Context(), `await `+approvalCall+`;`+approvalPark)
		id := f.trace.until(t, "wall_window_opened", "", 1)

		f.clock.Advance(500 * time.Millisecond)
		synctest.Wait()
		select {
		case got := <-reply:
			t.Fatalf("response during approval: %+v", got)
		default:
		}
		if n, _ := f.trace.count("wall_tick_seen", id); n != 0 {
			t.Fatalf("wall tick during approval: %d", n)
		}
		release()
		f.trace.until(t, "wall_rearmed", id, 1)
		synctest.Wait()

		f.clock.Advance(200 * time.Millisecond)
		approvalSoftReply(t, receive(t, reply), "timeout", "(approval_wait_ms=500)")
		f.mode.Close()
		var sequence []CallState
		for _, event := range drainApprovalEvents(f.events) {
			if event.CallID == 1 && event.State != CallQueued {
				sequence = append(sequence, event.State)
			}
			if event.State == CallResponseReturned && event.Note != "approval_wait_ms=500" {
				t.Fatalf("response note: %+v", event)
			}
		}
		if fmt.Sprint(sequence) != "[approving started finished]" {
			t.Fatalf("call sequence: %v", sequence)
		}
	})
}

func TestWallClockFireDuringApproving(t *testing.T) {
	t.Run("stale_tick_while_window_open", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sensitive := &approvalGateTool{}
			var callback <-chan struct{}
			f := connectApprovalForeground(t, sensitive, Config{WallClock: 200 * time.Millisecond},
				func(tool.ToolInfo, json.RawMessage) bool { <-callback; return true })
			var releaseCallback func()
			callback, releaseCallback = testGate(t)
			info, releaseInfo := testGate(t)
			sensitive.beforeInfo = func() { <-info }
			releaseTick := f.trace.pause(t, "wall_tick_seen")
			reply := f.submit(t.Context(), `await `+approvalCall+`;`+approvalPark)
			id := f.trace.until(t, "wall_timer_created", "", 1)
			e := approvalLiveExecution(t, f.mode, id)
			synctest.Wait()
			e.mu.Lock()
			old := e.wallTimer.(*manualTimer)
			e.mu.Unlock()
			// Inject a delivered tick without advancing Now to the deadline:
			// opening a real window must invalidate this in-flight tick.
			old.tick <- f.clock.Now()
			f.trace.until(t, "wall_tick_seen", id, 1)
			releaseInfo()
			f.trace.until(t, "wall_window_opened", id, 1)
			releaseTick()
			synctest.Wait()
			e.mu.Lock()
			causeSet := e.causeSet
			e.mu.Unlock()
			if causeSet {
				t.Fatal("stale tick registered a cause while the approval window was open")
			}
			f.clock.Advance(300 * time.Millisecond)
			releaseCallback()
			f.trace.until(t, "wall_rearmed", id, 1)
			synctest.Wait()
			f.clock.Advance(200 * time.Millisecond)
			f.trace.until(t, "wall_tick_seen", id, 2)
			approvalSoftReply(t, receive(t, reply), "timeout", "approval_wait_ms=300")
		})
	})
	for _, workerFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("worker_first=%t", workerFirst), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sensitive := &approvalGateTool{}
				var prompts atomic.Int32
				f := connectApprovalForeground(t, sensitive, Config{WallClock: 200 * time.Millisecond},
					func(tool.ToolInfo, json.RawMessage) bool { prompts.Add(1); return true })
				infoGate, releaseInfo := testGate(t)
				infoReached := make(chan struct{})
				sensitive.beforeInfo = func() { close(infoReached); <-infoGate }
				var releaseTick func()
				if workerFirst {
					releaseTick = f.trace.pause(t, "wall_tick_seen")
				}
				reply := f.submit(t.Context(), `await `+approvalCall)
				receive(t, infoReached)
				e := approvalLiveExecution(t, f.mode, "")

				f.clock.Advance(200 * time.Millisecond)
				f.trace.until(t, "wall_tick_seen", e.id, 1)
				if workerFirst {
					releaseInfo()
					receive(t, e.wallFire)
					releaseTick()
				} else {
					receive(t, e.wallFire)
					releaseInfo()
				}
				approvalSoftReply(t, receive(t, reply), "timeout", "approval_wait_ms=0")
				f.trace.until(t, "wall_driver_exited", e.id, 1)
				synctest.Wait()
				f.mode.Close()
				checkApprovalCounts(t, e, 0, 0, 0)
				var stopping, cancelled int
				for _, event := range drainApprovalEvents(f.events) {
					switch event.State {
					case CallStopping:
						stopping++
					case CallCancelledBeforeStart:
						cancelled++
					case CallLateFinished:
						t.Fatalf("unexpected late cause: %+v", event)
					}
				}
				n, _ := f.trace.count("wall_window_opened", e.id)
				if stopping != 1 || cancelled != 1 || prompts.Load() != 0 || n != 0 {
					t.Fatalf("stops=%d cancelled=%d prompts=%d windows=%d", stopping, cancelled, prompts.Load(), n)
				}
			})
		})
	}
}

func TestApprovalAutoDeny(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gate <-chan struct{}
		sensitive := &applyTagTool{}
		f := connectApprovalForeground(t, sensitive, Config{
			ApprovalWaitTimeout: 100 * time.Millisecond, HostDrainTimeout: 20 * time.Millisecond,
		}, func(tool.ToolInfo, json.RawMessage) bool { <-gate; return true })
		var release func()
		gate, release = testGate(t)
		reply := f.submit(t.Context(), `try { await `+approvalCall+`; } catch(e) { return e; }`)
		id := f.trace.until(t, "approval_countdown_created", "", 1)
		e := approvalLiveExecution(t, f.mode, id)
		synctest.Wait()

		f.clock.Advance(100 * time.Millisecond)
		f.trace.until(t, "approval_countdown_fired", id, 1)
		f.trace.until(t, "host_drain_timer_created", id, 1)
		f.clock.Advance(20 * time.Millisecond)
		got := receive(t, reply)
		var denied Failure
		if got.err != nil || got.result == nil || got.result.IsError() ||
			json.Unmarshal([]byte(got.result.Content), &denied) != nil ||
			denied.Kind != FailureDenied || !strings.Contains(denied.Message, "auto-denied (approval_wait_ms=100)") {
			t.Fatalf("want catchable auto-denial with no cleanup suffix: %+v / %v", got.result, got.err)
		}
		if s := f.mode.Snapshot(); s.HostOutstanding != 1 || s.LiveRuns != 1 {
			t.Fatalf("callback should still be live: %+v", s)
		}
		checkApprovalCounts(t, e, 0, 0, 1)
		synctest.Wait()
		var deniedEvents int
		for _, event := range drainApprovalEvents(f.events) {
			switch event.State {
			case CallCleanupComplete:
				t.Fatal("cleanup before callback returned")
			case CallDenied:
				if !strings.Contains(event.Note, "auto-denied (approval_wait_ms=100)") {
					t.Fatalf("wrong denial note: %+v", event)
				}
				deniedEvents++
			}
		}
		release()
		f.mode.Close()
		checkApprovalCounts(t, e, 0, 0, 0)
		var late, joined uint64
		for _, event := range drainApprovalEvents(f.events) {
			switch {
			case event.State == CallLateFinished && event.CallID == 1 && strings.Contains(event.Note, "after auto-denial"):
				late = event.Seq
			case event.State == CallCleanupComplete:
				joined = event.Seq
			case event.CallID == 1:
				t.Fatalf("second call settlement: %+v", event)
			}
		}
		if s := f.mode.Snapshot(); s.HostOutstanding != 0 || s.LiveRuns != 0 ||
			deniedEvents != 1 || late == 0 || joined <= late || sensitive.calls != 0 {
			t.Fatalf("after join: %+v, denials=%d late=%d cleanup=%d tool calls=%d", s, deniedEvents, late, joined, sensitive.calls)
		}
	})
}

func TestCloseDuringApproving(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gate <-chan struct{}
		f := connectApprovalForeground(t, &applyTagTool{},
			Config{VMExitTimeout: 20 * time.Millisecond, HostDrainTimeout: 20 * time.Millisecond},
			func(tool.ToolInfo, json.RawMessage) bool { <-gate; return true })
		var release func()
		gate, release = testGate(t)
		reply := f.submit(t.Context(), `await Promise.all([`+approvalCall+`,`+approvalCall+`]);`)
		id := f.trace.until(t, "approval_countdown_created", "", 2)
		e := approvalLiveExecution(t, f.mode, id)
		synctest.Wait()
		closed := make(chan struct{})
		go func() { f.mode.Close(); close(closed) }()

		f.trace.until(t, "drain_bound_timer_created", id, 1)
		synctest.Wait()
		f.clock.Advance(20 * time.Millisecond)
		approvalSoftReply(t, receive(t, reply), "cancelled")
		receive(t, e.wallQuit)
		f.trace.until(t, "wall_driver_exited", id, 1)
		f.trace.until(t, "countdown_driver_exited", id, 1)
		checkApprovalCounts(t, e, 1, 1, 1)
		release()
		receive(t, closed)
		checkApprovalCounts(t, e, 0, 0, 0)
		var cancelled int
		for _, event := range drainApprovalEvents(f.events) {
			if event.State == CallCancelledBeforeStart {
				cancelled++
			}
		}
		f.clock.Advance(DefaultApprovalWaitTimeout)
		synctest.Wait()
		if s := f.mode.Snapshot(); s.DroppedEvents != 0 || cancelled != 2 {
			t.Fatalf("post-Close snapshot=%+v cancelled=%d", s, cancelled)
		}
	})
}

func TestParentCancelDuringApproving(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gate <-chan struct{}
		f := connectApprovalForeground(t, &applyTagTool{}, Config{
			WallClock: 200 * time.Millisecond, VMExitTimeout: 20 * time.Millisecond, HostDrainTimeout: 20 * time.Millisecond,
		}, func(tool.ToolInfo, json.RawMessage) bool { <-gate; return true })
		var release func()
		gate, release = testGate(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		reply := f.submit(ctx, `await `+approvalCall)
		id := f.trace.until(t, "wall_window_opened", "", 1)
		e := approvalLiveExecution(t, f.mode, id)
		synctest.Wait()

		f.clock.Advance(300 * time.Millisecond)
		cancel()
		f.trace.until(t, "drain_bound_timer_created", id, 1)
		synctest.Wait()
		e.mu.Lock()
		cause, window, timer := e.cause, e.wallWindow, e.wallTimer
		e.mu.Unlock()
		if cause != FailureCancelled || window.IsZero() || timer != nil {
			t.Fatalf("cancellation should preserve accounting only: %s %v %v", cause, window, timer)
		}
		f.clock.Advance(20 * time.Millisecond)
		approvalSoftReply(t, receive(t, reply), "cancelled")
		f.clock.Advance(time.Second)
		release()
		f.mode.Close()
		checkApprovalCounts(t, e, 0, 0, 0)
		var cancelled, responses int
		for _, event := range drainApprovalEvents(f.events) {
			switch event.State {
			case CallResponseReturned:
				responses++
				if event.Note != "approval_wait_ms=320" {
					t.Fatalf("wrong response snapshot: %+v", event)
				}
			case CallCancelledBeforeStart:
				cancelled++
			}
		}
		closes, _ := f.trace.count("wall_window_closed", id)
		ticks, _ := f.trace.count("wall_tick_seen", id)
		if closes != 1 || ticks != 0 || cancelled != 1 || responses != 1 {
			t.Fatalf("closes=%d ticks=%d cancelled=%d responses=%d", closes, ticks, cancelled, responses)
		}
	})
}

func TestCallbackPanicDuringApproving(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gate <-chan struct{}
		var prompts atomic.Int32
		f := connectApprovalForeground(t, &applyTagTool{}, Config{}, func(tool.ToolInfo, json.RawMessage) bool {
			if prompts.Add(1) == 1 {
				<-gate
				panic("approval test panic")
			}
			return true
		})
		var release func()
		gate, release = testGate(t)
		beforeHardExit := f.trace.pause(t, "wall_window_closed")
		first := f.submit(t.Context(), `await `+approvalCall)
		id := f.trace.until(t, "wall_window_opened", "", 1)
		e := approvalLiveExecution(t, f.mode, id)
		f.clock.Advance(10 * time.Millisecond)
		release()
		f.trace.until(t, "wall_window_closed", id, 1)
		e.mu.Lock()
		causeBefore := e.causeSet
		e.mu.Unlock()
		checkApprovalCounts(t, e, 0, 1, 1)
		if causeBefore || len(f.mode.approvalSlot) != 0 {
			t.Fatal("window must close after slot release and before hard exit")
		}
		beforeHardExit()
		got := receive(t, first)
		e.mu.Lock()
		cause := e.cause
		e.mu.Unlock()
		if got.result != nil || got.err == nil || !strings.Contains(got.err.Error(), "approval callback panicked") ||
			cause != FailureInternal {
			t.Fatalf("want hard approval error, got %+v / %v, cause %q", got.result, got.err, cause)
		}
		synctest.Wait()
		checkApprovalCounts(t, e, 0, 0, 0)
		if s := f.mode.Snapshot(); s.LiveRuns != 0 {
			t.Fatalf("hard fault did not finish joining: %+v", s)
		}
		next := receive(t, f.submit(t.Context(), `return (await `+approvalCall+`).content;`))
		if next.err != nil || next.result == nil || next.result.Content != "tagged" {
			t.Fatalf("fresh approval failed: %+v / %v", next.result, next.err)
		}
		for _, point := range []hostPoint{"wall_window_opened", "wall_window_closed"} {
			if n, _ := f.trace.count(point, ""); n != 2 {
				t.Fatalf("%s reached %d times, want one per execution", point, n)
			}
		}
	})
}

func TestApprovalAutoDenyQueuedCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gate <-chan struct{}
		var prompts atomic.Int32
		sensitive := &approvalGateTool{}
		f := connectApprovalForeground(t, sensitive, Config{ApprovalWaitTimeout: 100 * time.Millisecond},
			func(tool.ToolInfo, json.RawMessage) bool { prompts.Add(1); <-gate; return true })
		var release func()
		gate, release = testGate(t)
		infoGate, releaseSecond := testGate(t)
		var infos atomic.Int32
		sensitive.beforeInfo = func() {
			if infos.Add(1) == 2 {
				<-infoGate
			}
		}
		reply := f.submit(t.Context(), `return (await Promise.all([`+approvalCall+`.catch(e=>e),`+
			approvalCall+`.catch(e=>e)])).map(e=>e.kind);`)
		id := f.trace.until(t, "approval_countdown_created", "", 1)
		synctest.Wait()
		if prompts.Load() != 1 {
			t.Fatalf("first callback never took slot: %d", prompts.Load())
		}
		releaseSecond()
		f.trace.until(t, "approval_countdown_created", id, 2)
		e := approvalLiveExecution(t, f.mode, id)
		synctest.Wait()

		f.clock.Advance(100 * time.Millisecond)
		f.trace.until(t, "host_drain_timer_created", id, 1)
		checkApprovalCounts(t, e, 0, 0, 2)
		release()
		got := receive(t, reply)
		f.mode.Close()
		checkApprovalCounts(t, e, 0, 0, 0)
		if got.err != nil || got.result == nil || got.result.IsError() ||
			got.result.Content != `["denied","denied"]` || prompts.Load() != 1 || sensitive.calls != 0 {
			t.Fatalf("queued denial: %+v / %v, prompts=%d tool calls=%d", got.result, got.err, prompts.Load(), sensitive.calls)
		}
		denied, late := map[uint64]int{}, map[uint64]int{}
		for _, event := range drainApprovalEvents(f.events) {
			switch {
			case event.State == CallDenied && strings.Contains(event.Note, "auto-denied"):
				denied[event.CallID]++
			case event.State == CallLateFinished && strings.Contains(event.Note, "after auto-denial"):
				late[event.CallID]++
			case event.CallID != 0 && event.State != CallQueued && event.State != CallApproving:
				t.Fatalf("unexpected second settlement: %+v", event)
			}
		}
		for _, id := range []uint64{1, 2} {
			if denied[id] != 1 || late[id] != 1 {
				t.Fatalf("call %d denials=%d late exits=%d", id, denied[id], late[id])
			}
		}
	})
}

func (t *applyTagTool) Info() tool.ToolInfo {
	ps := tool.NewParameterSchema()
	ps.Properties["projectId"] = tool.Property{Type: "string"}
	ps.Properties["tag"] = tool.Property{Type: "string"}
	ps.Required = []string{"projectId", "tag"}
	return tool.ToolInfo{Name: "applyTag", Parameters: ps, RequiresApproval: true}
}

func (t *applyTagTool) Execute(_ context.Context, _ json.RawMessage) (*tool.ToolResult, error) {
	t.calls++
	return tool.NewTextResult("tagged"), nil
}

func setupPair(t *testing.T, apply *applyTagTool, opts ...Option) (*CodeMode, *tool.Registry, *runCodeTool) {
	t.Helper()
	source := tool.NewRegistry()
	model := tool.NewRegistry()
	if err := source.Register(&listIssuesTool{}); err != nil {
		t.Fatalf("register listIssues: %v", err)
	}
	if err := source.Register(apply); err != nil {
		t.Fatalf("register applyTag: %v", err)
	}
	m, err := Connect(context.Background(), source, model, Config{}, opts...)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(m.Close)
	current, ok := model.Get(m.name)
	if !ok {
		t.Fatalf("run_code not registered")
	}
	wrapper, ok := current.(*runCodeTool)
	if !ok {
		t.Fatalf("model registry entry is not the run_code wrapper")
	}
	return m, model, wrapper
}

func runScript(t *testing.T, wrapper *runCodeTool, code string) *tool.ToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	args, _ := json.Marshal(map[string]string{"code": code, "catalog_version": wrapper.gen.version})
	res, err := wrapper.Execute(ctx, args)
	if err != nil {
		t.Fatalf("execute returned hard error: %v", err)
	}
	return res
}

func TestEndToEndScriptFlow(t *testing.T) {
	apply := &applyTagTool{}
	var approvals []string
	var mu = make(chan struct{}, 1)
	m, model, wrapper := setupPair(t, apply, WithApproval(func(info tool.ToolInfo, _ json.RawMessage) bool {
		mu <- struct{}{}
		approvals = append(approvals, info.Name)
		<-mu
		return true
	}))
	if n := len(model.List()); n != 1 {
		t.Fatalf("model registry must expose only run_code, got %d tools", n)
	}
	// The catalog the model actually sees: purpose lines for described
	// tools, the quoted-name fallback for undescribed ones, within budget.
	desc := wrapper.gen.description
	if !strings.Contains(desc, "// lists issues for a project") {
		t.Fatalf("run_code description missing listIssues purpose: %q", desc)
	}
	if !strings.Contains(desc, `tools["listIssues"](`) {
		t.Fatalf("run_code description missing listIssues signature: %q", desc)
	}
	if !strings.Contains(desc, "// \"applyTag\"") {
		t.Fatalf("run_code description missing applyTag name fallback: %q", desc)
	}
	if !strings.Contains(desc, "0 omitted") {
		t.Fatalf("expected all declarations inline: %q", desc)
	}
	if n := len([]rune(desc)); n > DefaultDescriptionBudget {
		t.Fatalf("run_code description over default budget: %d runes", n)
	}
	res := runScript(t, wrapper, `const r1 = await tools["listIssues"]({projectId: "P1"});
const open = r1.value.items.filter(i => i.status === "open").length;
if (open > 0) { await tools["applyTag"]({projectId: "P1", tag: "needs-triage"}); }
return [{projectId: "P1", open}];`)
	if res.IsError() {
		t.Fatalf("expected success, got error result: %s", res.Content)
	}
	if !strings.Contains(res.Content, `"open":1`) {
		t.Fatalf("content missing summary: %s", res.Content)
	}
	if res.Data != nil {
		t.Fatalf("outer Data must stay nil (D11.2), got %s", res.Data)
	}
	if len(res.Images) != 0 {
		t.Fatalf("no images expected")
	}
	if apply.calls != 1 {
		t.Fatalf("applyTag executed %d times, want 1", apply.calls)
	}
	if len(approvals) != 1 || approvals[0] != "applyTag" {
		t.Fatalf("nested approvals = %v, want [applyTag]", approvals)
	}
	_ = m
}

func TestEndToEndDenialCatch(t *testing.T) {
	apply := &applyTagTool{}
	m, _, wrapper := setupPair(t, apply, WithApproval(func(tool.ToolInfo, json.RawMessage) bool { return false }))
	res := runScript(t, wrapper, `try {
  await tools["applyTag"]({projectId: "P1", tag: "x"});
  return "unexpected success";
} catch (e) {
  if (e.kind !== "denied") { return "wrong kind: " + e.kind; }
  return "caught " + e.kind;
}`)
	if res.IsError() {
		t.Fatalf("denial must be catchable, got error: %s", res.Content)
	}
	if !strings.Contains(res.Content, "caught denied") {
		t.Fatalf("unexpected content: %s", res.Content)
	}
	if apply.calls != 0 {
		t.Fatalf("denied tool must not execute, calls=%d", apply.calls)
	}
	_ = m
}

func TestStaleCatalogVersionRejected(t *testing.T) {
	apply := &applyTagTool{}
	m, _, wrapper := setupPair(t, apply)
	args, _ := json.Marshal(map[string]string{"code": "return 1;", "catalog_version": "gen-999"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := wrapper.Execute(ctx, args)
	if err != nil {
		t.Fatalf("hard error: %v", err)
	}
	if !res.IsError() {
		t.Fatalf("stale version must be rejected")
	}
	if strings.Contains(res.Content, "tools[") || strings.Contains(res.Content, "gen-2") {
		t.Fatalf("stale rejection must not carry another generation's declarations: %s", res.Content)
	}
	// refresh publishes a new generation; the old wrapper keeps its own version
	if err := m.Refresh(); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	res2, _ := wrapper.Execute(ctx, args)
	if !res2.IsError() {
		t.Fatalf("old wrapper must still reject the stale version after refresh")
	}
}

func TestScriptErrorSoft(t *testing.T) {
	apply := &applyTagTool{}
	m, _, wrapper := setupPair(t, apply)
	res := runScript(t, wrapper, `throw new Error("boom")`)
	if !res.IsError() {
		t.Fatalf("script error must be a soft error result")
	}
	if !strings.Contains(res.Content, "boom") {
		t.Fatalf("error message missing: %s", res.Content)
	}
	_ = m
}

func TestEncodingFailure(t *testing.T) {
	apply := &applyTagTool{}
	m, _, wrapper := setupPair(t, apply)
	res := runScript(t, wrapper, `return {fn: function() {}}`)
	if !res.IsError() {
		t.Fatalf("function in result must fail encoding")
	}
	if !strings.Contains(res.Content, "function") {
		t.Fatalf("unexpected message: %s", res.Content)
	}
	_ = m
}

func TestUnawaitedCalls(t *testing.T) {
	apply := &applyTagTool{}
	m, _, wrapper := setupPair(t, apply, WithApproval(func(tool.ToolInfo, json.RawMessage) bool { return true }))
	res := runScript(t, wrapper, `tools["listIssues"]({projectId: "P1"}); return "done"`)
	if !res.IsError() {
		t.Fatalf("unawaited admitted call must terminate the run with an error result")
	}
	_ = m
}

func TestOuterDataAndOutputHelper(t *testing.T) {
	apply := &applyTagTool{}
	m, _, wrapper := setupPair(t, apply)
	res := runScript(t, wrapper, `return output({a: 1});`)
	if res.IsError() {
		t.Fatalf("output helper failed: %s", res.Content)
	}
	if !strings.Contains(res.Content, `"a":1`) {
		t.Fatalf("content: %s", res.Content)
	}
	_ = m
}

func TestWallClockTimeout(t *testing.T) {
	apply := &applyTagTool{}
	source := tool.NewRegistry()
	model := tool.NewRegistry()
	if err := source.Register(&listIssuesTool{}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := source.Register(apply); err != nil {
		t.Fatalf("register: %v", err)
	}
	m, err := Connect(context.Background(), source, model, Config{WallClock: 200 * time.Millisecond, VMExitTimeout: 300 * time.Millisecond, HostDrainTimeout: 300 * time.Millisecond},
		WithApproval(func(tool.ToolInfo, json.RawMessage) bool { return true }))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(m.Close)
	current, _ := model.Get(m.name)
	wrapper := current.(*runCodeTool)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	args, _ := json.Marshal(map[string]string{"code": `await new Promise(() => {}); return 1;`, "catalog_version": wrapper.gen.version})
	start := time.Now()
	res, err := wrapper.Execute(ctx, args)
	if err != nil {
		t.Fatalf("hard error: %v", err)
	}
	if !res.IsError() || !strings.Contains(res.Content, "timeout") {
		t.Fatalf("expected timeout soft error, got: %s", res.Content)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("timeout response took too long: %v", elapsed)
	}
}

func TestMaxCallsTerminal(t *testing.T) {
	apply := &applyTagTool{}
	source := tool.NewRegistry()
	model := tool.NewRegistry()
	if err := source.Register(&listIssuesTool{}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := source.Register(apply); err != nil {
		t.Fatalf("register: %v", err)
	}
	m, err := Connect(context.Background(), source, model, Config{MaxCalls: 4},
		WithApproval(func(tool.ToolInfo, json.RawMessage) bool { return true }))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(m.Close)
	current, _ := model.Get(m.name)
	wrapper := current.(*runCodeTool)
	res := runScript(t, wrapper, `for (let i = 0; i < 20; i++) { await tools["listIssues"]({projectId: "P1"}); } return "ok"`)
	if !res.IsError() || !strings.Contains(res.Content, "call_limit") {
		t.Fatalf("expected call_limit soft error, got: %s", res.Content)
	}
}

func TestRefreshGenerations(t *testing.T) {
	apply := &applyTagTool{}
	m, model, wrapper := setupPair(t, apply)
	v1 := wrapper.gen.version
	if err := m.Refresh(); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	current, _ := model.Get(m.name)
	wrapper2 := current.(*runCodeTool)
	if wrapper2.gen.version == v1 {
		t.Fatalf("refresh must publish a new generation")
	}
	if v1 != wrapper.gen.version {
		t.Fatalf("old wrapper must keep its own generation")
	}
	// script via old wrapper still works with the old catalog
	res := runScript(t, wrapper, `const r = await tools["listIssues"]({projectId: "P1"}); return r.value.items.length;`)
	if res.IsError() {
		t.Fatalf("old generation execution failed: %s", res.Content)
	}
	// a tool added after g1 is not even bound in g1's tools object; the
	// call must fail inside the script and the tool must never execute
	genericCalls := 0
	_ = genericCalls
	res2 := runScript(t, wrapper, `try { await tools["newTool"]({}); return "bad"; } catch (e) { return "caught " + (e.kind || e.name); }`)
	if !strings.Contains(res2.Content, "caught") {
		t.Fatalf("g1 must not reach g2-only tools: %s", res2.Content)
	}
	if strings.Contains(res2.Content, "ok") {
		t.Fatalf("newTool executed under g1: %s", res2.Content)
	}
}

func source2Register(t *testing.T, m *CodeMode, name string) *tool.Registry {
	t.Helper()
	ps := tool.NewParameterSchema()
	if err := m.source.Register(&genericTool{name: name, params: ps}); err != nil {
		t.Fatalf("register %s: %v", name, err)
	}
	return m.source
}

type genericTool struct {
	name   string
	params tool.ParameterSchema
}

func (t *genericTool) Info() tool.ToolInfo { return tool.ToolInfo{Name: t.name, Parameters: t.params} }

func (t *genericTool) Execute(_ context.Context, _ json.RawMessage) (*tool.ToolResult, error) {
	return tool.NewTextResult("ok"), nil
}

// cjkTool carries a mutable description with an integer property, so every
// generation built from it includes one schema note. The name exercises a
// non-ASCII tool name end to end.
type cjkTool struct {
	desc  string
	calls int
}

func (t *cjkTool) Info() tool.ToolInfo {
	ps := tool.NewParameterSchema()
	ps.Properties["q"] = tool.Property{Type: "integer"}
	ps.Required = []string{"q"}
	// The string-typed index signature conflicts with the number-typed q,
	// so every generation built from this tool carries one schema note and
	// one schema diagnostic.
	ps.AdditionalPropertiesSchema = &tool.Property{Type: "string"}
	return tool.ToolInfo{Name: "查数据", Description: t.desc, Parameters: ps}
}

func (t *cjkTool) Execute(_ context.Context, _ json.RawMessage) (*tool.ToolResult, error) {
	t.calls++
	return tool.NewTextResult("ok"), nil
}

func connectCjk(t *testing.T, budget int) (*CodeMode, *runCodeTool, error) {
	t.Helper()
	source := tool.NewRegistry()
	model := tool.NewRegistry()
	if err := source.Register(&cjkTool{desc: "查询数据库并返回结果，包含😀表情与中文说明。"}); err != nil {
		t.Fatalf("register cjk tool: %v", err)
	}
	m, err := Connect(context.Background(), source, model, Config{DescriptionBudget: budget})
	if err != nil {
		return nil, nil, err
	}
	t.Cleanup(m.Close)
	current, ok := model.Get(m.Name())
	if !ok {
		t.Fatalf("run_code not registered")
	}
	return m, current.(*runCodeTool), nil
}

func TestDescriptionBudgetBoundary(t *testing.T) {
	// Learn the exact assembled rune count with a budget that cannot fail.
	_, big, err := connectCjk(t, 1<<20)
	if err != nil {
		t.Fatalf("connect with a large budget: %v", err)
	}
	desc := big.gen.description
	// The assembled string must actually carry the fields under test: the
	// purpose line, the signature (the index signature makes the declared
	// type carry the diagnostic-producing construct), the integer schema
	// note, the diagnostic count summary and fragments of the fixed
	// preamble. Both degradation channels and the fixed text land inside
	// the budget that the boundary below exercises.
	if len(big.gen.docs.Diagnostics) == 0 {
		t.Fatalf("reference pool must produce schema diagnostics, got %v", big.gen.docs.Diagnostics)
	}
	for _, want := range []string{
		"// 查询数据库并返回结果，包含😀表情与中文说明。",
		`tools["查数据"](args: { "q": number; [k: string]: string; }): Promise<ToolValue>`,
		"Declaration notes:",
		"integer",
		"1 schema constructs are degraded",
		"Executes a JavaScript (ECMAScript subset; no Node APIs) script against the business tools",
		"1 listed, 0 omitted",
	} {
		if !strings.Contains(desc, want) {
			t.Fatalf("assembled description missing %q: %q", want, desc)
		}
	}
	r := len([]rune(desc))
	// A budget exactly equal to the assembled size succeeds (the check is
	// strictly greater-than); one rune under omits the whole declaration.
	_, eq, err := connectCjk(t, r)
	if err != nil {
		t.Fatalf("budget equal to the assembled size must succeed: %v", err)
	}
	if eq.gen.description != desc {
		t.Fatalf("assembled description must be identical across fresh connects")
	}
	head := r - len([]rune(big.gen.docs.Declarations))
	for _, budget := range []int{r - 1, head} {
		_, omitted, err := connectCjk(t, budget)
		if err != nil || !strings.Contains(omitted.gen.description, "0 listed, 1 omitted") || omitted.gen.docs.Declarations != "" {
			t.Fatalf("budget %d must omit whole declaration: %v", budget, err)
		}
		assertDiscoveryDetail(t, omitted, big.gen.tools[0], big.gen.tools[0].Description)
	}
	_, _, err = connectCjk(t, head-1)
	want := fmt.Sprintf("codemode description head needs %d runes, over the %d-rune budget (increase DescriptionBudget)", head, head-1)
	if err == nil || err.Error() != want {
		t.Fatalf("head budget error = %v, want %s", err, want)
	}
}

func TestConnectBudgetOverflowAndLevers(t *testing.T) {
	long := strings.Repeat("用途", 5000) // 10000 runes
	source := tool.NewRegistry()
	model := tool.NewRegistry()
	if err := source.Register(&cjkTool{desc: long}); err != nil {
		t.Fatalf("register: %v", err)
	}
	// Reference connect with a large budget: both connects are fresh gen-1
	// over the same pool, so the assembled strings are identical and the
	// reported total can be pinned exactly. The total exceeds the raw
	// description text because the fixed preamble and notes also count.
	refModel := tool.NewRegistry()
	mRef, err := Connect(context.Background(), source, refModel, Config{DescriptionBudget: 20000})
	if err != nil {
		t.Fatalf("reference connect: %v", err)
	}
	t.Cleanup(mRef.Close)
	cur, _ := refModel.Get(mRef.Name())
	wrapper2 := cur.(*runCodeTool)
	if !strings.Contains(wrapper2.gen.description, "// "+long+"\n") {
		t.Fatalf("description must carry the full purpose line, got %d runes", len([]rune(wrapper2.gen.description)))
	}
	total := len([]rune(wrapper2.gen.description))
	if total <= 10000 {
		t.Fatalf("assembled description must exceed the raw description text, got %d runes", total)
	}

	m, err := Connect(context.Background(), source, model, Config{})
	if err != nil {
		t.Fatalf("default budget must omit a 10000-rune description: %v", err)
	}
	if got := m.ToolInfo().Description; !strings.Contains(got, "0 listed, 1 omitted") || strings.Contains(got, long) {
		t.Fatalf("long declaration was not wholly omitted: %q", got)
	}
	head := len([]rune(m.ToolInfo().Description))
	m.Close()
	if _, err := Connect(context.Background(), source, model, Config{DescriptionBudget: head - 1}); err == nil ||
		!strings.Contains(err.Error(), "description head needs") || len(model.List()) != 0 {
		t.Fatalf("fixed-head overflow must fail before registering: %v", err)
	}

	// WithToolFilter keeps the short tool only: catalog and allow-set both
	// exclude the long one.
	source3 := tool.NewRegistry()
	model3 := tool.NewRegistry()
	longTool := &cjkTool{desc: long}
	if err := source3.Register(longTool); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := source3.Register(&listIssuesTool{}); err != nil {
		t.Fatalf("register short: %v", err)
	}
	m3, err := Connect(context.Background(), source3, model3, Config{}, WithToolFilter("listIssues"))
	if err != nil {
		t.Fatalf("filtered connect must succeed: %v", err)
	}
	t.Cleanup(m3.Close)
	current3, _ := model3.Get(m3.Name())
	wrapper3 := current3.(*runCodeTool)
	if strings.Contains(wrapper3.gen.description, "查数据") {
		t.Fatalf("filtered catalog must exclude the long tool")
	}
	if !strings.Contains(wrapper3.gen.description, "// lists issues for a project") {
		t.Fatalf("filtered catalog must keep the short tool's purpose")
	}
	res := runScript(t, wrapper3, `return (await tools["listIssues"]({projectId: "P1"})).value.items.length;`)
	if res.IsError() {
		t.Fatalf("filtered allow-set must still call the short tool: %s", res.Content)
	}
	// The catalog counts exactly one exposed tool, and the filtered-out
	// tool is unreachable from the script: its name resolves to no function
	// and the tool never executes.
	if !strings.Contains(wrapper3.gen.description, "Tools exposed: 1 (1 listed, 0 omitted)") {
		t.Fatalf("filtered catalog must expose exactly one tool: %q", wrapper3.gen.description)
	}
	res2 := runScript(t, wrapper3, `try { return await tools["查数据"]({q: 1}); } catch (e) { return "caught"; }`)
	if res2.IsError() || !strings.Contains(res2.Content, "caught") {
		t.Fatalf("filtered-out tool must be unreachable: %s", res2.Content)
	}
	if longTool.calls != 0 {
		t.Fatalf("filtered-out tool must never execute, got %d calls", longTool.calls)
	}
}

func TestRefreshDeclarationGrowthPublishes(t *testing.T) {
	source := tool.NewRegistry()
	model := tool.NewRegistry()
	if err := source.Register(&cjkTool{desc: "短用途"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	m, err := Connect(context.Background(), source, model, Config{DescriptionBudget: 3500})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(m.Close)
	current, _ := model.Get(m.Name())
	wrapper := current.(*runCodeTool)
	before, vBefore := wrapper.gen.description, wrapper.gen.version

	// Same name and schema, now a declaration that cannot fit.
	if err := source.Replace(&cjkTool{desc: strings.Repeat("长", 5000)}); err != nil {
		t.Fatalf("replace: %v", err)
	}
	if err := m.Refresh(); err != nil {
		t.Fatalf("refresh should publish the omitted declaration: %v", err)
	}
	current2, _ := model.Get(m.Name())
	wrapper2 := current2.(*runCodeTool)
	if wrapper2 == wrapper || !strings.Contains(wrapper2.gen.description, "0 listed, 1 omitted") {
		t.Fatalf("refresh did not publish a new wrapper with an omission")
	}
	if wrapper.gen.version != vBefore || wrapper.gen.description != before {
		t.Fatalf("old wrapper must keep its published generation")
	}
	for _, tc := range []struct {
		w    *runCodeTool
		want string
	}{{wrapper, "短用途"}, {wrapper2, strings.Repeat("长", 5000)}} {
		assertDiscoveryDetail(t, tc.w, wrapper.gen.tools[0], tc.want)
	}
}

func TestRefreshDescriptionOnlyUpdate(t *testing.T) {
	source := tool.NewRegistry()
	model := tool.NewRegistry()
	if err := source.Register(&cjkTool{desc: "第一版用途"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	m, err := Connect(context.Background(), source, model, Config{})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(m.Close)
	current, _ := model.Get(m.Name())
	wrapper := current.(*runCodeTool)
	oldDesc, oldVer := wrapper.gen.description, wrapper.gen.version

	// Same name, same schema, new description only. The old wrapper calls
	// the live tool without catalog_stale: the fingerprint covers only the
	// parameter schema (a schema change, by contrast, rejects calls as
	// catalog_stale — covered in bridge_test.go).
	if err := source.Replace(&cjkTool{desc: "第二版用途"}); err != nil {
		t.Fatalf("replace: %v", err)
	}
	res := runScript(t, wrapper, `return (await tools["查数据"]({q: 1})).value;`)
	if res.IsError() {
		t.Fatalf("description-only change must not reject old-wrapper calls: %s", res.Content)
	}
	if !strings.Contains(res.Content, "ok") {
		t.Fatalf("call must succeed: %s", res.Content)
	}
	if err := m.Refresh(); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	current2, _ := model.Get(m.Name())
	wrapper2 := current2.(*runCodeTool)
	if wrapper2 == wrapper {
		t.Fatalf("refresh must publish a new wrapper")
	}
	if !strings.Contains(wrapper2.gen.description, "// 第二版用途") {
		t.Fatalf("new generation must carry the new purpose: %q", wrapper2.gen.description)
	}
	if wrapper2.gen.version == wrapper.gen.version {
		t.Fatalf("refresh must publish a new version")
	}
	if wrapper.gen.description != oldDesc || wrapper.gen.version != oldVer {
		t.Fatalf("old wrapper must keep its catalog snapshot verbatim after a successful refresh")
	}
}

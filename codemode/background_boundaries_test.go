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
	"unicode/utf8"

	"github.com/dailz1/go-agent/tool"
)

func yieldApprovalRun(t *testing.T, f backgroundFixture, reply <-chan toolReply) checkedReply {
	t.Helper()
	f.clock.Advance(f.mode.bg.yield)
	return checkReply(t, receive(t, reply), "running", "")
}

func checkApprovalEnvelope(t *testing.T, got checkedReply, elapsed, wait, remaining int64) {
	t.Helper()
	if got.Elapsed != elapsed || got.ApprovalWait != wait || got.Remaining != remaining {
		t.Fatalf("elapsed/wait/remaining=%d/%d/%d, want %d/%d/%d",
			got.Elapsed, got.ApprovalWait, got.Remaining, elapsed, wait, remaining)
	}
}

func TestApprovalQueueWaitCredited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var first, second <-chan struct{}
		var prompts atomic.Int32
		source := approvalTestSource(t, &rwTool{approval: true})
		f := connectBackgroundTest(t, source, Config{WallClock: 200 * time.Millisecond, YieldAfter: 10 * time.Millisecond},
			WithApproval(func(tool.ToolInfo, json.RawMessage) bool {
				if prompts.Add(1) == 1 {
					<-first
				} else {
					<-second
				}
				return true
			}))
		var releaseFirst, releaseSecond func()
		first, releaseFirst = testGate(t)
		second, releaseSecond = testGate(t)
		reply := f.submit(t.Context(), `await Promise.all([tools.rw({n:1}),tools.rw({n:2})]);`+approvalPark)
		id := f.trace.until(t, "approval_countdown_created", "", 2)
		synctest.Wait()
		checkApprovalEnvelope(t, yieldApprovalRun(t, f, reply), 10, 10, 200)

		for _, ms := range []int64{50, 90} {
			f.clock.Advance(40 * time.Millisecond)
			checkApprovalEnvelope(t, f.lookup(t, id, 0, false, "running", ""), ms, ms, 200)
		}
		if prompts.Load() != 1 {
			t.Fatalf("want one callback while the second queues: %d", prompts.Load())
		}
		releaseFirst()
		synctest.Wait()
		f.clock.Advance(40 * time.Millisecond)
		checkApprovalEnvelope(t, f.lookup(t, id, 0, false, "running", ""), 130, 130, 200)
		releaseSecond()
		f.trace.until(t, "wall_rearmed", id, 1)
		f.clock.Advance(50 * time.Millisecond)
		checkApprovalEnvelope(t, f.lookup(t, id, 0, false, "running", ""), 180, 130, 150)
		for _, p := range []hostPoint{"wall_window_opened", "wall_window_closed", "wall_rearmed"} {
			if n, _ := f.trace.count(p, id); n != 1 {
				t.Fatalf("%s occurred %d times, want 1", p, n)
			}
		}
	})
}

func TestBackgroundApprovalCreditEnvelope(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gate <-chan struct{}
		source := approvalTestSource(t, &applyTagTool{})
		f := connectBackgroundTest(t, source, Config{WallClock: 200 * time.Millisecond, YieldAfter: 10 * time.Millisecond},
			WithApproval(func(tool.ToolInfo, json.RawMessage) bool { <-gate; return true }))
		var release func()
		gate, release = testGate(t)
		reply := f.submit(t.Context(), `await `+approvalCall+`;`+approvalPark)
		id := f.trace.until(t, "wall_window_opened", "", 1)
		synctest.Wait()
		checkApprovalEnvelope(t, yieldApprovalRun(t, f, reply), 10, 10, 200)

		f.clock.Advance(490 * time.Millisecond)
		checkApprovalEnvelope(t, f.lookup(t, id, 0, false, "running", ""), 500, 500, 200)
		release()
		f.trace.until(t, "wall_rearmed", id, 1)
		f.clock.Advance(199 * time.Millisecond)
		checkApprovalEnvelope(t, f.lookup(t, id, 0, false, "running", ""), 699, 500, 1)
		f.clock.Advance(time.Millisecond)
		f.trace.until(t, "terminal_published", id, 1)
		checkApprovalEnvelope(t, f.lookup(t, id, 0, false, "failed", "timeout"), 700, 500, 0)
	})
}

func TestBackgroundPublishedFreezesApprovalWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gate <-chan struct{}
		source := approvalTestSource(t, &applyTagTool{})
		f := connectBackgroundTest(t, source, Config{
			WallClock: 200 * time.Millisecond, YieldAfter: 10 * time.Millisecond, HostDrainTimeout: 20 * time.Millisecond,
		}, WithApproval(func(tool.ToolInfo, json.RawMessage) bool { <-gate; return true }))
		var release func()
		gate, release = testGate(t)
		reply := f.submit(t.Context(), `await `+approvalCall)
		id := f.trace.until(t, "wall_window_opened", "", 1)
		synctest.Wait()
		yieldApprovalRun(t, f, reply)
		f.clock.Advance(490 * time.Millisecond)
		f.lookup(t, id, 0, true, "control", "")
		f.trace.until(t, "drain_bound_timer_created", id, 1)
		f.clock.Advance(20 * time.Millisecond)
		f.trace.until(t, "terminal_published", id, 1)
		for _, elapsed := range []int64{520, 620, 720, 820} {
			got := f.lookup(t, id, 0, false, "failed", "cancelled")
			checkApprovalEnvelope(t, got, elapsed, 520, max(0, 720-elapsed))
			f.clock.Advance(100 * time.Millisecond)
		}
		release()
		f.trace.until(t, "wall_window_closed", id, 1)
	})
}

func TestCrossExecutionSlotQueueFreeze(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gate <-chan struct{}
		var prompts atomic.Int32
		f := connectBackgroundTest(t, approvalTestSource(t, &applyTagTool{}), Config{
			WallClock: 80 * time.Millisecond, YieldAfter: 10 * time.Millisecond, ApprovalWaitTimeout: 100 * time.Millisecond,
		}, WithApproval(func(tool.ToolInfo, json.RawMessage) bool { prompts.Add(1); <-gate; return true }))
		var release func()
		gate, release = testGate(t)
		a := f.submit(t.Context(), `try { await `+approvalCall+`; } catch(e) {} `+approvalPark)
		aID := f.trace.until(t, "approval_countdown_created", "", 1)
		synctest.Wait()
		yieldApprovalRun(t, f, a)
		f.clock.Advance(20 * time.Millisecond)
		b := f.submit(t.Context(), `try { await `+approvalCall+`; } catch(e) { return e; }`)
		bID := f.trace.until(t, "approval_countdown_created", "", 2)
		synctest.Wait()
		checkApprovalEnvelope(t, yieldApprovalRun(t, f, b), 10, 10, 80)

		f.clock.Advance(60 * time.Millisecond)
		f.trace.until(t, "wall_rearmed", aID, 1)
		checkApprovalEnvelope(t, f.lookup(t, bID, 0, false, "running", ""), 70, 70, 80)
		f.clock.Advance(30 * time.Millisecond)
		f.trace.until(t, "wall_rearmed", bID, 1)
		bExec := approvalLiveExecution(t, f.mode, bID)
		synctest.Wait()
		checkApprovalCounts(t, bExec, 0, 0, 1)
		checkApprovalEnvelope(t, f.lookup(t, aID, 0, false, "running", ""), 130, 100, 50)
		checkApprovalEnvelope(t, f.lookup(t, bID, 0, false, "running", ""), 100, 100, 80)
		release()
		f.trace.until(t, "terminal_published", bID, 1)
		got := f.lookup(t, bID, 0, false, "completed", "")
		checkApprovalEnvelope(t, got, 100, 100, 80)
		var denied Failure
		if json.Unmarshal(got.Result, &denied) != nil || denied.Kind != FailureDenied ||
			!strings.Contains(denied.Message, "auto-denied") || prompts.Load() != 1 {
			t.Fatalf("queued run result=%s, total prompts=%d", got.Result, prompts.Load())
		}
	})
}

func TestConcurrentExecutionCreditIsolation(t *testing.T) {
	var gate <-chan struct{}
	f := connectBackgroundTest(t, approvalTestSource(t, &applyTagTool{}), Config{
		MaxLiveRuns: 2, WallClock: 200 * time.Millisecond, YieldAfter: 10 * time.Millisecond,
	}, WithApproval(func(tool.ToolInfo, json.RawMessage) bool { <-gate; return true }))
	var release func()
	gate, release = testGate(t)
	a := f.submit(t.Context(), `await `+approvalCall+`;`+approvalPark)
	aID := f.trace.until(t, "wall_window_opened", "", 1)
	checkApprovalEnvelope(t, yieldApprovalRun(t, f, a), 10, 10, 200)

	f.clock.Advance(500 * time.Millisecond)
	b := f.submit(t.Context(), `for (;;) {}`)
	bID := f.trace.until(t, "observation_registered", "", 2)
	checkApprovalEnvelope(t, yieldApprovalRun(t, f, b), 10, 0, 190)
	f.clock.Advance(190 * time.Millisecond)
	f.trace.until(t, "terminal_published", bID, 1)
	checkApprovalEnvelope(t, f.lookup(t, bID, 0, false, "failed", "timeout"), 200, 0, 0)
	checkApprovalEnvelope(t, f.lookup(t, aID, 0, false, "running", ""), 710, 710, 200)
	release()
}

func TestBackgroundTimeoutAfterAutoDenialWhileOwnerLingers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var holdOwner, holdCallback <-chan struct{}
		reserved := make(chan CallReply, 1)
		ex := backgroundExecutor{NewGojaExecutor(), func(_ context.Context, req RunRequest) (RunOutcome, error) {
			if _, failure := req.Host.Submit("applyTag", json.RawMessage(`{}`)); failure != nil {
				return RunOutcome{}, failure
			}
			if reply, ok := req.Host.Reserve(); ok {
				req.Host.FinishDelivery(reply.CallID)
				reserved <- reply
			}
			<-holdOwner
			return RunOutcome{}, nil
		}}
		f := connectBackgroundTest(t, approvalTestSource(t, &applyTagTool{}), Config{
			WallClock: 80 * time.Millisecond, YieldAfter: 10 * time.Millisecond, ApprovalWaitTimeout: 100 * time.Millisecond,
			VMExitTimeout: 20 * time.Millisecond, HostDrainTimeout: 20 * time.Millisecond,
		}, WithExecutor(ex), WithApproval(func(tool.ToolInfo, json.RawMessage) bool { <-holdCallback; return true }))
		var releaseOwner, releaseCallback func()
		holdOwner, releaseOwner = testGate(t)
		holdCallback, releaseCallback = testGate(t)
		initial := f.submit(t.Context(), "custom executor")
		id := f.trace.until(t, "approval_countdown_created", "", 1)
		e := approvalLiveExecution(t, f.mode, id)
		synctest.Wait()
		yieldApprovalRun(t, f, initial)
		f.clock.Advance(90 * time.Millisecond)
		if got := receive(t, reserved); got.Failure == nil || got.Failure.Kind != FailureDenied {
			t.Fatalf("want auto-denial before wall timeout: %+v", got)
		}
		checkApprovalCounts(t, e, 0, 0, 1)
		f.clock.Advance(79 * time.Millisecond)
		checkApprovalEnvelope(t, f.lookup(t, id, 0, false, "running", ""), 179, 100, 1)
		f.clock.Advance(time.Millisecond)
		f.trace.until(t, "drain_bound_timer_created", id, 1)
		synctest.Wait()
		f.clock.Advance(20 * time.Millisecond)
		f.trace.until(t, "terminal_published", id, 1)
		f.trace.until(t, "wall_driver_exited", id, 1)
		f.trace.until(t, "countdown_driver_exited", id, 1)
		got := f.lookup(t, id, 0, false, "failed", "timeout")
		checkApprovalEnvelope(t, got, 200, 100, 0)
		if got.Cleanup == nil || got.Cleanup.Complete || got.Cleanup.VMExited || got.Cleanup.Host != 1 {
			t.Fatalf("timeout must retain unjoined VM and callback: %+v", got.Cleanup)
		}
		if n, _ := f.trace.count("before_supervisor_exit", id); n != 0 {
			t.Fatal("supervisor exited before its owner")
		}
		releaseOwner()
		releaseCallback()
		f.trace.until(t, "before_supervisor_exit", id, 1)
		f.trace.until(t, "live_done", id, 1)
		checkApprovalCounts(t, e, 0, 0, 0)
	})
}

func TestBackgroundOwnershipAndWallClock(t *testing.T) {
	for _, tc := range []struct {
		name       string
		yield      bool
		wait       bool
		cancelLife bool
		want       string
	}{
		{"caller before transfer", false, false, false, "cancelled"},
		{"lifetime after transfer", true, false, true, "cancelled"},
		{"wall while unobserved", true, false, false, "timeout"},
		{"multiple waits do not renew wall", true, true, false, "timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type identity struct{}
			life, cancelLife := context.WithCancel(t.Context())
			defer cancelLife()
			ctx, cancel := context.WithCancel(context.WithValue(t.Context(), identity{}, "original"))
			defer cancel()
			var execCtx = make(chan context.Context, 1)
			ex := backgroundExecutor{NewGojaExecutor(), func(ctx context.Context, _ RunRequest) (RunOutcome, error) {
				execCtx <- ctx
				<-ctx.Done()
				return RunOutcome{}, nil
			}}
			cfg := Config{WallClock: 35 * time.Second}
			f := connectBackgroundTest(t, nil, cfg, WithExecutor(ex), WithBackground(life))
			initial := f.submit(ctx, "fake")
			runCtx := receive(t, execCtx)
			id := f.trace.until(t, "observation_timer_created", "", 1)
			if !tc.yield {
				cancel()
				checkReply(t, receive(t, initial), "failed", tc.want)
				return
			}
			f.clock.Advance(DefaultYieldAfter)
			checkReply(t, receive(t, initial), "running", "")
			cancel()
			if runCtx.Err() != nil || runCtx.Value(identity{}) != "original" {
				t.Fatalf("wrong execution context after transfer: %v", runCtx.Err())
			}
			if tc.wait {
				for i := 2; i <= 3; i++ {
					wait := executeAsync(t.Context(), f.wait, backgroundWaitArgs(id, 10000, false))
					f.trace.until(t, "observation_timer_created", id, i)
					f.clock.Advance(DefaultYieldAfter)
					v := checkReply(t, receive(t, wait), "running", "")
					if want := cfg.WallClock.Milliseconds() - int64(i)*DefaultYieldAfter.Milliseconds(); v.Remaining != want {
						t.Fatalf("wall remaining = %d, want %d", v.Remaining, want)
					}
				}
			}
			if tc.cancelLife {
				cancelLife()
			} else {
				f.clock.Advance(time.Unix(0, 0).Add(cfg.WallClock).Sub(f.clock.Now()))
			}
			f.trace.until(t, "terminal_published", id, 1)
			f.lookup(t, id, 0, false, "failed", tc.want)
			if tc.cancelLife {
				checkReply(t, receive(t, f.submit(t.Context(), "rejected")), "unavailable", "cancelled")
			}
		})
	}
}

func TestBackgroundUncollectedCapacityAndTTL(t *testing.T) {
	var gates [2]<-chan struct{}
	var seq atomic.Int32
	ex := backgroundExecutor{NewGojaExecutor(), func(_ context.Context, _ RunRequest) (RunOutcome, error) {
		i := seq.Add(1)
		if i <= 2 {
			<-gates[i-1]
		}
		return RunOutcome{Value: json.RawMessage(`1`)}, nil
	}}
	f := connectBackgroundTest(t, nil, Config{MaxLiveRuns: 1, MaxRunRecords: 2, ResultRetention: 40 * time.Second}, WithExecutor(ex))
	var releases [2]func()
	for i := range gates {
		gates[i], releases[i] = testGate(t)
	}
	var ids [2]string
	for i := range gates {
		initial := f.submit(t.Context(), "fake")
		ids[i] = f.trace.until(t, "observation_timer_created", "", i+1)
		f.clock.Advance(DefaultYieldAfter)
		checkReply(t, receive(t, initial), "running", "")
		releases[i]()
		f.trace.until(t, "terminal_published", ids[i], 1)
		f.trace.until(t, "after_live_release", ids[i], 1)
	}
	if v := checkReply(t, receive(t, f.submit(t.Context(), "blocked")), "unavailable", "result_capacity"); v.Retry == nil || *v.Retry != 30000 || seq.Load() != 2 {
		t.Fatalf("wrong capacity/retry: %+v, runs %d", v, seq.Load())
	}
	f.clock.Advance(30 * time.Second)
	f.lookup(t, ids[0], 0, false, "unavailable", "run_unavailable")
	if v := f.lookup(t, ids[1], 0, true, "control", ""); v.Effect != "already_terminal" || v.Cause != nil {
		t.Fatalf("successful terminal control changed cause: %+v", v)
	}
	checkReply(t, receive(t, f.submit(t.Context(), "admitted")), "completed", "")
}

func TestBackgroundEncodedOutputBudgetAndCancelledCursor(t *testing.T) {
	var printMore, finish <-chan struct{}
	printed := make(chan struct{}, 2)
	text := strings.Repeat("<é\n", 4000)
	ex := backgroundExecutor{NewGojaExecutor(), func(_ context.Context, req RunRequest) (RunOutcome, error) {
		req.Control.PrintString("start")
		printed <- struct{}{}
		<-printMore
		req.Control.PrintString(text)
		printed <- struct{}{}
		<-finish
		return RunOutcome{Value: json.RawMessage(`"` + strings.Repeat("<", 1000) + `"`)}, nil
	}}
	f := connectBackgroundTest(t, nil, Config{OutputBytes: 4096, StdoutBytes: 2350}, WithExecutor(ex))
	var more, exit func()
	printMore, more = testGate(t)
	finish, exit = testGate(t)
	initial := f.submit(t.Context(), "fake")
	receive(t, printed)
	id := f.trace.until(t, "observation_timer_created", "", 1)
	f.clock.Advance(DefaultYieldAfter)
	first := checkReply(t, receive(t, initial), "running", "")
	more()
	receive(t, printed)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	unpause := f.trace.pause(t, "before_observation_commit")
	wait := executeAsync(ctx, f.wait, backgroundWaitArgs(id, 0, false))
	f.trace.until(t, "before_observation_commit", id, 2)
	cancel()
	unpause()
	checkReply(t, receive(t, wait), "unavailable", "observation_cancelled")
	reply := receive(t, executeAsync(t.Context(), f.wait, backgroundWaitArgs(id, 0, false)))
	v := checkReply(t, reply, "running", "")
	if first.To != 5 || v.From != first.To || v.To <= v.From || !utf8.ValidString(v.Stdout) || !strings.HasPrefix(text, v.Stdout) || !v.More || !v.Truncated || len(reply.result.Content) > 4096 {
		t.Fatalf("wrong bounded delta: from=%d to=%d more=%v truncated=%v encoded=%d", v.From, v.To, v.More, v.Truncated, len(reply.result.Content))
	}
	exit()
	f.trace.until(t, "terminal_published", id, 1)
	v2 := f.lookup(t, id, 0, false, "completed", "")
	if !v2.ResultOmitted || !v2.Truncated || v2.From != v.To || !strings.HasPrefix(text[len(v.Stdout):], v2.Stdout) {
		t.Fatalf("wrong terminal retention: %+v", v2)
	}
}

func TestBackgroundSharedDescriptionBudget(t *testing.T) {
	ctx := t.Context()
	src := tool.NewRegistry()
	model := tool.NewRegistry()
	h := &backgroundHost{info: tool.ToolInfo{Name: "long", Description: strings.Repeat("权限", 30), Parameters: tool.NewParameterSchema()}}
	if err := src.Register(h); err != nil {
		t.Fatal(err)
	}
	opts := []Option{WithBackground(ctx), WithToolName(strings.Repeat("a", 64)), WithWaitToolName(strings.Repeat("b", 64))}
	cfg := Config{YieldAfter: time.Duration(1<<63 - 1).Truncate(time.Millisecond), DescriptionBudget: 20000}
	f, err := Connect(ctx, src, model, cfg, opts...)
	if err != nil {
		t.Fatal(err)
	}
	wait, _ := model.Get(f.bg.wait.name)
	total := utf8.RuneCountInString(f.ToolInfo().Description) + utf8.RuneCountInString(wait.Info().Description)
	head := total - utf8.RuneCountInString(f.owned.gen.docs.Declarations)
	if raw, err := json.Marshal(wait.Info().Parameters); err != nil || len(raw) > 2048 || wait.Info().RequiresApproval {
		t.Fatalf("invalid wait surface: %s (%v)", raw, err)
	}
	f.Close()
	for _, budget := range []int{total, total - 1, head, head - 1} {
		if err := src.Replace(h); err != nil {
			t.Fatal(err)
		}
		cfg.DescriptionBudget = budget
		mode, err := Connect(ctx, src, model, cfg, opts...)
		if budget < head {
			if err == nil || len(model.List()) != 0 {
				t.Fatalf("over-budget Connect registered wrappers: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		want := "0 listed, 1 omitted"
		if budget == total {
			want = "1 listed, 0 omitted"
		}
		if !strings.Contains(mode.ToolInfo().Description, want) {
			t.Fatalf("budget %d missing %q", budget, want)
		}
		t.Cleanup(mode.Close)
		oldWait, _ := model.Get(mode.bg.wait.name)
		if err := mode.Refresh(); err != nil {
			t.Fatal(err)
		}
		oldRun, _ := model.Get(mode.Name())
		oldGen := mode.CatalogVersion()
		more := *h
		more.info.Description += "字"
		if err := src.Replace(&more); err != nil {
			t.Fatal(err)
		}
		if err := mode.Refresh(); err != nil {
			t.Fatalf("refresh must omit the grown declaration: %v", err)
		}
		gotRun, _ := model.Get(mode.Name())
		gotWait, _ := model.Get(mode.bg.wait.name)
		if gotRun == oldRun || gotWait != oldWait || mode.CatalogVersion() == oldGen ||
			!strings.Contains(mode.ToolInfo().Description, "0 listed, 1 omitted") {
			t.Fatal("refresh must replace only the run wrapper and omit the declaration")
		}
		mode.Close()
	}
	foreground := tool.NewRegistry()
	m, err := Connect(ctx, src, foreground, Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if infos := foreground.List(); len(infos) != 1 || infos[0].Name != DefaultToolName {
		t.Fatalf("foreground tool surface grew: %+v", infos)
	}
}

func TestBackgroundLateOwnerFaultIsDiagnosticOnce(t *testing.T) {
	for _, buffered := range []bool{true, false} {
		for _, panics := range []bool{false, true} {
			t.Run(fmt.Sprintf("buffered=%t/panic=%t", buffered, panics), func(t *testing.T) {
				var gate <-chan struct{}
				var diagnostics []CallEvent
				ex := backgroundExecutor{NewGojaExecutor(), func(_ context.Context, _ RunRequest) (RunOutcome, error) {
					<-gate
					if panics {
						panic("late owner panic")
					}
					return RunOutcome{}, fmt.Errorf("late owner error")
				}}
				f := connectBackgroundTest(t, nil, Config{}, WithExecutor(ex), WithCallObserver(func(ev CallEvent) {
					if ev.State == CallLateFinished && ev.Note == "executor infrastructure fault (after cause; diagnostics only)" {
						diagnostics = append(diagnostics, ev)
					}
				}))
				var finish func()
				gate, finish = testGate(t)
				initial := f.submit(t.Context(), "fake")
				id := f.trace.until(t, "observation_timer_created", "", 1)
				f.clock.Advance(DefaultYieldAfter)
				checkReply(t, receive(t, initial), "running", "")
				if v := f.lookup(t, id, 0, true, "control", ""); v.Effect != "requested" {
					t.Fatal(v)
				}
				f.trace.until(t, "drain_bound_timer_created", id, 1)
				publish := f.trace.pause(t, "before_terminal_publish")
				f.clock.Advance(DefaultHostDrainTimeout)
				f.trace.until(t, "before_terminal_publish", id, 1)
				if buffered {
					// The supervisor has already taken the terminal branch;
					// owner_joined proves the error is now in ownerDone.
					finish()
					f.trace.until(t, "owner_joined", id, 1)
				}
				publish()
				f.trace.until(t, "terminal_published", id, 1)
				if !buffered {
					v := f.lookup(t, id, 0, false, "failed", "cancelled")
					if v.Cleanup.VMExited {
						t.Fatal("terminal publication waited for the blocked backend")
					}
					finish()
				}
				f.trace.until(t, "before_supervisor_exit", id, 1)
				if buffered {
					f.lookup(t, id, 0, false, "failed", "cancelled")
				}
				f.mode.Close()
				if len(diagnostics) != 1 || diagnostics[0].ExecID != id {
					t.Fatalf("wanted exactly one late-owner diagnostic for %s, got %+v", id, diagnostics)
				}
				if n, _ := f.trace.count("terminal_published", id); n != 1 {
					t.Fatalf("terminal published %d times", n)
				}
			})
		}
	}
}

func TestBackgroundFailureKindsAndLateFault(t *testing.T) {
	for _, kind := range []FailureKind{FailureTimeout, FailureCancelled, FailureUnawaited, FailureScript, FailureEncoding} {
		t.Run(string(kind), func(t *testing.T) {
			var settle <-chan struct{}
			var lateCalls atomic.Int32
			ex := backgroundExecutor{NewGojaExecutor(), func(ctx context.Context, req RunRequest) (RunOutcome, error) {
				switch kind {
				case FailureTimeout, FailureCancelled:
					<-ctx.Done()
					req.Control.ExecutorFailed(fmt.Errorf("late after %s", kind))
					return RunOutcome{}, nil
				case FailureUnawaited:
					<-settle
					req.Host.Submit("work", json.RawMessage(`{}`))
					req.Control.ScriptSettled()
					req.Control.ExecutorFailed(fmt.Errorf("late after %s", kind))
					return RunOutcome{}, nil
				default:
					<-settle
					return RunOutcome{Failure: &Failure{Kind: kind, Message: "guest failure"}}, nil
				}
			}}
			src := tool.NewRegistry()
			registerBackgroundHost(t, src, "work", func(context.Context, json.RawMessage) (*tool.ToolResult, error) {
				return tool.NewTextResult("work"), nil
			})
			f := connectBackgroundTest(t, src, Config{WallClock: 20 * time.Second}, WithExecutor(ex), WithCallObserver(func(ev CallEvent) {
				if ev.State == CallLateFinished && strings.Contains(ev.Note, "diagnostics only") {
					lateCalls.Add(1)
				}
			}))
			var release func()
			settle, release = testGate(t)
			initial := f.submit(t.Context(), "fake")
			id := f.trace.until(t, "observation_timer_created", "", 1)
			f.clock.Advance(DefaultYieldAfter)
			checkReply(t, receive(t, initial), "running", "")
			switch kind {
			case FailureTimeout:
				f.clock.Advance(DefaultYieldAfter)
			case FailureCancelled:
				f.lookup(t, id, 0, true, "control", "")
			default:
				release()
			}
			f.trace.until(t, "terminal_published", id, 1)
			f.lookup(t, id, 0, false, "failed", string(kind))
			f.mode.Close()
			if (kind == FailureTimeout || kind == FailureCancelled || kind == FailureUnawaited) && lateCalls.Load() == 0 {
				t.Fatal("late hard fault was not diagnostic")
			}
		})
	}
}

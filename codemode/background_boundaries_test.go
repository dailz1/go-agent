package codemode

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dailz1/go-agent/tool"
)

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
	cfg := Config{YieldAfter: time.Duration(1<<63 - 1).Truncate(time.Millisecond)}
	f, err := Connect(ctx, src, model, cfg, opts...)
	if err != nil {
		t.Fatal(err)
	}
	wait, _ := model.Get(f.bg.wait.name)
	total := utf8.RuneCountInString(f.ToolInfo().Description) + utf8.RuneCountInString(wait.Info().Description)
	if raw, err := json.Marshal(wait.Info().Parameters); err != nil || len(raw) > 2048 || wait.Info().RequiresApproval {
		t.Fatalf("invalid wait surface: %s (%v)", raw, err)
	}
	f.Close()
	for _, offset := range []int{0, -1} {
		if err := src.Replace(h); err != nil {
			t.Fatal(err)
		}
		cfg.DescriptionBudget = total + offset
		mode, err := Connect(ctx, src, model, cfg, opts...)
		if offset == -1 {
			if err == nil || len(model.List()) != 0 {
				t.Fatalf("over-budget Connect registered wrappers: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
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
		if err := mode.Refresh(); err == nil {
			t.Fatal("Refresh exceeded combined budget by one rune")
		}
		gotRun, _ := model.Get(mode.Name())
		gotWait, _ := model.Get(mode.bg.wait.name)
		if gotRun != oldRun || gotWait != oldWait || mode.CatalogVersion() != oldGen {
			t.Fatal("failed Refresh changed a wrapper or generation")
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

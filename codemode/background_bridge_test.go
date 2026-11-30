package codemode

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dailz1/go-agent/tool"
)

func TestBackgroundReservationSurvivesYield(t *testing.T) {
	var finish <-chan struct{}
	reserved := make(chan CallReply, 1)
	src := tool.NewRegistry()
	registerBackgroundHost(t, src, "work", func(context.Context, json.RawMessage) (*tool.ToolResult, error) {
		return tool.NewTextResult("private host response"), nil
	})
	ex := backgroundExecutor{NewGojaExecutor(), func(_ context.Context, req RunRequest) (RunOutcome, error) {
		req.Host.Submit("work", json.RawMessage(`{}`))
		reply, _ := req.Host.Reserve()
		reserved <- reply
		<-finish
		req.Host.FinishDelivery(reply.CallID)
		req.Control.ScriptSettled()
		return RunOutcome{Value: json.RawMessage(`3`)}, nil
	}}
	f := connectBackgroundTest(t, src, Config{}, WithExecutor(ex))
	var release func()
	finish, release = testGate(t)
	initial := f.submit(t.Context(), "fake")
	if v := receive(t, reserved); v.CallID != 1 {
		t.Fatalf("expected an actual reserved completion: %+v", v)
	}
	id := f.trace.until(t, "observation_timer_created", "", 1)
	f.clock.Advance(DefaultYieldAfter)
	v := checkReply(t, receive(t, initial), "running", "")
	if snap := f.mode.Snapshot(); v.Stdout != "" || snap.DeliveriesInFlight != 1 || snap.BackgroundRuns != 1 {
		t.Fatalf("yield consumed reservation or host output: %+v, %+v", v, snap)
	}
	release()
	f.trace.until(t, "terminal_published", id, 1)
	f.trace.until(t, "after_live_release", id, 1)
	v = f.lookup(t, id, 0, false, "completed", "")
	if string(v.Result) != "3" || v.Cleanup.Deliveries != 0 || !v.Cleanup.Complete {
		t.Fatalf("reservation did not finish exactly once: %+v", v)
	}
}

func TestBackgroundImagesUseTerminalBudgetAndRejectForgedRefs(t *testing.T) {
	src := tool.NewRegistry()
	registerBackgroundHost(t, src, "photo", func(context.Context, json.RawMessage) (*tool.ToolResult, error) {
		return &tool.ToolResult{Images: []tool.Image{{MIMEType: "image/png", Data: make([]byte, 1200)}}}, nil
	})
	f := connectBackgroundTest(t, src, Config{OutputBytes: 4096, MaxLiveRuns: 1})
	reply := receive(t, f.submit(t.Context(), `const r = await tools.photo({}); return output(7, r.images[0], r.images[0]);`))
	v := checkReply(t, reply, "completed", "")
	if string(v.Result) != "7" || v.ImagesOmitted != 1 || len(reply.result.Images) != 1 ||
		len(reply.result.Content)+imageCost(reply.result.Images[0]) > 4096 {
		t.Fatalf("incorrect image selection or budget: %+v", v)
	}
	f.trace.until(t, "after_live_release", v.RunID, 1)
	reply = receive(t, f.submit(t.Context(), `return output(7, {ref: "invented"});`))
	checkReply(t, reply, "failed", "result_encoding")
	if len(reply.result.Images) != 0 {
		t.Fatal("forged reference delivered an image")
	}
}

func TestBackgroundApprovalAfterRefreshUsesLiveApprovedHandle(t *testing.T) {
	for _, policy := range []string{"missing", "deny", "replace"} {
		t.Run(policy, func(t *testing.T) {
			src := tool.NewRegistry()
			var gate <-chan struct{}
			waiting := make(chan struct{})
			registerBackgroundHost(t, src, "gate", func(ctx context.Context, _ json.RawMessage) (*tool.ToolResult, error) {
				close(waiting)
				select {
				case <-gate:
				case <-ctx.Done():
				}
				return tool.NewTextResult("go"), nil
			})
			var oldCalls, newCalls, approvals atomic.Int32
			info := tool.ToolInfo{Name: "sensitive", Parameters: tool.NewParameterSchema()}
			old := &backgroundHost{info: info, exec: func(context.Context, json.RawMessage) (*tool.ToolResult, error) {
				oldCalls.Add(1)
				return tool.NewTextResult("approved-old"), nil
			}}
			if err := src.Register(old); err != nil {
				t.Fatal(err)
			}
			replacement := &backgroundHost{info: info, exec: func(context.Context, json.RawMessage) (*tool.ToolResult, error) {
				newCalls.Add(1)
				return tool.NewTextResult("new"), nil
			}}
			approvalEntered := make(chan struct{})
			var approvalGate <-chan struct{}
			var opts []Option
			if policy != "missing" {
				opts = append(opts, WithApproval(func(info tool.ToolInfo, _ json.RawMessage) bool {
					approvals.Add(1)
					close(approvalEntered)
					<-approvalGate
					return info.RequiresApproval && policy == "replace"
				}))
			}
			f := connectBackgroundTest(t, src, Config{}, opts...)
			var release, approve func()
			gate, release = testGate(t)
			approvalGate, approve = testGate(t)
			initial := f.submit(t.Context(), `await tools.gate({}); try { return (await tools.sensitive({})).value; } catch (e) { return e.kind; }`)
			receive(t, waiting)
			id := f.trace.until(t, "observation_timer_created", "", 1)
			f.clock.Advance(DefaultYieldAfter)
			first := checkReply(t, receive(t, initial), "running", "")
			sensitive := *old
			sensitive.info.RequiresApproval = true
			if err := src.Replace(&sensitive); err != nil {
				t.Fatal(err)
			}
			if err := f.mode.Refresh(); err != nil {
				t.Fatal(err)
			}
			currentWait, _ := f.mode.exposed.Get(DefaultWaitToolName)
			if currentWait != f.wait || !f.mode.ToolInfo().RequiresApproval {
				t.Fatal("Refresh changed stable wait or removed outer approval")
			}
			release()
			if policy != "missing" {
				receive(t, approvalEntered)
				if err := src.Replace(replacement); err != nil {
					t.Fatal(err)
				}
				approve()
			}
			f.trace.until(t, "terminal_published", id, 1)
			v := f.lookup(t, id, 0, false, "completed", "")
			wantResult, wantCalls, wantApprovals := `"denied"`, int32(0), int32(1)
			switch policy {
			case "missing":
				wantApprovals = 0
			case "replace":
				wantResult, wantCalls = `"approved-old"`, 1
			}
			if v.Generation != first.Generation || v.Generation == f.mode.CatalogVersion() ||
				string(v.Result) != wantResult || oldCalls.Load() != wantCalls || newCalls.Load() != 0 || approvals.Load() != wantApprovals {
				t.Fatalf("wrong resumed policy: %+v old=%d new=%d approvals=%d", v, oldCalls.Load(), newCalls.Load(), approvals.Load())
			}
		})
	}
}

func TestBackgroundWaitWrapperOwnershipAndRecursion(t *testing.T) {
	f := connectBackgroundTest(t, nil, Config{}, WithToolName("submit"), WithWaitToolName("observe"))
	raw := backgroundWaitArgs("cm-"+strings.Repeat("a", 32)+"-"+strings.Repeat("b", 32), 0, true)
	ctx := context.WithValue(t.Context(), nestedExecKey{}, struct{}{})
	res, err := f.wait.Execute(ctx, raw)
	if err != nil || res == nil || !res.IsError() || !strings.Contains(res.Content, "recursive") {
		t.Fatalf("nested wait not rejected: %+v, %v", res, err)
	}
	src := tool.NewRegistry()
	if err := src.Register(f.wait); err != nil {
		t.Fatal(err)
	}
	other := connectBackgroundTest(t, src, Config{})
	if strings.Contains(other.mode.ToolInfo().Description, `tools["observe"]`) {
		t.Fatal("nested wait wrapper was advertised")
	}
	for _, name := range []string{"submit", "observe"} {
		replacement := &backgroundHost{info: tool.ToolInfo{Name: name, Parameters: tool.NewParameterSchema()}}
		if err := f.mode.exposed.Replace(replacement); err != nil {
			t.Fatal(err)
		}
	}
	f.mode.Close()
	if len(f.mode.exposed.List()) != 2 {
		t.Fatal("Close unregistered someone else's submit or wait wrapper")
	}
}

func TestBackgroundObserverDropAndPanicDoNotOwnLedger(t *testing.T) {
	enter := make(chan struct{})
	var observerGate <-chan struct{}
	f := connectBackgroundTest(t, nil, Config{}, WithCallObserver(func(ev CallEvent) {
		close(enter)
		<-observerGate
		panic("observer failure")
	}))
	var release func()
	observerGate, release = testGate(t)
	v := checkReply(t, receive(t, f.submit(t.Context(), "return 1")), "completed", "")
	receive(t, enter)
	for i := 0; i < cap(f.mode.obsQueue)+1; i++ {
		f.mode.emit(CallEvent{State: CallLateFinished, ExecID: v.RunID})
	}
	if n := f.mode.Snapshot().DroppedEvents; n == 0 {
		t.Fatal("overflow did not report a drop")
	}
	release()
	f.trace.until(t, "record_released", v.RunID, 1)
	f.lookup(t, v.RunID, 0, false, "unavailable", "run_unavailable")
	f.mode.Close()
}

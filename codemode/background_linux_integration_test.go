//go:build linux && integration

package codemode

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dailz1/go-agent/codemode/internal/wire"
	"github.com/dailz1/go-agent/tool"
)

type backgroundGuest struct {
	pid  int
	leaf string
}

func backgroundSubprocess(t *testing.T, src *tool.Registry, cfg Config, binary string, hooks *subprocessTestHooks) (backgroundFixture, *spyExecutor) {
	t.Helper()
	ex, err := NewSubprocessExecutor(SubprocessConfig{BinaryPath: binary, CgroupRoot: cgroupRoot(t)})
	if err != nil {
		t.Fatal(err)
	}
	ex.hooks = hooks
	spy := &spyExecutor{inner: ex}
	return connectBackgroundTest(t, src, cfg, WithExecutor(spy)), spy
}

func TestSubprocessBackgroundContinuation(t *testing.T) {
	src := tool.NewRegistry()
	started := make(chan struct{})
	var unblock <-chan struct{}
	registerBackgroundHost(t, src, "hold", func(ctx context.Context, _ json.RawMessage) (*tool.ToolResult, error) {
		close(started)
		select {
		case <-unblock:
		case <-ctx.Done():
		}
		return tool.NewTextResult("bridge-private"), nil
	})
	registerBackgroundHost(t, src, "listLater", func(context.Context, json.RawMessage) (*tool.ToolResult, error) {
		return tool.NewTextResult("second-bridge-private"), nil
	})
	guest := make(chan backgroundGuest, 1)
	frames := make(chan wire.Kind, 32)
	f, spy := backgroundSubprocess(t, src, Config{}, childBin, &subprocessTestHooks{
		OnSpawn:        func(pid int, leaf string) { guest <- backgroundGuest{pid, leaf} },
		BeforeDispatch: func(f wire.Frame) { frames <- f.Kind },
	})
	var release func()
	unblock, release = testGate(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	initial := f.submit(ctx, `console.log("before"); await tools.hold({}); console.log("after"); await tools.listLater({}); return 42;`)
	g := receive(t, guest)
	receive(t, started)
	id := f.trace.until(t, "observation_timer_created", "", 1)
	f.clock.Advance(DefaultYieldAfter)
	v := checkReply(t, receive(t, initial), "running", "")
	if v.Stdout != "before\n" || syscall.Kill(g.pid, 0) != nil {
		t.Fatalf("guest did not remain live after yield: %+v, pid %d", v, g.pid)
	}
	cancel()
	release()
	f.trace.until(t, "terminal_published", id, 1)
	f.trace.until(t, "after_live_release", id, 1)
	v = f.lookup(t, id, 0, false, "completed", "")
	if v.Stdout != "after\n" || string(v.Result) != "42" {
		t.Fatalf("unexpected terminal continuation: %+v", v)
	}
	for _, call := range []uint64{1, 2} {
		if n := spy.host.finishCount(call); n != 1 {
			t.Fatalf("delivery %d settled %d times", call, n)
		}
	}
	seen := map[wire.Kind]bool{}
	for len(frames) > 0 {
		seen[<-frames] = true
	}
	for _, kind := range []wire.Kind{wire.KindPrint, wire.KindSubmit, wire.KindReserve, wire.KindFinish, wire.KindDone} {
		if !seen[kind] {
			t.Errorf("real pipe did not carry %s", kind)
		}
	}
	leafGone(t, g.leaf)
}

func TestSubprocessBackgroundTerminateReleasesAfterCgroupExit(t *testing.T) {
	guest := make(chan backgroundGuest, 1)
	started := make(chan struct{})
	src := tool.NewRegistry()
	registerBackgroundHost(t, src, "hold", func(ctx context.Context, _ json.RawMessage) (*tool.ToolResult, error) {
		close(started)
		<-ctx.Done()
		return tool.NewTextResult("cancelled"), nil
	})
	f, _ := backgroundSubprocess(t, src, Config{MaxLiveRuns: 1}, childBin, &subprocessTestHooks{
		OnSpawn: func(pid int, leaf string) { guest <- backgroundGuest{pid, leaf} },
	})
	initial := f.submit(t.Context(), `await tools.hold({}); return 0;`)
	g := receive(t, guest)
	receive(t, started)
	id := f.trace.until(t, "observation_timer_created", "", 1)
	f.clock.Advance(DefaultYieldAfter)
	checkReply(t, receive(t, initial), "running", "")
	hold := f.trace.pause(t, "before_live_release")
	if v := f.lookup(t, id, 0, true, "control", ""); v.Effect != "requested" {
		t.Fatal(v)
	}
	f.trace.until(t, "before_live_release", id, 1)
	leafGone(t, g.leaf)
	checkReply(t, receive(t, f.submit(t.Context(), "return 1")), "unavailable", "busy")
	hold()
	f.trace.until(t, "after_live_release", id, 1)
	f.trace.until(t, "terminal_published", id, 1)
	if v := f.lookup(t, id, 0, false, "failed", "cancelled"); !v.Cleanup.Complete {
		t.Fatalf("cleanup not complete after live-slot release: %+v", v)
	}
}

func TestSubprocessBackgroundUnattendedFaults(t *testing.T) {
	for _, kind := range []string{"oom", "bad_frame", "death_before_finish", "death_during_reply_ack"} {
		t.Run(kind, func(t *testing.T) {
			src := tool.NewRegistry()
			guest := make(chan backgroundGuest, 1)
			oomRead := make(chan string, 1)
			hooks := &subprocessTestHooks{OnSpawn: func(pid int, leaf string) { guest <- backgroundGuest{pid, leaf} }}
			binary := childBin
			code := `await tools.hold({}); return 12;`
			var trigger func(g backgroundGuest)
			var ready func()
			var releaseHost func()
			var hostGate <-chan struct{}
			if kind == "oom" {
				hooks.OnExit = func(leaf string, _ error) {
					data, _ := os.ReadFile(filepath.Join(leaf, "memory.events.local"))
					oomRead <- string(data)
				}
				started := make(chan struct{})
				registerBackgroundHost(t, src, "hold", func(ctx context.Context, _ json.RawMessage) (*tool.ToolResult, error) {
					close(started)
					select {
					case <-hostGate:
					case <-ctx.Done():
					}
					return tool.NewTextResult("release"), nil
				})
				code = `await tools.hold({}); const a = []; for (;;) { a.push(new Array(1 << 20).fill(1.5)); }`
				ready = func() { receive(t, started) }
				trigger = func(backgroundGuest) { releaseHost() }
			} else {
				registerBackgroundHost(t, src, "hold", func(context.Context, json.RawMessage) (*tool.ToolResult, error) {
					return tool.NewTextResult("hold"), nil
				})
				eventsR, eventsW, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer eventsR.Close()
				defer eventsW.Close()
				releaseR, releaseW, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer releaseW.Close()
				defer releaseR.Close()
				binary = testChildBin
				mode := "hold-before-send:finish"
				wantEvent := "send:finish\n"
				if kind == "bad_frame" {
					mode = "bad-frame-after-hold:finish"
				} else if kind == "death_during_reply_ack" {
					mode = "hold-after-ack:reply"
					wantEvent = "after:reply\n"
				}
				hooks.ExtraFiles, hooks.ExtraEnv = []*os.File{eventsW, releaseR}, []string{"CODEMODE_TESTCHILD_MODE=" + mode}
				ready = func() {
					_ = eventsR.SetReadDeadline(time.Now().Add(10 * time.Second))
					if line, err := bufio.NewReader(eventsR).ReadString('\n'); line != wantEvent || err != nil {
						t.Fatalf("guest barrier %q: %v", line, err)
					}
				}
				trigger = func(g backgroundGuest) {
					var err error
					if kind == "bad_frame" {
						_, err = releaseW.WriteString("\n")
					} else {
						err = syscall.Kill(g.pid, syscall.SIGKILL)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			f, spy := backgroundSubprocess(t, src, Config{GuestMemoryBytes: 128 << 20}, binary, hooks)
			if kind == "oom" {
				hostGate, releaseHost = testGate(t)
			}
			initial := f.submit(t.Context(), code)
			g := receive(t, guest)
			ready()
			id := f.trace.until(t, "observation_timer_created", "", 1)
			f.clock.Advance(DefaultYieldAfter)
			checkReply(t, receive(t, initial), "running", "")
			trigger(g)
			f.trace.until(t, "terminal_published", id, 1)
			f.trace.until(t, "after_live_release", id, 1)
			first := receive(t, executeAsync(t.Context(), f.wait, backgroundWaitArgs(id, 0, false)))
			if first.err == nil || first.result != nil {
				t.Fatalf("unattended fault was not recorded: %+v", first)
			}
			f.lookup(t, id, 0, false, "failed", "internal")
			if n := spy.host.finishCount(1); n != 1 {
				t.Fatalf("first reservation settled %d times", n)
			}
			if kind == "oom" {
				report := receive(t, oomRead)
				kills := 0
				for line := range strings.SplitSeq(report, "\n") {
					if k, v, ok := strings.Cut(line, " "); ok && k == "oom_kill" {
						kills, _ = strconv.Atoi(v)
					}
				}
				if kills == 0 {
					t.Fatalf("guest did not record a real OOM kill: %q", report)
				}
			}
			leafGone(t, g.leaf)
		})
	}
}

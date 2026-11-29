//go:build linux && integration

package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/dailz1/go-agent/codemode/internal/wire"
	"github.com/dailz1/go-agent/tool"
)

var (
	childBin     string
	testChildBin string
	buildDir     string
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "codemode-integration-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	buildDir = dir
	childBin = filepath.Join(dir, "codemode-child")
	testChildBin = filepath.Join(dir, "testchild")
	for _, b := range []struct{ out, pkg string }{{childBin, "./cmd/codemode-child"}, {testChildBin, "./internal/testchild"}} {
		cmd := exec.Command("go", "build", "-o", b.out, b.pkg)
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "build %s: %v\n", b.pkg, err)
			os.RemoveAll(dir)
			os.Exit(1)
		}
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// cgroupRoot resolves the delegating directory the tests create leaves
// under: CODEMODE_TEST_CGROUP_ROOT, or the nearest ancestor of this
// process's own cgroup that accepts a fully configured leaf. Missing
// capability fails the test instead of skipping it.
func cgroupRoot(t *testing.T) string {
	t.Helper()
	if root := os.Getenv("CODEMODE_TEST_CGROUP_ROOT"); root != "" {
		if err := probeRoot(root); err != nil {
			t.Fatalf("cgroup root %s: %v", root, err)
		}
		return root
	}
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Fatalf("read /proc/self/cgroup: %v", err)
	}
	_, path, ok := strings.Cut(strings.TrimSpace(string(data)), "::")
	if !ok {
		t.Fatalf("unexpected /proc/self/cgroup: %q", data)
	}
	for dir := filepath.Join("/sys/fs/cgroup", path); ; dir = filepath.Dir(dir) {
		if err := probeRoot(dir); err == nil {
			return dir
		}
		if dir == "/sys/fs/cgroup" {
			t.Fatalf("no ancestor cgroup of %s accepts a configured leaf (set CODEMODE_TEST_CGROUP_ROOT): %v", path, err)
		}
	}
}

func probeRoot(root string) error {
	probe, err := os.MkdirTemp(root, "codemode-test-probe-")
	if err != nil {
		return err
	}
	defer os.Remove(probe)
	for name, value := range map[string]string{"memory.max": "268435456", "memory.swap.max": "0", "memory.oom.group": "1", "cpu.max": "100000 100000", "pids.max": "128"} {
		if err := os.WriteFile(filepath.Join(probe, name), []byte(value), 0o644); err != nil {
			return err
		}
	}
	return nil
}

type spyHost struct {
	inner    Host
	mu       sync.Mutex
	finishes map[uint64]int
	reserves int
}

func (s *spyHost) Submit(name string, args json.RawMessage) (uint64, *Failure) {
	return s.inner.Submit(name, args)
}

func (s *spyHost) Reserve() (CallReply, bool) {
	reply, ok := s.inner.Reserve()
	if ok {
		s.mu.Lock()
		s.reserves++
		s.mu.Unlock()
	}
	return reply, ok
}

func (s *spyHost) FinishDelivery(callID uint64) {
	s.mu.Lock()
	s.finishes[callID]++
	s.mu.Unlock()
	s.inner.FinishDelivery(callID)
}

func (s *spyHost) finishCount(id uint64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.finishes[id]
}

type spyExecutor struct {
	inner *SubprocessExecutor
	host  *spyHost
}

func (s *spyExecutor) Profile() ExecutorProfile { return s.inner.Profile() }
func (s *spyExecutor) RenderAPI(tools []ToolDescriptor) (APIDocument, error) {
	return s.inner.RenderAPI(tools)
}

func (s *spyExecutor) Run(ctx context.Context, req RunRequest) (RunOutcome, error) {
	s.host = &spyHost{inner: req.Host, finishes: map[uint64]int{}}
	req.Host = s.host
	return s.inner.Run(ctx, req)
}

type isolated struct {
	m       *CodeMode
	model   *tool.Registry
	source  *tool.Registry
	wrapper *runCodeTool
	spy     *spyExecutor
	ex      *SubprocessExecutor
}

func newIsolated(t *testing.T, cfg Config, hooks *subprocessTestHooks, opts ...Option) *isolated {
	t.Helper()
	root := cgroupRoot(t)
	ex, err := NewSubprocessExecutor(SubprocessConfig{BinaryPath: childBin, CgroupRoot: root})
	if err != nil {
		t.Fatalf("subprocess executor: %v", err)
	}
	ex.hooks = hooks
	spy := &spyExecutor{inner: ex}
	source := tool.NewRegistry()
	model := tool.NewRegistry()
	if err := source.Register(&listIssuesTool{}); err != nil {
		t.Fatal(err)
	}
	apply := &applyTagTool{}
	if err := source.Register(apply); err != nil {
		t.Fatal(err)
	}
	m, err := Connect(context.Background(), source, model, cfg, append([]Option{WithExecutor(spy)}, opts...)...)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(m.Close)
	current, _ := model.Get(m.name)
	return &isolated{m: m, model: model, source: source, wrapper: current.(*runCodeTool), spy: spy, ex: ex}
}

func (it *isolated) run(t *testing.T, code string) (*tool.ToolResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	args, _ := json.Marshal(map[string]string{"code": code, "catalog_version": it.wrapper.gen.version})
	return it.wrapper.Execute(ctx, args)
}

type runAsync struct {
	res    chan *tool.ToolResult
	err    chan error
	done   chan struct{}
	codeNr *runCodeTool
}

func (it *isolated) startRun(t *testing.T, code string) *runAsync {
	t.Helper()
	ra := &runAsync{res: make(chan *tool.ToolResult, 1), err: make(chan error, 1), done: make(chan struct{}), codeNr: it.wrapper}
	go func() {
		defer close(ra.done)
		res, err := it.run(t, code)
		ra.res <- res
		ra.err <- err
	}()
	return ra
}

func (ra *runAsync) waitResponse(t *testing.T) (*tool.ToolResult, error) {
	t.Helper()
	select {
	case err := <-ra.err:
		return <-ra.res, err
	case <-time.After(30 * time.Second):
		t.Fatal("no response within 30s")
		return nil, nil
	}
}

func (it *isolated) waitCleanup(t *testing.T, ra *runAsync) {
	t.Helper()
	it.m.Close()
	<-ra.done
}

func leafGone(t *testing.T, leaf string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(leaf); errors.Is(err, os.ErrNotExist) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("cgroup leaf %s was not removed", leaf)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSubprocessProfileDeclaresRealDomains(t *testing.T) {
	ex, err := NewSubprocessExecutor(SubprocessConfig{BinaryPath: childBin, CgroupRoot: cgroupRoot(t)})
	if err != nil {
		t.Fatal(err)
	}
	p := ex.Profile()
	if p.Backend != "goja-subprocess" || !p.GuestMemoryBytes || !p.GuestForceStop || p.GuestStepLimit {
		t.Fatalf("profile = %+v", p)
	}
	if !strings.Contains(p.BackendVersion, wire.EngineVersion) {
		t.Fatalf("backend version must pin the engine: %q", p.BackendVersion)
	}
}

func TestSubprocessPlainReturn(t *testing.T) {
	var leaf string
	var pid int
	it := newIsolated(t, Config{}, &subprocessTestHooks{OnSpawn: func(p int, l string) { pid, leaf = p, l }})
	res, err := it.run(t, `return 1 + 1;`)
	if err != nil {
		t.Fatalf("hard error: %v", err)
	}
	if res.IsError() || strings.TrimSpace(res.Content) != "2" {
		t.Fatalf("result = %q", res.Content)
	}
	if pid == 0 {
		t.Fatal("no spawn recorded")
	}
	it.m.Close()
	if _, err := os.Stat(filepath.Join("/proc", strconv.Itoa(pid))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("child %d still alive after a clean run", pid)
	}
	leafGone(t, leaf)
}

func TestSubprocessToolRoundTripWithSpy(t *testing.T) {
	approvals := 0
	it := newIsolated(t, Config{}, nil, WithApproval(func(tool.ToolInfo, json.RawMessage) bool { approvals++; return true }))
	res, err := it.run(t, `const r = await tools["applyTag"]({}); return r.content;`)
	if err != nil {
		t.Fatalf("hard error: %v", err)
	}
	if res.IsError() || strings.TrimSpace(res.Content) != "tagged" {
		t.Fatalf("result = %q", res.Content)
	}
	if approvals != 1 {
		t.Fatalf("approvals = %d, want 1", approvals)
	}
	it.m.Close()
	if it.spy.host.finishCount(1) != 1 {
		t.Fatalf("FinishDelivery on call 1 = %d, want exactly 1", it.spy.host.finishCount(1))
	}
}

// Two concurrent nested calls: each reservation settles exactly once.
func TestSubprocessParallelCallsSettleEachOnce(t *testing.T) {
	it := newIsolated(t, Config{}, nil)
	res, err := it.run(t, `const [a, b] = await Promise.all([tools["listIssues"]({projectId: "P1"}), tools["listIssues"]({projectId: "P2"})]); return a.value.items.length + b.value.items.length;`)
	if err != nil {
		t.Fatalf("hard error: %v", err)
	}
	if res.IsError() || strings.TrimSpace(res.Content) != "3" {
		t.Fatalf("result = %q", res.Content)
	}
	it.m.Close()
	for id := uint64(1); id <= 2; id++ {
		if n := it.spy.host.finishCount(id); n != 1 {
			t.Fatalf("FinishDelivery on call %d = %d, want exactly 1", id, n)
		}
	}
}

// B1 at the wire level: a tool error whose Content fills the result
// budget (HostResultBytes minus the "error" status, which the bridge
// counts too) and consists of control characters travels as one copy
// inside the frame limit and is catchable by the script.
func TestSubprocessLargeToolErrorIsCatchable(t *testing.T) {
	source := tool.NewRegistry()
	model := tool.NewRegistry()
	if err := source.Register(&bigErrorTool{}); err != nil {
		t.Fatal(err)
	}
	ex, err := NewSubprocessExecutor(SubprocessConfig{BinaryPath: childBin, CgroupRoot: cgroupRoot(t)})
	if err != nil {
		t.Fatal(err)
	}
	m, err := Connect(context.Background(), source, model, Config{}, WithExecutor(ex))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	current, _ := model.Get(m.name)
	wrapper := current.(*runCodeTool)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	args, _ := json.Marshal(map[string]string{"code": `try { await tools["big"]({}); return "no"; } catch (e) { return e.result.content.length; }`, "catalog_version": wrapper.gen.version})
	res, err := wrapper.Execute(ctx, args)
	if err != nil {
		t.Fatalf("hard error: %v", err)
	}
	if res.IsError() || strings.TrimSpace(res.Content) != strconv.Itoa(bigErrorLen) {
		t.Fatalf("result = %q", res.Content)
	}
}

// bigErrorLen leaves room for the "error" status inside the default
// HostResultBytes of 1 MiB.
const bigErrorLen = (1 << 20) - 64

type bigErrorTool struct{}

func (t *bigErrorTool) Info() tool.ToolInfo {
	return tool.ToolInfo{Name: "big", Parameters: tool.NewParameterSchema()}
}

func (t *bigErrorTool) Execute(context.Context, json.RawMessage) (*tool.ToolResult, error) {
	return tool.NewErrorResult("%s", strings.Repeat("\x01", bigErrorLen)), nil
}

// B2 at the subprocess path: the finishing-phase admission rejection
// must not interrupt the child; the getter still returns 1.
func TestSubprocessGetterSuccess(t *testing.T) {
	it := newIsolated(t, Config{}, nil, WithApproval(func(tool.ToolInfo, json.RawMessage) bool { return true }))
	res, err := it.run(t, `return {get x(){ tools["applyTag"]({}); return 1; }};`)
	if err != nil {
		t.Fatalf("hard error: %v", err)
	}
	if res.IsError() || strings.TrimSpace(res.Content) != `{"x":1}` {
		t.Fatalf("result = %q", res.Content)
	}
	it.m.Close()
	if it.spy.host.reserves != 0 {
		t.Fatalf("getter must not reserve a delivery, reserves = %d", it.spy.host.reserves)
	}
}

// R1: the child must not encode the terminal value (which runs getters)
// before settled_ack arrived. The parent holds the ACK; the child
// reports reaching the ACK wait point on the test FD; the getter reports
// itself through console.log (a print request). With the child confirmed
// at the wait point, no print may have arrived; after the release the
// getter must have run and the result is {"x":1}.
func TestSubprocessEncodingWaitsForSettledAck(t *testing.T) {
	eventsR, eventsW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer eventsW.Close()
	defer eventsR.Close()
	ackHeld := make(chan struct{}, 1)
	release := make(chan struct{})
	var mu sync.Mutex
	var seen []wire.Kind
	it := newIsolated(t, Config{}, &subprocessTestHooks{
		BeforeWrite: func(k wire.Kind) {
			if k == wire.KindSettledAck {
				ackHeld <- struct{}{}
				<-release
			}
		},
		AfterEnqueue: func(k wire.Kind) {
			mu.Lock()
			seen = append(seen, k)
			mu.Unlock()
		},
		ExtraFiles: []*os.File{eventsW},
		ExtraEnv:   []string{"CODEMODE_TESTCHILD_MODE=report-before-ack:settled_ack"},
	}, WithApproval(func(tool.ToolInfo, json.RawMessage) bool { return true }))
	t.Cleanup(func() { closeOnce(release) })
	it.ex.cfg.BinaryPath = testChildBin
	it.spy.inner.cfg.BinaryPath = testChildBin
	ra := it.startRun(t, `return {get x(){ console.log("__getter_entered"); tools["applyTag"]({}); return 1; }};`)
	_ = eventsR.SetReadDeadline(time.Now().Add(10 * time.Second))
	buf := make([]byte, 64)
	n := 0
	for !strings.Contains(string(buf[:n]), "wait:settled_ack") {
		r, err := eventsR.Read(buf[n:])
		if err != nil {
			t.Fatalf("read barrier event: %v", err)
		}
		n += r
	}
	select {
	case <-ackHeld:
	case <-time.After(10 * time.Second):
		t.Fatal("settled_ack was never held")
	}
	mu.Lock()
	for _, k := range seen {
		if k == wire.KindPrint {
			mu.Unlock()
			t.Fatal("getter ran before settled_ack was written")
		}
	}
	mu.Unlock()
	close(release)
	res, err := ra.waitResponse(t)
	if err != nil {
		t.Fatalf("hard error: %v", err)
	}
	if res.IsError() || !strings.HasPrefix(res.Content, `{"x":1}`) || !strings.Contains(res.Content, "__getter_entered") {
		t.Fatalf("result = %q", res.Content)
	}
	it.waitCleanup(t, ra)
}

func TestSubprocessTimeoutKillsGuest(t *testing.T) {
	var leaf string
	exit := make(chan error, 1)
	it := newIsolated(t, Config{WallClock: 300 * time.Millisecond, VMExitTimeout: 2 * time.Second, HostDrainTimeout: 300 * time.Millisecond},
		&subprocessTestHooks{OnSpawn: func(_ int, l string) { leaf = l }, OnExit: func(_ string, err error) { exit <- err }})
	res, err := it.run(t, `while (true) {}`)
	if err != nil {
		t.Fatalf("hard error: %v", err)
	}
	if !res.IsError() || !strings.Contains(res.Content, "timeout") {
		t.Fatalf("expected timeout soft error, got %q", res.Content)
	}
	if strings.Contains(res.Content, "vmExited=false") {
		t.Fatalf("guest exit must be recorded before the response: %q", res.Content)
	}
	it.m.Close()
	select {
	case waitErr := <-exit:
		if waitErr == nil {
			t.Fatal("a killed guest must not wait out cleanly")
		}
	default:
		t.Fatal("exit hook never ran")
	}
	leafGone(t, leaf)
	if s := it.m.Snapshot(); s.LiveRuns != 0 || s.VMsNotExited != 0 {
		t.Fatalf("snapshot after close = %+v", s)
	}
}

// §8 "Reserve 后、resolver 前死亡": the parent's writer is held after the
// reservation was recorded; the child is killed while it waits for the
// reply. The reservation settles exactly once as aborted, the tool ran
// once, nothing is replayed.
func TestSubprocessDeathAfterReserveSettlesAborted(t *testing.T) {
	replyHeld := make(chan struct{}, 1)
	release := make(chan struct{})
	var pid int
	var leaf string
	it := newIsolated(t, Config{WallClock: 5 * time.Second, VMExitTimeout: time.Second, HostDrainTimeout: time.Second},
		&subprocessTestHooks{
			OnSpawn: func(p int, l string) { pid, leaf = p, l },
			BeforeWrite: func(k wire.Kind) {
				if k == wire.KindReply {
					replyHeld <- struct{}{}
					<-release
				}
			},
		})
	t.Cleanup(func() { closeOnce(release) })
	ra := it.startRun(t, `await tools["listIssues"]({projectId: "P1"}); return "done";`)
	select {
	case <-replyHeld:
	case <-time.After(10 * time.Second):
		t.Fatal("reply was never held")
	}
	if s := it.m.Snapshot(); s.DeliveriesInFlight != 1 {
		t.Fatalf("in-flight while the reply is held = %d, want 1", s.DeliveriesInFlight)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill child: %v", err)
	}
	close(release)
	_, err := ra.waitResponse(t)
	if err == nil {
		t.Fatal("a dead guest must surface as a hard error")
	}
	it.waitCleanup(t, ra)
	if n := it.spy.host.finishCount(1); n != 1 {
		t.Fatalf("FinishDelivery on call 1 = %d, want exactly 1 (aborted)", n)
	}
	leafGone(t, leaf)
}

// §8 "resolver 后、finish 前死亡": the child's proxy holds the finish
// frame after the resolver ran; the child is killed before finish is sent.
func TestSubprocessDeathBeforeFinishSettlesAborted(t *testing.T) {
	eventsR, eventsW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer eventsW.Close()
	defer eventsR.Close()
	releaseR, releaseW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer releaseR.Close()
	defer releaseW.Close()
	var pid int
	var leaf string
	it := newIsolated(t, Config{WallClock: 5 * time.Second, VMExitTimeout: time.Second, HostDrainTimeout: time.Second},
		&subprocessTestHooks{
			OnSpawn:    func(p int, l string) { pid, leaf = p, l },
			ExtraFiles: []*os.File{eventsW, releaseR},
			ExtraEnv:   []string{"CODEMODE_TESTCHILD_MODE=hold-before-send:finish"},
		})
	it.ex.cfg.BinaryPath = testChildBin
	it.spy.inner.cfg.BinaryPath = testChildBin
	ra := it.startRun(t, `await tools["listIssues"]({projectId: "P1"}); return "done";`)
	_ = eventsR.SetReadDeadline(time.Now().Add(10 * time.Second))
	buf := make([]byte, 64)
	n := 0
	for !strings.Contains(string(buf[:n]), "send:finish") {
		r, err := eventsR.Read(buf[n:])
		if err != nil {
			t.Fatalf("read barrier event: %v", err)
		}
		n += r
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill child: %v", err)
	}
	_, err = ra.waitResponse(t)
	if err == nil {
		t.Fatal("a dead guest must surface as a hard error")
	}
	it.waitCleanup(t, ra)
	if n := it.spy.host.finishCount(1); n != 1 {
		t.Fatalf("FinishDelivery on call 1 = %d, want exactly 1 (aborted)", n)
	}
	leafGone(t, leaf)
}

// §8 "reader join 后队列仍有 finish", order A: the finish is queued and
// the owner is frozen before consuming it; the child is killed and the
// reader joins on EOF; the owner then settles the queued finish once
// through the normal path and the late fault adds nothing.
func TestSubprocessQueuedFinishSettledNormallyAfterReaderJoin(t *testing.T) {
	queued := make(chan struct{}, 1)
	readerDone := make(chan struct{}, 1)
	release := make(chan struct{})
	var pid int
	var leaf string
	it := newIsolated(t, Config{WallClock: 5 * time.Second, VMExitTimeout: time.Second, HostDrainTimeout: time.Second},
		&subprocessTestHooks{
			OnSpawn: func(p int, l string) { pid, leaf = p, l },
			AfterEnqueue: func(k wire.Kind) {
				if k == wire.KindFinish {
					queued <- struct{}{}
				}
			},
			AfterReaderDone: func() { readerDone <- struct{}{} },
			BeforeConsume: func(openCount int, settled bool) {
				if openCount == 1 && settled {
					<-release
				}
			},
		})
	t.Cleanup(func() { closeOnce(release) })
	ra := it.startRun(t, `await tools["listIssues"]({projectId: "P1"}); return "done";`)
	select {
	case <-queued:
	case <-time.After(10 * time.Second):
		t.Fatal("finish was never queued")
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill child: %v", err)
	}
	select {
	case <-readerDone:
	case <-time.After(10 * time.Second):
		t.Fatal("reader never joined on EOF")
	}
	close(release)
	_, err := ra.waitResponse(t)
	if err == nil {
		t.Fatal("a dead guest must surface as a hard error")
	}
	it.waitCleanup(t, ra)
	if n := it.spy.host.finishCount(1); n != 1 {
		t.Fatalf("FinishDelivery on call 1 = %d, want exactly 1", n)
	}
	leafGone(t, leaf)
}

// §8 order B: the reader parsed the finish but is frozen before queueing
// it; the child is killed; the exit watcher fails the owner, which
// finishes the run before the frame is ever queued, so the cleanup
// settles the reservation as aborted exactly once.
func TestSubprocessParsedFinishNeverQueuedSettlesAborted(t *testing.T) {
	parsed := make(chan struct{}, 1)
	release := make(chan struct{})
	var pid int
	var leaf string
	finished := make(chan struct{}, 1)
	it := newIsolated(t, Config{WallClock: 5 * time.Second, VMExitTimeout: time.Second, HostDrainTimeout: time.Second},
		&subprocessTestHooks{
			OnSpawn: func(p int, l string) { pid, leaf = p, l },
			BeforeEnqueue: func(k wire.Kind) {
				if k == wire.KindFinish {
					parsed <- struct{}{}
					<-release
				}
			},
			AfterFinished: func() { finished <- struct{}{} },
		})
	t.Cleanup(func() { closeOnce(release) })
	ra := it.startRun(t, `await tools["listIssues"]({projectId: "P1"}); return "done";`)
	select {
	case <-parsed:
	case <-time.After(10 * time.Second):
		t.Fatal("finish was never parsed")
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill child: %v", err)
	}
	_, err := ra.waitResponse(t)
	if err == nil {
		t.Fatal("a dead guest must surface as a hard error")
	}
	// The owner must have finished (cleanup started) before the reader is
	// released, so the parsed finish can never be queued: this is the
	// aborted branch, not the normal one.
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("cleanup never started while the reader was held")
	}
	close(release)
	it.waitCleanup(t, ra)
	if n := it.spy.host.finishCount(1); n != 1 {
		t.Fatalf("FinishDelivery on call 1 = %d, want exactly 1 (aborted)", n)
	}
	leafGone(t, leaf)
}

func closeOnce(ch chan struct{}) {
	select {
	case <-ch:
	default:
		close(ch)
	}
}

// A descendant that outlives the direct child and keeps the protocol
// pipe open: the tree must be killed through cgroup.kill before the
// reader can see EOF and the run can finish.
func TestSubprocessDescendantHoldingPipeIsKilled(t *testing.T) {
	populatedAtExit := make(chan string, 1)
	var leaf string
	it := newIsolated(t, Config{WallClock: 10 * time.Second, VMExitTimeout: 3 * time.Second, HostDrainTimeout: time.Second},
		&subprocessTestHooks{
			OnSpawn:  func(_ int, l string) { leaf = l },
			ExtraEnv: []string{"CODEMODE_TESTCHILD_MODE=spawn-holder"},
			OnExit: func(leaf string, _ error) {
				ev, _ := os.ReadFile(filepath.Join(leaf, "cgroup.events"))
				populatedAtExit <- string(ev)
			},
		})
	it.ex.cfg.BinaryPath = testChildBin
	it.spy.inner.cfg.BinaryPath = testChildBin
	ra := it.startRun(t, `await tools["listIssues"]({projectId: "P1"}); return "done";`)
	res, err := ra.waitResponse(t)
	if err != nil {
		t.Fatalf("hard error: %v", err)
	}
	if res.IsError() || strings.TrimSpace(res.Content) != "done" {
		t.Fatalf("result = %q", res.Content)
	}
	it.waitCleanup(t, ra)
	select {
	case ev := <-populatedAtExit:
		if !strings.Contains(ev, "populated 1") {
			t.Fatalf("the holder descendant should still be alive when the direct child exited: %q", ev)
		}
	default:
		t.Fatal("exit hook never ran")
	}
	leafGone(t, leaf)
}

func TestSubprocessOOMKillIsInternal(t *testing.T) {
	exit := make(chan string, 1)
	it := newIsolated(t, Config{GuestMemoryBytes: 128 << 20, WallClock: 20 * time.Second, VMExitTimeout: 2 * time.Second, HostDrainTimeout: time.Second},
		&subprocessTestHooks{OnExit: func(leaf string, err error) {
			data, readErr := os.ReadFile(filepath.Join(leaf, "memory.events.local"))
			if readErr != nil {
				exit <- "read error: " + readErr.Error()
				return
			}
			exit <- fmt.Sprintf("%v\n%s", err, data)
		}})
	_, err := it.run(t, `const a = []; for (;;) { a.push(new Array(1 << 20).fill(1.5)); }`)
	if err == nil {
		t.Fatal("an OOM-killed guest must surface as a hard error")
	}
	it.m.Close()
	select {
	case report := <-exit:
		if !strings.Contains(report, "signal") || !strings.Contains(report, "oom_kill") {
			t.Fatalf("exit report = %q", report)
		}
		oom := 0
		for _, line := range strings.Split(report, "\n") {
			if k, v, ok := strings.Cut(line, " "); ok && k == "oom_kill" {
				oom, _ = strconv.Atoi(strings.TrimSpace(v))
			}
		}
		if oom == 0 {
			t.Fatalf("memory.events.local shows no oom_kill: %q", report)
		}
	default:
		t.Fatal("exit hook never ran")
	}
}

// D1: script-level soft failures (throw, compile error, undefined) stay
// soft errors on the subprocess path; a literal null terminal value is a
// success whose content is the JSON null; an omitted value carries the
// omission marker.
func TestSubprocessScriptFailuresStaySoft(t *testing.T) {
	cases := []struct {
		name, code, want string
	}{
		{"throw", `throw new Error("boom");`, "boom"},
		{"compile error", `return {;`, ""},
		{"undefined", `return undefined;`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			it := newIsolated(t, Config{}, nil)
			res, err := it.run(t, tc.code)
			if err != nil {
				t.Fatalf("%s must stay a soft error, got hard error: %v", tc.name, err)
			}
			if !res.IsError() {
				t.Fatalf("%s must be an error result, got %q", tc.name, res.Content)
			}
			if tc.want != "" && !strings.Contains(res.Content, tc.want) {
				t.Fatalf("%s: content %q lacks %q", tc.name, res.Content, tc.want)
			}
			it.m.Close()
		})
	}
}

func TestSubprocessNullTerminalValueIsSuccess(t *testing.T) {
	it := newIsolated(t, Config{}, nil)
	res, err := it.run(t, `return null;`)
	if err != nil {
		t.Fatalf("hard error: %v", err)
	}
	if res.IsError() || strings.TrimSpace(res.Content) != "null" {
		t.Fatalf("return null must succeed with JSON null, got %q", res.Content)
	}
}

// The guest's stderr tail rides in the hard error and the settlement
// diagnostics reach the observer as late_finished events.
func TestSubprocessDiagnosticsAreObservable(t *testing.T) {
	spawned := make(chan int, 1)
	late := make(chan string, 64)
	replyHeld := make(chan struct{}, 1)
	release := make(chan struct{})
	stderrSeen := make(chan int, 16)
	eventsR, eventsW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer eventsW.Close()
	defer eventsR.Close()
	it := newIsolated(t, Config{WallClock: 5 * time.Second, VMExitTimeout: time.Second, HostDrainTimeout: time.Second},
		&subprocessTestHooks{
			OnSpawn:         func(p int, _ string) { spawned <- p },
			ExtraFiles:      []*os.File{eventsW},
			ExtraEnv:        []string{"CODEMODE_TESTCHILD_MODE=stderr-trace"},
			AfterStderrRead: func(n int) { stderrSeen <- n },
			BeforeWrite: func(k wire.Kind) {
				if k == wire.KindReply {
					replyHeld <- struct{}{}
					<-release
				}
			},
		},
		WithCallObserver(func(ev CallEvent) {
			if ev.State == CallLateFinished {
				late <- ev.Note
			}
		}))
	t.Cleanup(func() { closeOnce(release) })
	it.ex.cfg.BinaryPath = testChildBin
	it.spy.inner.cfg.BinaryPath = testChildBin
	ra := it.startRun(t, SCRIPT_DIAG)
	var pid int
	select {
	case pid = <-spawned:
	case <-time.After(10 * time.Second):
		t.Fatal("child never started")
	}
	_ = eventsR.SetReadDeadline(time.Now().Add(10 * time.Second))
	buf := make([]byte, 32)
	if _, err := eventsR.Read(buf); err != nil || !strings.Contains(string(buf), "traced") {
		t.Fatalf("child never reported its stderr trace: %v %q", err, buf)
	}
	select {
	case <-replyHeld:
	case <-time.After(10 * time.Second):
		t.Fatal("reply was never held")
	}
	// The host's stderr collector must have read the marker before the
	// guest dies, otherwise the first fault would carry an empty tail.
	collected := false
	for !collected {
		select {
		case n := <-stderrSeen:
			collected = n >= len("guest-side-trace")
		case <-time.After(10 * time.Second):
			t.Fatal("host never collected the guest's stderr")
		}
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	close(release)
	_, err = ra.waitResponse(t)
	if err == nil {
		t.Fatal("a dead guest must surface as a hard error")
	}
	if !strings.Contains(err.Error(), "guest stderr: guest-side-trace") {
		t.Fatalf("the guest's stderr tail must ride in the hard error: %v", err)
	}
	it.waitCleanup(t, ra)
	deadline := time.After(3 * time.Second)
	for {
		select {
		case note := <-late:
			if strings.Contains(note, "settled as aborted") {
				return
			}
		case <-deadline:
			t.Fatal("no aborted-settlement diagnostic reached the observer")
		}
	}
}

const SCRIPT_DIAG = `await tools["listIssues"]({projectId: "P1"}); return "done";`

// F1: a terminal value full of "<" is 200 KB on the guest and must stay
// 200 KB on the wire; the default OutputBytes accepts it.
func TestSubprocessHTMLHeavyValueTravelsVerbatim(t *testing.T) {
	it := newIsolated(t, Config{}, nil)
	res, err := it.run(t, `return "<".repeat(200000);`)
	if err != nil {
		t.Fatalf("hard error: %v", err)
	}
	if res.IsError() || len(res.Content) != 200000 {
		t.Fatalf("content length = %d (%q...)", len(res.Content), res.Content[:min(16, len(res.Content))])
	}
}

// F2: a script-selected invalid image ref is a soft failure (the bridge's
// image table rejects it in projection), never a hard infrastructure error.
func TestSubprocessInvalidImageRefIsSoftFailure(t *testing.T) {
	it := newIsolated(t, Config{}, nil)
	res, err := it.run(t, `return output(1, {ref: "!"});`)
	if err != nil {
		t.Fatalf("an invalid image ref must stay a soft error, got hard error: %v", err)
	}
	if !res.IsError() {
		t.Fatalf("an invalid image ref must be rejected, got %q", res.Content)
	}
}

// picTool returns one tiny image so the bridge mints a real token.
type picTool struct{}

func (t *picTool) Info() tool.ToolInfo {
	return tool.ToolInfo{Name: "pic", Description: "one pixel", Parameters: tool.NewParameterSchema()}
}

func (t *picTool) Execute(context.Context, json.RawMessage) (*tool.ToolResult, error) {
	res := tool.NewTextResult("pixel")
	res.Images = []tool.Image{{MIMEType: "image/png", Data: []byte{0x89, 0x50, 0x4e, 0x47}}}
	return res, nil
}

// E3/M5: 300,000 repeats of a real bridge token. The conservative
// estimate (6 bytes per token byte) exceeds the frame limit, so the guest
// must fall back to measuring the real encoding (7.2 MB) and carry the
// body; the host receives all 300,000 refs in the done frame.
func TestSubprocessManyDuplicateRefsAreCarried(t *testing.T) {
	var gotRefs int
	it := newIsolated(t, Config{}, &subprocessTestHooks{BeforeDispatch: func(f wire.Frame) {
		if f.Kind != wire.KindDone {
			return
		}
		var db wire.DoneBody
		if err := wire.DecodeBody(f, &db); err == nil {
			gotRefs = len(db.Images)
		}
	}})
	if err := it.source.Register(&picTool{}); err != nil {
		t.Fatal(err)
	}
	if err := it.m.Refresh(); err != nil {
		t.Fatal(err)
	}
	current, _ := it.model.Get(it.m.name)
	it.wrapper = current.(*runCodeTool)
	res, err := it.run(t, `const r = await tools["pic"]({});
const refs = [];
for (let i = 0; i < 300000; i++) { refs.push(r.images[0]); }
return output("ok", ...refs);`)
	if err != nil {
		t.Fatalf("hard error: %v", err)
	}
	if res.IsError() {
		t.Fatalf("the repeated refs must be carried, got %q", res.Content)
	}
	it.m.Close()
	if gotRefs != 300000 {
		t.Fatalf("host received %d refs in done, want 300000", gotRefs)
	}
}

func TestSubprocessPreflightRejectsBeforeSpawn(t *testing.T) {
	spawned := false
	it := newIsolated(t, Config{HostResultBytes: 2 << 20}, &subprocessTestHooks{OnSpawn: func(int, string) { spawned = true }})
	_, err := it.run(t, `return 1;`)
	if err == nil {
		t.Fatal("a backend configured beyond the frame limit must fail before the script runs")
	}
	if spawned {
		t.Fatal("no child may be spawned when the pre-flight fails")
	}
}

func TestSubprocessHandshakeRejectsForeignBinary(t *testing.T) {
	root := cgroupRoot(t)
	ex, err := NewSubprocessExecutor(SubprocessConfig{BinaryPath: "/bin/cat", CgroupRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	source := tool.NewRegistry()
	model := tool.NewRegistry()
	calls := 0
	if err := source.Register(&counterTool{name: "w", onCall: func() { calls++ }}); err != nil {
		t.Fatal(err)
	}
	m, err := Connect(context.Background(), source, model, Config{}, WithExecutor(ex))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	current, _ := model.Get(m.name)
	wrapper := current.(*runCodeTool)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	args, _ := json.Marshal(map[string]string{"code": `tools["w"]({}); return 1;`, "catalog_version": wrapper.gen.version})
	_, err = wrapper.Execute(ctx, args)
	if err == nil {
		t.Fatal("a foreign binary must fail the handshake as a hard error")
	}
	if calls != 0 {
		t.Fatalf("no tool may run when the handshake fails, calls = %d", calls)
	}
}

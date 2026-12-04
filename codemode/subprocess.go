package codemode

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/dailz1/go-agent/codemode/internal/wire"
)

// DefaultGuestMemory is the per-execution cgroup memory limit used when
// Config.GuestMemoryBytes is zero.
const DefaultGuestMemory uint64 = 256 << 20

// guestPageSize is the granularity memory limits are rounded down to.
const guestPageSize uint64 = 4096

// stderrKeep bounds how much of the child's stderr is kept as a
// diagnostic; the rest is drained and discarded.
const stderrKeep = 8 << 10

// diagKeep bounds the in-memory diagnostic trail of one run.
const diagKeep = 64

// ErrUnsupported is returned by NewSubprocessExecutor on platforms
// without the cgroup v2 process backend.
var ErrUnsupported = errors.New("codemode: subprocess executor requires Linux cgroup v2")

// errStoppedBeforeSpawn reports a stop that arrived before the child was
// created; the run ends without a process ever existing.
var errStoppedBeforeSpawn = errors.New("codemode subprocess: stopped before spawn")

// SubprocessConfig names the deployment inputs of the isolated backend.
// Both paths must be absolute. The binary is the codemode-child built
// from this exact source version; the cgroup root is a directory the
// deploying service may create leaves under, with the memory, cpu and
// pids controllers enabled. Nothing here falls back to the in-process
// backend and nothing is searched on PATH.
type SubprocessConfig struct {
	BinaryPath string
	CgroupRoot string
}

// SubprocessExecutor is the opt-in hard-isolation backend: one fresh
// child process per Run, confined to its own cgroup (memory.max,
// memory.swap.max=0, cpu.max one core, pids.max 128), driven over the
// wire protocol, killed through cgroup.kill on stop. The host keeps the
// registry, approvals and tool execution; the child only evaluates.
type SubprocessExecutor struct {
	cfg   SubprocessConfig
	goja  *GojaExecutor
	hooks *subprocessTestHooks
}

// subprocessTestHooks are in-package barriers for the integration tests;
// production executors run with nil.
type subprocessTestHooks struct {
	// BeforeWrite runs on the writer goroutine before a frame of the
	// given kind is written; the hook may block to hold the answer.
	BeforeWrite func(kind wire.Kind)
	// BeforeDispatch runs on the proxy owner before it handles one
	// request frame; the hook may block to hold owner consumption.
	BeforeDispatch func(f wire.Frame)
	// BeforeEnqueue runs on the reader before a frame is queued for the
	// owner; the hook may block to hold the frame back.
	BeforeEnqueue func(kind wire.Kind)
	// AfterEnqueue runs on the reader after a frame was queued for the
	// owner.
	AfterEnqueue func(kind wire.Kind)
	// AfterReaderDone runs on the reader after its last Recv returned.
	AfterReaderDone func()
	// AfterStderrRead runs on the stderr collector after each read.
	AfterStderrRead func(n int)
	// AfterFinished runs on the owner right after the run's finished
	// signal was closed (cleanup started).
	AfterFinished func()
	// BeforeConsume runs on the proxy owner at the top of every loop
	// iteration before a queued frame or a reported fault is taken; it
	// receives the number of open reservations and whether the child's
	// settled frame was already handled.
	BeforeConsume func(openCount int, settled bool)
	// ExtraFiles are inherited by the child after stderr (fd 3, 4, ...).
	ExtraFiles []*os.File
	// ExtraEnv is appended to the child's minimal environment.
	ExtraEnv []string
	// OnSpawn reports the child's PID and cgroup leaf right after Start.
	OnSpawn func(pid int, leaf string)
	// OnExit reports the direct child's Wait result and the leaf before
	// the leaf is removed, so tests can read memory.events.local.
	OnExit func(leaf string, waitErr error)
}

// NewSubprocessExecutor validates the deployment inputs and the platform
// without starting any process: the binary must be an absolute, executable
// regular file and the cgroup root must accept a probe leaf with every
// control file the backend writes. Errors here mean the isolated backend
// cannot run in this deployment; the in-process goja backend stays
// available through Connect's default. Spawn-time conditions (clone3
// availability, the engine and protocol versions of the installed
// binary) surface at Run.
func NewSubprocessExecutor(cfg SubprocessConfig) (*SubprocessExecutor, error) {
	if err := platformCheck(cfg); err != nil {
		return nil, err
	}
	return &SubprocessExecutor{cfg: cfg, goja: NewGojaExecutor()}, nil
}

// Profile declares the isolated backend's real capabilities: the guest
// runs in a cgroup whose memory is bounded and whose whole tree can be
// killed, so those two domains are true; steps are still not metered.
func (s *SubprocessExecutor) Profile() ExecutorProfile {
	p := s.goja.Profile()
	p.Backend = "goja-subprocess"
	p.BackendVersion = fmt.Sprintf("wire/%d %s", wire.Version, wire.EngineVersion)
	p.GuestMemoryBytes = true
	p.GuestForceStop = true
	p.GuestStepLimit = false
	return p
}

// RenderAPI reuses the goja renderer: the child runs the same engine, so
// the model sees the same declarations.
func (s *SubprocessExecutor) RenderAPI(tools []ToolDescriptor) (APIDocument, error) {
	return s.goja.RenderAPI(tools)
}

// spawnExtras are test-only additions to the child's environment and
// inherited descriptors; production spawns pass the zero value.
type spawnExtras struct {
	files []*os.File
	env   []string
}

// guestProcess is the platform layer Run drives: one spawned child with
// its protocol pipes and cgroup leaf.
type guestProcess interface {
	Stdin() io.WriteCloser
	Stdout() io.ReadCloser
	Stderr() io.Reader
	// Kill asks the kernel to end the whole cgroup tree; safe to call
	// repeatedly, and it reports whether the kernel accepted the request.
	Kill() error
	// Exited is closed once the direct child's Wait returned; WaitErr
	// then holds the result. Both may be waited on by several parties.
	Exited() <-chan struct{}
	WaitErr() error
	// WaitTreeClean waits until the cgroup has no live process, killing
	// remaining descendants if the direct child left any; it reports an
	// error when the tree is not clean within the timeout.
	WaitTreeClean(timeout time.Duration) error
	// Close releases every host-side descriptor and removes the cgroup
	// leaf; removal fails while any process remains.
	Close() error
	PID() int
	Leaf() string
}

// guestRun is the per-Run state shared by the proxy owner, the reader,
// the writer and the exit watcher.
type guestRun struct {
	req   RunRequest
	g     guestProcess
	conn  *wire.Conn
	hooks *subprocessTestHooks

	reqQ       chan wire.Frame
	wrQ        chan writeJob
	fail       chan error
	readerDone chan struct{}
	finished   chan struct{}
	exited     chan struct{}
	wg         sync.WaitGroup

	mu            sync.Mutex
	unanswered    uint64
	writing       chan struct{}
	lastRequestID uint64
	doneSeen      bool
	open          map[uint64]struct{}
	closed        map[uint64]struct{}
	settled       bool
	failed        bool
	started       bool
	expected      bool
	candidate     *RunOutcome
	readerErr     error
	waitErr       error
	diag          []string

	stderrMu   sync.Mutex
	stderrTail []byte
}

type writeJob struct {
	kind      wire.Kind
	requestID uint64
	callID    uint64
	body      any
	done      chan error
}

// Run is the VM-owner entry of the isolated backend. It spawns the
// child, drives the protocol as the proxy owner until the candidate
// outcome is accepted or the run stops, then waits for the real exit of
// the process tree before settling open reservations and returning. It
// returns only after every goroutine and I/O worker it started has
// ended; an empty outcome means the run stopped and the supervisor's
// cause stands.
func (s *SubprocessExecutor) Run(ctx context.Context, req RunRequest) (RunOutcome, error) {
	return s.run(ctx, req, false, nil)
}

func (s *SubprocessExecutor) runWithDiscovery(ctx context.Context, req RunRequest, corpus []string) (RunOutcome, error) {
	return s.run(ctx, req, true, corpus)
}

func (s *SubprocessExecutor) run(_ context.Context, req RunRequest, discovery bool, corpus []string) (RunOutcome, error) {
	names := make([]string, len(req.Tools))
	for i, t := range req.Tools {
		names[i] = t.Name
	}
	mem := guestMemory(req.Limits.GuestMemoryBytes)
	if mem == 0 {
		req.Control.ExecutorFailed(errors.New("guest memory limit is below one page"))
		return RunOutcome{}, nil
	}
	if err := wire.Preflight(toWireLimits(req.Limits, mem), names); err != nil {
		req.Control.ExecutorFailed(fmt.Errorf("subprocess backend configured beyond the frame limit: %w", err))
		return RunOutcome{}, nil
	}
	body := subprocessInit(req, mem, discovery, corpus)
	if err := wire.PreflightInit(body); err != nil {
		req.Control.ExecutorFailed(fmt.Errorf("subprocess backend configured beyond the frame limit: %w", err))
		return RunOutcome{}, nil
	}
	var epoch [16]byte
	if _, err := rand.Read(epoch[:]); err != nil {
		req.Control.ExecutorFailed(fmt.Errorf("mint epoch: %w", err))
		return RunOutcome{}, nil
	}
	r := &guestRun{
		req:        req,
		hooks:      s.hooks,
		reqQ:       make(chan wire.Frame, 2),
		wrQ:        make(chan writeJob, 2),
		fail:       make(chan error, 3),
		readerDone: make(chan struct{}),
		finished:   make(chan struct{}),
		exited:     make(chan struct{}),
		open:       make(map[uint64]struct{}),
		closed:     make(map[uint64]struct{}),
	}

	// The stop hook is registered before any spawn: it only closes the
	// kill request channel, which the guest consults before Start and
	// the kill supervisor consumes afterwards, so a stop racing the
	// spawn still reaches the new process.
	killReq := make(chan struct{})
	var killOnce sync.Once
	req.Control.RegisterInterrupt(func() { killOnce.Do(func() { close(killReq) }) })

	var extras spawnExtras
	if s.hooks != nil {
		extras.files = s.hooks.ExtraFiles
		extras.env = s.hooks.ExtraEnv
	}
	g, err := startGuest(s.cfg, mem, killReq, extras)
	if err != nil {
		if !errors.Is(err, errStoppedBeforeSpawn) {
			req.Control.ExecutorFailed(fmt.Errorf("start guest: %w", err))
		}
		return RunOutcome{}, nil
	}
	r.g = g
	if s.hooks != nil && s.hooks.OnSpawn != nil {
		s.hooks.OnSpawn(g.PID(), g.Leaf())
	}
	r.conn = wire.NewConn(streamRW{r: g.Stdout(), w: g.Stdin()}, hex.EncodeToString(epoch[:]), req.Generation)
	return r.runOwner(body), nil
}

func (r *guestRun) runOwner(body wire.InitBody) RunOutcome {
	g := r.g
	// The exit watcher turns the Wait result into the run's exit fact
	// and reports a death before completion the moment it happens, so
	// an owner blocked in Host.Reserve is woken by the supervisor's stop
	// rather than by the wall clock.
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		<-g.Exited()
		err := g.WaitErr()
		r.mu.Lock()
		r.waitErr = err
		expected := r.expected
		r.mu.Unlock()
		close(r.exited)
		if !expected {
			r.abnormal("guest exited before completion", err)
		}
	}()

	// The handshake runs on the owner alone: the reader goroutine must not
	// start before hello/ready/init are through, or it would race the
	// owner for the same buffered stream.
	if err := r.handshake(body); err != nil {
		r.failRun(err)
		r.cleanup()
		return r.outcome()
	}
	if !r.hasFailed() {
		r.started = true
		r.wg.Add(3)
		go func() { defer r.wg.Done(); r.readLoop() }()
		go func() { defer r.wg.Done(); r.writeLoop() }()
		go func() { defer r.wg.Done(); r.collectStderr() }()
		r.loop()
	}
	r.cleanup()
	return r.outcome()
}

type streamRW struct {
	r io.Reader
	w io.Writer
}

func (p streamRW) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p streamRW) Write(b []byte) (int, error) { return p.w.Write(b) }

func guestMemory(cfg uint64) uint64 {
	if cfg == 0 {
		return DefaultGuestMemory
	}
	if cfg < guestPageSize {
		return 0
	}
	return cfg / guestPageSize * guestPageSize
}

func toWireLimits(l Limits, mem uint64) wire.Limits {
	return wire.Limits{
		WallClock: int64(l.WallClock), VMExitTimeout: int64(l.VMExitTimeout), HostDrainTimeout: int64(l.HostDrainTimeout),
		MaxCalls: l.MaxCalls, MaxHostConcurrency: l.MaxHostConcurrency, SourceBytes: l.SourceBytes, ArgsBytes: l.ArgsBytes,
		HostResultBytes: l.HostResultBytes, HostDataBytes: l.HostDataBytes, MaxImages: l.MaxImages, StdoutBytes: l.StdoutBytes,
		OutputBytes: l.OutputBytes, ProjectionDepth: l.ProjectionDepth, ProjectionElements: l.ProjectionElements,
		GuestSteps: l.GuestSteps, GuestMemoryBytes: mem,
	}
}

func toWireTools(tools []ToolDescriptor) []wire.ToolDescriptor {
	out := make([]wire.ToolDescriptor, len(tools))
	for i, t := range tools {
		out[i] = wire.ToolDescriptor{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema}
	}
	return out
}

func subprocessInit(req RunRequest, mem uint64, discovery bool, corpus []string) wire.InitBody {
	return wire.InitBody{Source: req.Source, Tools: toWireTools(req.Tools), Limits: toWireLimits(req.Limits, mem), Discovery: discovery, SearchCorpus: corpus}
}

func (r *guestRun) handshake(body wire.InitBody) error {
	if err := r.conn.Send(wire.KindHello, 0, 0, wire.HelloBody{EngineVersion: wire.EngineVersion}); err != nil {
		return fmt.Errorf("hello: %w", err)
	}
	f, err := r.conn.Recv()
	if err != nil {
		return fmt.Errorf("ready: %w", err)
	}
	var rb wire.ReadyBody
	if f.Kind != wire.KindReady || wire.DecodeBody(f, &rb) != nil || rb.EngineVersion != wire.EngineVersion {
		return fmt.Errorf("engine handshake mismatch: kind %s", f.Kind)
	}
	if err := r.conn.Send(wire.KindInit, 0, 0, body); err != nil {
		return fmt.Errorf("init: %w", err)
	}
	return nil
}

// loop is the proxy owner: the only goroutine that calls Submit,
// Reserve, FinishDelivery and ScriptSettled. Queued frames are handled
// before a reported fault, so a finish the reader already parsed is
// settled normally even when the child died right after sending it; the
// cleanup settles whatever is still open either way. It leaves when a
// candidate outcome is accepted (exit was written) or on a fault.
func (r *guestRun) loop() {
	for {
		if r.hooks != nil && r.hooks.BeforeConsume != nil {
			r.mu.Lock()
			settled := r.settled
			r.mu.Unlock()
			r.hooks.BeforeConsume(len(r.open), settled)
		}
		select {
		case f := <-r.reqQ:
			if !r.handle(f) {
				return
			}
			continue
		default:
		}
		select {
		case f := <-r.reqQ:
			if !r.handle(f) {
				return
			}
		case err := <-r.fail:
			r.failRun(err)
			return
		}
	}
}

func (r *guestRun) handle(f wire.Frame) bool {
	if r.hooks != nil && r.hooks.BeforeDispatch != nil {
		r.hooks.BeforeDispatch(f)
	}
	switch f.Kind {
	case wire.KindSubmit:
		var sb wire.SubmitBody
		if err := wire.DecodeBody(f, &sb); err != nil {
			r.failRun(err)
			return false
		}
		callID, failure := r.req.Host.Submit(sb.Name, sb.Args)
		if err := r.write(wire.KindSubmitted, f.RequestID, callID, wire.SubmittedBody{Failure: toWireFailure(failure), Stopped: r.req.Control.StopRequested()}); err != nil {
			r.failRun(err)
			return false
		}
	case wire.KindReserve:
		var body wire.ReserveBody
		if err := wire.DecodeBody(f, &body); err != nil {
			r.failRun(err)
			return false
		}
		reply, ok := r.req.Host.Reserve()
		rb := wire.ReplyBody{}
		if ok {
			// Measured before any IPC buffer is built: Value and Failure.Value
			// are already-encoded RawMessages that travel verbatim, only the
			// Message string can still grow (six bytes per byte). The bridge
			// bounded the ToolValue itself; this bounds the frame it travels in.
			size := len(reply.Value)
			if reply.Failure != nil {
				size += 6*len(reply.Failure.Message) + len(reply.Failure.Value)
			}
			if size+wire.SkeletonBound > wire.MaxFrame {
				r.failRun(&wire.ProtocolError{Reason: fmt.Sprintf("reply for call %d needs up to %d bytes, over the frame limit", reply.CallID, size)})
				return false
			}
			r.mu.Lock()
			r.open[reply.CallID] = struct{}{}
			r.mu.Unlock()
			rb.OK = true
			if reply.Failure != nil {
				rb.Failure = toWireFailure(reply.Failure)
			} else {
				rb.Value = reply.Value
			}
		}
		if err := r.write(wire.KindReply, f.RequestID, reply.CallID, rb); err != nil {
			r.failRun(err)
			return false
		}
	case wire.KindFinish:
		var body wire.FinishBody
		if err := wire.DecodeBody(f, &body); err != nil {
			r.failRun(err)
			return false
		}
		switch r.transition(f.CallID) {
		case transitionDone:
			r.req.Host.FinishDelivery(f.CallID)
		case transitionClosed:
			r.note(fmt.Sprintf("finish for call %d after it was closed; diagnostics only", f.CallID))
		default:
			r.failRun(&wire.ProtocolError{Reason: fmt.Sprintf("finish for call %d that was never reserved", f.CallID)})
			return false
		}
		if err := r.write(wire.KindFinished, f.RequestID, f.CallID, wire.FinishedBody{}); err != nil {
			r.failRun(err)
			return false
		}
	case wire.KindSettled:
		var body wire.SettledBody
		if err := wire.DecodeBody(f, &body); err != nil {
			r.failRun(err)
			return false
		}
		r.mu.Lock()
		r.settled = true
		r.mu.Unlock()
		r.req.Control.ScriptSettled()
		if err := r.write(wire.KindSettledAck, f.RequestID, 0, wire.SettledAckBody{Stopped: r.req.Control.StopRequested()}); err != nil {
			r.failRun(err)
			return false
		}
	case wire.KindPrint:
		var pb wire.PrintBody
		if err := wire.DecodeBody(f, &pb); err != nil {
			r.failRun(err)
			return false
		}
		if len(pb.Text) > wire.PrintChunk {
			r.failRun(&wire.ProtocolError{Reason: fmt.Sprintf("print chunk of %d bytes over %d", len(pb.Text), wire.PrintChunk)})
			return false
		}
		written, exhausted := r.req.Control.PrintString(pb.Text)
		if err := r.write(wire.KindPrinted, f.RequestID, 0, wire.PrintedBody{Written: written, Exhausted: exhausted}); err != nil {
			r.failRun(err)
			return false
		}
	case wire.KindDone:
		r.acceptDone(f)
		return false
	default:
		r.failRun(&wire.ProtocolError{Reason: fmt.Sprintf("unexpected %s from child", f.Kind)})
		return false
	}
	return true
}

type transitionResult int

const (
	transitionUnknown transitionResult = iota
	transitionDone
	transitionClosed
)

// transition performs the one open→closed step for a reservation and
// reports which state the CallID was in.
func (r *guestRun) transition(callID uint64) transitionResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, done := r.closed[callID]; done {
		return transitionClosed
	}
	if _, open := r.open[callID]; !open {
		return transitionUnknown
	}
	delete(r.open, callID)
	r.closed[callID] = struct{}{}
	return transitionDone
}

func (r *guestRun) isExpected() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.expected
}

func (r *guestRun) hasFailed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failed
}

func (r *guestRun) acceptDone(f wire.Frame) {
	var db wire.DoneBody
	if err := wire.DecodeBody(f, &db); err != nil {
		r.failRun(err)
		return
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(f.Body, &keys); err != nil {
		r.failRun(err)
		return
	}
	for _, k := range []string{"value", "value_omitted", "images", "failure"} {
		if _, ok := keys[k]; !ok {
			r.failRun(&wire.ProtocolError{Reason: "done body lacks " + k})
			return
		}
	}
	// A nil RunOutcome.Value travels as the literal null; only a success
	// that was not omitted may turn null back into a real terminal value.
	value := db.Value
	if bytes.Equal(value, []byte("null")) {
		value = nil
	}
	if r.req.Control.StopRequested() {
		r.note("done arrived after stop; diagnostics only")
		return
	}
	if db.Failure != nil {
		switch db.Failure.Kind {
		case string(FailureInternal):
			r.failRun(errors.New("child reported internal failure: " + db.Failure.Message))
			return
		case string(FailureScript), string(FailureEncoding):
		default:
			r.failRun(&wire.ProtocolError{Reason: "child may only report script, result_encoding or internal"})
			return
		}
		if db.ValueOmitted || value != nil {
			r.failRun(&wire.ProtocolError{Reason: "done with failure carries a value"})
			return
		}
	} else {
		r.mu.Lock()
		settled, openLen := r.settled, len(r.open)
		r.mu.Unlock()
		if !settled || openLen != 0 {
			r.failRun(&wire.ProtocolError{Reason: fmt.Sprintf("success candidate without settled (%v) or with open reservations (%d)", settled, openLen)})
			return
		}
		if len(value) > r.req.Limits.OutputBytes {
			r.failRun(&wire.ProtocolError{Reason: "terminal value over OutputBytes"})
			return
		}
		if db.ValueOmitted && value != nil {
			r.failRun(&wire.ProtocolError{Reason: "done marks the value omitted but carries one"})
			return
		}
		if !db.ValueOmitted && value == nil {
			// JSON null is a legitimate terminal value; a success with no
			// value at all is not (goja always encodes one).
			if len(db.Value) == 0 {
				r.failRun(&wire.ProtocolError{Reason: "success candidate without a value"})
				return
			}
			value = db.Value
		}
	}
	out := RunOutcome{Value: value, ValueOmitted: db.ValueOmitted, Failure: fromWireFailure(db.Failure)}
	for _, ref := range db.Images {
		out.Images = append(out.Images, ImageRef{Token: ref.Token})
	}
	r.mu.Lock()
	r.candidate = &out
	r.expected = true
	r.mu.Unlock()
	if err := r.write(wire.KindExit, 0, 0, wire.ExitBody{}); err != nil {
		r.failRun(err)
	}
}

func (r *guestRun) note(msg string) {
	r.mu.Lock()
	if len(r.diag) < diagKeep {
		r.diag = append(r.diag, msg)
	}
	r.mu.Unlock()
}

// abnormal is the reader/writer/watcher path for a real fault: it
// registers the infrastructure failure with the supervisor first (that
// closes the gates and wakes an owner blocked in Reserve) and only then
// hands the error to the owner, which keeps ownership of settlement.
func (r *guestRun) abnormal(what string, err error) {
	full := fmt.Errorf("%s: %w", what, err)
	r.mu.Lock()
	first := r.readerErr == nil
	if first {
		r.readerErr = full
	}
	r.mu.Unlock()
	if !first {
		return
	}
	r.note("executor fault: " + full.Error())
	if tail := r.guestStderr(); tail != "" {
		full = fmt.Errorf("%w (guest stderr: %s)", full, tail)
	}
	r.req.Control.ExecutorFailed(full)
	r.sendFail(full)
}

// failRun is the owner's own fault path: register the cause and stop
// first, then kill, so no deadline can register before the real cause.
func (r *guestRun) failRun(err error) {
	r.mu.Lock()
	already := r.failed
	r.failed = true
	r.mu.Unlock()
	if already {
		return
	}
	r.note("executor fault: " + err.Error())
	if tail := r.guestStderr(); tail != "" {
		err = fmt.Errorf("%w (guest stderr: %s)", err, tail)
	}
	r.req.Control.ExecutorFailed(err)
	_ = r.g.Kill()
}

// write hands one frame to the writer goroutine and waits for it to be
// fully written, so the owner never races the next request against an
// answer still in flight.
func (r *guestRun) write(kind wire.Kind, requestID, callID uint64, body any) error {
	job := writeJob{kind: kind, requestID: requestID, callID: callID, body: body, done: make(chan error, 1)}
	select {
	case r.wrQ <- job:
	case <-r.finished:
		return errors.New("run finished before write")
	case err := <-r.fail:
		return fmt.Errorf("run failed before write: %w", err)
	}
	return <-job.done
}

func (r *guestRun) writeLoop() {
	for job := range r.wrQ {
		if r.hooks != nil && r.hooks.BeforeWrite != nil {
			r.hooks.BeforeWrite(job.kind)
		}
		r.mu.Lock()
		var w chan struct{}
		if job.requestID != 0 && r.unanswered == job.requestID {
			w = make(chan struct{})
			r.writing = w
		}
		r.mu.Unlock()
		err := r.conn.Send(job.kind, job.requestID, job.callID, job.body)
		r.mu.Lock()
		if w != nil && r.unanswered == job.requestID {
			r.unanswered = 0
			r.writing = nil
			close(w)
		}
		r.mu.Unlock()
		job.done <- err
		if err != nil {
			if !r.isExpected() {
				r.abnormal("write "+string(job.kind), err)
			}
			return
		}
	}
}

func (r *guestRun) sendFail(err error) {
	select {
	case r.fail <- err:
	default:
	}
}

// readLoop parses frames, enforces the single-unanswered-request rule
// and the protocol's phase order, and hands requests to the owner. Every
// wait can be released by closing r.finished, so cleanup can always
// join it. EOF is the normal end only after the owner accepted a done;
// anything else is a fault registered the moment it is seen.
func (r *guestRun) readLoop() {
	defer close(r.readerDone)
	defer func() {
		if r.hooks != nil && r.hooks.AfterReaderDone != nil {
			r.hooks.AfterReaderDone()
		}
	}()
	for {
		f, err := r.conn.Recv()
		if err != nil {
			if !r.isExpected() || !errors.Is(err, io.EOF) {
				r.abnormal("child stream", err)
			}
			return
		}
		r.mu.Lock()
		doneSeen := r.doneSeen
		r.mu.Unlock()
		if doneSeen {
			r.abnormal("frame after done", &wire.ProtocolError{Reason: string(f.Kind)})
			return
		}
		if f.Kind == wire.KindDone {
			r.mu.Lock()
			r.doneSeen = true
			r.mu.Unlock()
			if !r.enqueue(f) {
				return
			}
			continue
		}
		if !isRequest(f.Kind) {
			r.abnormal("unexpected frame from child", &wire.ProtocolError{Reason: string(f.Kind)})
			return
		}
		if !r.admitRequest(f) {
			return
		}
		if !r.enqueue(f) {
			return
		}
	}
}

// admitRequest enforces the request-id order and the single-unanswered-
// request rule, then records the request as unanswered. Every path
// releases r.mu exactly once: the error paths unlock before reporting,
// the wait path unlocks around the wait and re-locks, and the normal
// path updates the shared state under the lock it still holds.
func (r *guestRun) admitRequest(f wire.Frame) bool {
	r.mu.Lock()
	if f.RequestID != r.lastRequestID+1 {
		last := r.lastRequestID
		r.mu.Unlock()
		r.abnormal("request id out of order", &wire.ProtocolError{Reason: fmt.Sprintf("request %d after %d", f.RequestID, last)})
		return false
	}
	for r.unanswered != 0 {
		writing := r.writing
		if writing == nil {
			pending := r.unanswered
			r.mu.Unlock()
			r.abnormal("request before answer was written", &wire.ProtocolError{Reason: fmt.Sprintf("request %d before answer %d", f.RequestID, pending)})
			return false
		}
		r.mu.Unlock()
		select {
		case <-writing:
		case <-r.finished:
			return false
		}
		r.mu.Lock()
		// Hold the lock again: unanswered is 0 when the answer was written,
		// or still set when the writer failed before clearing it — the next
		// iteration reports that without a write in flight.
	}
	r.lastRequestID = f.RequestID
	r.unanswered = f.RequestID
	r.mu.Unlock()
	return true
}

// enqueue hands a frame to the owner; it returns false once the run
// finished and the reader must stop. A run that already finished never
// sees the frame queued, so the owner's cleanup settles its reservation
// as aborted.
func (r *guestRun) enqueue(f wire.Frame) bool {
	select {
	case <-r.finished:
		return false
	default:
	}
	if r.hooks != nil && r.hooks.BeforeEnqueue != nil {
		r.hooks.BeforeEnqueue(f.Kind)
	}
	select {
	case <-r.finished:
		return false
	default:
	}
	select {
	case r.reqQ <- f:
		if r.hooks != nil && r.hooks.AfterEnqueue != nil {
			r.hooks.AfterEnqueue(f.Kind)
		}
		return true
	case <-r.finished:
		return false
	}
}

func isRequest(k wire.Kind) bool {
	switch k {
	case wire.KindSubmit, wire.KindReserve, wire.KindFinish, wire.KindSettled, wire.KindPrint:
		return true
	}
	return false
}

func (r *guestRun) collectStderr() {
	buf := make([]byte, 4096)
	for {
		n, err := r.g.Stderr().Read(buf)
		if n > 0 {
			r.stderrMu.Lock()
			if room := stderrKeep - len(r.stderrTail); room > 0 {
				r.stderrTail = append(r.stderrTail, buf[:min(n, room)]...)
			}
			r.stderrMu.Unlock()
			if r.hooks != nil && r.hooks.AfterStderrRead != nil {
				r.hooks.AfterStderrRead(n)
			}
		}
		if err != nil {
			return
		}
	}
}

// cleanup follows the contract's exit order: release the reader and
// writer waits, wait for the direct child (bounded only when its exit
// was accepted), confirm the whole tree is empty before anything is
// settled — retrying the kill and the wait while the kernel has not
// confirmed it — close our pipe ends so reader and writer finish, join
// every worker, settle each open reservation exactly once as aborted,
// then remove the cgroup leaf, retrying while the removal is refused so
// the live slot stays taken until the directory is gone.
func (r *guestRun) cleanup() {
	close(r.finished)
	if r.hooks != nil && r.hooks.AfterFinished != nil {
		r.hooks.AfterFinished()
	}
	exitTimeout := r.req.Limits.VMExitTimeout
	expected := r.isExpected()
	if expected {
		timer := time.NewTimer(exitTimeout)
		select {
		case <-r.exited:
			timer.Stop()
		case <-timer.C:
			r.failRun(fmt.Errorf("child did not exit within %v after exit was accepted", exitTimeout))
			_ = r.g.Kill()
			<-r.exited
		}
	} else {
		_ = r.g.Kill()
		<-r.exited
	}
	r.mu.Lock()
	waitErr, readerErr := r.waitErr, r.readerErr
	r.mu.Unlock()
	if r.hooks != nil && r.hooks.OnExit != nil {
		r.hooks.OnExit(r.g.Leaf(), waitErr)
	}
	if waitErr != nil {
		r.failRun(fmt.Errorf("guest exit: %w", waitErr))
	}
	if readerErr != nil {
		r.failRun(readerErr)
	}
	for {
		err := r.g.WaitTreeClean(exitTimeout)
		if err == nil {
			break
		}
		r.failRun(fmt.Errorf("guest tree cleanup: %w", err))
		time.Sleep(time.Second)
	}
	_ = r.g.Stdin().Close()
	close(r.wrQ)
	if r.started {
		drain := time.NewTimer(exitTimeout)
		select {
		case <-r.readerDone:
			drain.Stop()
		case <-drain.C:
			_ = r.g.Stdout().Close()
			<-r.readerDone
		}
	}
	r.wg.Wait()
	// A fault the reader saw after the earlier snapshot (a bad frame
	// after an accepted done) still revokes the candidate.
	r.mu.Lock()
	readerErr = r.readerErr
	r.mu.Unlock()
	if readerErr != nil {
		r.failRun(readerErr)
	}

	r.mu.Lock()
	open := make([]uint64, 0, len(r.open))
	for id := range r.open {
		open = append(open, id)
	}
	r.open = map[uint64]struct{}{}
	r.mu.Unlock()
	for _, id := range open {
		r.req.Host.FinishDelivery(id)
		r.note(fmt.Sprintf("delivery %d settled as aborted after guest exit", id))
	}
	// Diagnostics recorded after the cause was selected reach the observer
	// as late_finished events (ExecutorFailed is diagnostics-only then);
	// the stderr tail published here is final because the collector joined.
	if r.hasFailed() {
		if tail := r.guestStderr(); tail != "" {
			r.req.Control.ExecutorFailed(errors.New("guest stderr: " + tail))
		}
		for _, d := range r.diagnostics() {
			r.req.Control.ExecutorFailed(errors.New(d))
		}
	}
	for {
		err := r.g.Close()
		if err == nil {
			return
		}
		r.failRun(fmt.Errorf("remove cgroup leaf: %w", err))
		time.Sleep(time.Second)
	}
}

func (r *guestRun) outcome() RunOutcome {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failed || !r.expected || r.candidate == nil {
		return RunOutcome{}
	}
	return *r.candidate
}

func (r *guestRun) diagnostics() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.diag...)
}

func (r *guestRun) guestStderr() string {
	r.stderrMu.Lock()
	defer r.stderrMu.Unlock()
	return strings.TrimSpace(string(r.stderrTail))
}

func toWireFailure(f *Failure) *wire.Failure {
	if f == nil {
		return nil
	}
	return &wire.Failure{Kind: string(f.Kind), Message: f.Message, Value: f.Value}
}

func fromWireFailure(f *wire.Failure) *Failure {
	if f == nil {
		return nil
	}
	return &Failure{Kind: FailureKind(f.Kind), Message: f.Message, Value: f.Value}
}

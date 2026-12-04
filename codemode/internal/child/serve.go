// Package child is the guest side of the subprocess executor: it runs
// one script in-process through the standard goja backend and reaches
// the host's tools and control surface only through the wire protocol
// over its stdin/stdout. The host process keeps the registry, approvals
// and tool execution; this process only evaluates.
package child

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/dailz1/go-agent/codemode"
	"github.com/dailz1/go-agent/codemode/internal/wire"
)

// Exit codes reported to the host through the child's Wait status.
const (
	ExitOK       = 0
	ExitProtocol = 2
	ExitFault    = 3
)

// Hooks are test barriers the testchild helper installs; production
// serves run with nil. Each hook runs at the named point of the proxy's
// synchronous request/response cycle.
type Hooks struct {
	// BeforeSend runs on the owner before a request of the given kind is
	// sent, after the VM state that produced it is already in place.
	BeforeSend func(kind wire.Kind)
	// BeforeRecv runs after the request was sent and before the proxy
	// blocks on the answer; kind is the expected answer.
	BeforeRecv func(kind wire.Kind)
	// AfterRecv runs after the answer arrived and before the proxy acts
	// on it.
	AfterRecv func(f wire.Frame)
}

// Serve performs one guest execution over the parent's pipes and returns
// the exit code. Every protocol violation, EOF on the parent pipe or
// handshake mismatch ends the execution with a non-zero code; the host
// reads that as the child having died and settles the run on its side.
func Serve(stdin io.Reader, stdout io.Writer, hooks *Hooks) int {
	if hooks == nil {
		hooks = &Hooks{}
	}
	in := bufio.NewReaderSize(stdin, 64<<10)
	first, err := wire.Decode(in)
	if err != nil {
		return ExitProtocol
	}
	if first.Kind != wire.KindHello || first.Seq != 1 {
		return ExitProtocol
	}
	var hello wire.HelloBody
	if err := wire.DecodeBody(first, &hello); err != nil || hello.EngineVersion != wire.EngineVersion {
		return ExitProtocol
	}
	conn := wire.NewConnAfter(readWriter{r: in, w: stdout}, first.Epoch, first.Generation, first.Seq)
	if err := conn.Send(wire.KindReady, 0, 0, wire.ReadyBody{EngineVersion: wire.EngineVersion}); err != nil {
		return ExitProtocol
	}
	init, err := conn.Recv()
	if err != nil || init.Kind != wire.KindInit {
		return ExitProtocol
	}
	var ib wire.InitBody
	if err := wire.DecodeBody(init, &ib); err != nil || ib.Limits.SourceBytes <= 0 || len(ib.Source) > ib.Limits.SourceBytes {
		return ExitProtocol
	}
	if ib.Discovery {
		if len(ib.Tools) != len(ib.SearchCorpus) {
			return ExitProtocol
		}
		names := make(map[string]bool, len(ib.Tools))
		for _, t := range ib.Tools {
			if t.Name == "" || names[t.Name] {
				return ExitProtocol
			}
			names[t.Name] = true
		}
	}
	rpc := &proxyRPC{conn: conn, hooks: hooks, frames: make(chan wire.Frame, 2), disconnected: make(chan struct{})}
	rpc.readerWG.Add(1)
	go rpc.readLoop()
	defer rpc.shutdown(stdin)
	req := codemode.RunRequest{
		Source:     ib.Source,
		Generation: conn.Generation(),
		Tools:      toDescriptors(ib.Tools),
		Host:       &hostProxy{rpc: rpc},
		Limits:     toLimits(ib.Limits),
		Control:    &controlProxy{rpc: rpc},
	}
	exec := codemode.NewGojaExecutor()
	var outcome codemode.RunOutcome
	var runErr error
	if ib.Discovery {
		outcome, runErr = exec.RunGuestWithDiscovery(context.Background(), req, ib.SearchCorpus)
	} else {
		outcome, runErr = exec.Run(context.Background(), req)
	}
	if runErr != nil {
		return ExitFault
	}
	if f := rpc.failure(); f != nil && outcome.Failure == nil {
		outcome.Failure = &codemode.Failure{Kind: codemode.FailureInternal, Message: f.Error()}
	}
	done := wire.DoneBody{
		Value:        outcome.Value,
		ValueOmitted: outcome.ValueOmitted,
		Images:       toWireImages(outcome.Images),
		Failure:      toWireFailure(outcome.Failure),
	}
	if wire.DoneSize(done.Value, done.Images) > wire.MaxFrame {
		// The estimate is inconclusive: measure the real encoding and refuse
		// only a body that truly cannot fit. This is the disclosed deviation
		// from "never build an oversized buffer": the measurement allocation
		// happens inside the guest and is bounded by its cgroup memory, so a
		// runaway payload is OOM-killed (internal) instead of unbounded. The
		// measured body is reused by Send (RawMessage passes through).
		body, err := wire.MarshalBody(done)
		if err != nil {
			return ExitFault
		}
		if len(body) > wire.MaxFrame-wire.SkeletonBound {
			done = wire.DoneBody{Failure: &wire.Failure{Kind: string(codemode.FailureInternal), Message: "terminal payload exceeds the frame limit"}}
		}
	}
	if err := conn.Send(wire.KindDone, 0, 0, done); err != nil {
		return ExitFault
	}
	exit, err := rpc.await()
	if err != nil {
		return ExitFault
	}
	if exit.Kind != wire.KindExit {
		return ExitProtocol
	}
	return ExitOK
}

// proxyRPC serializes the guest's synchronous requests: one outstanding
// request at a time, answered by request_id, on the single owner
// goroutine. A dedicated reader keeps watching the parent pipe while the
// VM runs, so a parent that closes it is noticed even by a script that
// makes no request; EOF or a protocol fault interrupts the VM and marks
// the proxy failed, and the process ends with a fault exit code.
type proxyRPC struct {
	conn         *wire.Conn
	hooks        *Hooks
	frames       chan wire.Frame
	disconnected chan struct{}
	mu           sync.Mutex
	readerWG     sync.WaitGroup
	requestID    uint64
	stopLocal    bool
	interrupt    func()
	exhausted    bool
	failed       error
}

func (p *proxyRPC) call(kind wire.Kind, callID uint64, body any, answer wire.Kind) (wire.Frame, error) {
	if f := p.failure(); f != nil {
		return wire.Frame{}, f
	}
	p.requestID++
	id := p.requestID
	if p.hooks.BeforeSend != nil {
		p.hooks.BeforeSend(kind)
	}
	if err := p.conn.Send(kind, id, callID, body); err != nil {
		return wire.Frame{}, p.fail(err)
	}
	if p.hooks.BeforeRecv != nil {
		p.hooks.BeforeRecv(answer)
	}
	f, err := p.await()
	if err != nil {
		return wire.Frame{}, err
	}
	if p.hooks.AfterRecv != nil {
		p.hooks.AfterRecv(f)
	}
	if f.Kind != answer || f.RequestID != id {
		return wire.Frame{}, p.fail(&wire.ProtocolError{Reason: fmt.Sprintf("expected %s for request %d, got %s/%d", answer, id, f.Kind, f.RequestID)})
	}
	return f, nil
}

// failure returns the recorded infrastructure fault, if any.
func (p *proxyRPC) failure() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.failed
}

// await blocks for the next frame from the parent or for the broken
// pipe, whichever comes first.
func (p *proxyRPC) await() (wire.Frame, error) {
	select {
	case f := <-p.frames:
		return f, nil
	case <-p.disconnected:
		p.mu.Lock()
		defer p.mu.Unlock()
		return wire.Frame{}, p.failed
	}
}

// shutdown ends the reader and joins it with a bound: closing our end of
// the parent pipe and cancelling any pollable read make its blocking
// Recv return; a blocking-mode descriptor cannot be interrupted that way,
// and the process exit that follows Serve in production reclaims it.
func (p *proxyRPC) shutdown(stdin io.Reader) {
	cancellable := false
	if ds, ok := stdin.(interface{ SetReadDeadline(time.Time) error }); ok {
		cancellable = ds.SetReadDeadline(time.Now()) == nil
	}
	if closer, ok := stdin.(io.Closer); ok {
		_ = closer.Close()
	}
	if !cancellable {
		return
	}
	done := make(chan struct{})
	go func() {
		p.readerWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
	}
}

// readLoop is the dedicated parent-pipe reader: it hands frames to the
// owner and turns EOF or a protocol fault into a local stop plus a
// failed proxy the moment it happens.
func (p *proxyRPC) readLoop() {
	defer p.readerWG.Done()
	for {
		f, err := p.conn.Recv()
		if err != nil {
			_ = p.fail(err)
			close(p.disconnected)
			return
		}
		select {
		case p.frames <- f:
		case <-p.disconnected:
			return
		}
	}
}

// fail records the infrastructure fault, stops locally and interrupts
// the VM: the host will kill this process; the proxy never fabricates
// an acknowledgement after a broken pipe.
func (p *proxyRPC) fail(err error) error {
	p.mu.Lock()
	if p.failed == nil {
		p.failed = err
	}
	p.mu.Unlock()
	p.stop(true)
	return err
}

// stop marks the local stop state and fires the registered interrupt
// once. It is only ever entered from a real stop reported by the host
// or from a broken pipe, never from a FailureKind.
func (p *proxyRPC) stop(interrupt bool) {
	p.mu.Lock()
	p.stopLocal = true
	var fn func()
	if interrupt && p.interrupt != nil {
		fn = p.interrupt
		p.interrupt = nil
	}
	p.mu.Unlock()
	if fn != nil {
		fn()
	}
}

type hostProxy struct{ rpc *proxyRPC }

func (h *hostProxy) Submit(name string, args json.RawMessage) (uint64, *codemode.Failure) {
	f, err := h.rpc.call(wire.KindSubmit, 0, wire.SubmitBody{Name: name, Args: args}, wire.KindSubmitted)
	if err != nil {
		return 0, &codemode.Failure{Kind: codemode.FailureInternal, Message: "host proxy: " + err.Error()}
	}
	var sb wire.SubmittedBody
	if err := wire.DecodeBody(f, &sb); err != nil {
		return 0, &codemode.Failure{Kind: codemode.FailureInternal, Message: "host proxy: " + h.rpc.fail(err).Error()}
	}
	if sb.Stopped {
		h.rpc.stop(true)
	}
	if sb.Failure != nil {
		return 0, toCodemodeFailure(sb.Failure)
	}
	return f.CallID, nil
}

func (h *hostProxy) Reserve() (codemode.CallReply, bool) {
	f, err := h.rpc.call(wire.KindReserve, 0, nil, wire.KindReply)
	if err != nil {
		return codemode.CallReply{}, false
	}
	var rb wire.ReplyBody
	if err := wire.DecodeBody(f, &rb); err != nil {
		_ = h.rpc.fail(err)
		return codemode.CallReply{}, false
	}
	if err := wire.ValidateReply(rb); err != nil {
		_ = h.rpc.fail(err)
		return codemode.CallReply{}, false
	}
	if !rb.OK {
		return codemode.CallReply{}, false
	}
	reply := codemode.CallReply{CallID: f.CallID}
	if rb.Failure != nil {
		reply.Failure = toCodemodeFailure(rb.Failure)
		return reply, true
	}
	reply.Value = rb.Value
	return reply, true
}

func (h *hostProxy) FinishDelivery(callID uint64) {
	if _, err := h.rpc.call(wire.KindFinish, callID, nil, wire.KindFinished); err != nil {
		return
	}
}

type controlProxy struct{ rpc *proxyRPC }

func (c *controlProxy) RegisterInterrupt(fn func()) {
	c.rpc.mu.Lock()
	stopped := c.rpc.stopLocal
	if !stopped {
		c.rpc.interrupt = fn
	}
	c.rpc.mu.Unlock()
	if stopped {
		fn()
	}
}

func (c *controlProxy) StopRequested() bool {
	c.rpc.mu.Lock()
	defer c.rpc.mu.Unlock()
	return c.rpc.stopLocal
}

func (c *controlProxy) ScriptSettled() {
	f, err := c.rpc.call(wire.KindSettled, 0, nil, wire.KindSettledAck)
	if err != nil {
		return
	}
	var ack wire.SettledAckBody
	if err := wire.DecodeBody(f, &ack); err != nil {
		_ = c.rpc.fail(err)
		return
	}
	if ack.Stopped {
		c.rpc.stop(true)
	}
}

func (c *controlProxy) PrintString(s string) (int, bool) {
	if c.rpc.exhausted {
		return 0, true
	}
	written := 0
	for len(s) > 0 {
		chunk := s
		if len(chunk) > wire.PrintChunk {
			chunk = cutAtRuneBoundary(chunk, wire.PrintChunk)
		}
		s = s[len(chunk):]
		f, err := c.rpc.call(wire.KindPrint, 0, wire.PrintBody{Text: chunk}, wire.KindPrinted)
		if err != nil {
			return written, true
		}
		var pb wire.PrintedBody
		if err := wire.DecodeBody(f, &pb); err != nil {
			_ = c.rpc.fail(err)
			return written, true
		}
		written += pb.Written
		if pb.Exhausted {
			c.rpc.exhausted = true
			return written, true
		}
	}
	return written, false
}

func (c *controlProxy) ExecutorFailed(err error) {
	if err == nil {
		return
	}
	_ = c.rpc.fail(err)
}

func toDescriptors(tools []wire.ToolDescriptor) []codemode.ToolDescriptor {
	out := make([]codemode.ToolDescriptor, len(tools))
	for i, td := range tools {
		out[i] = codemode.ToolDescriptor{Name: td.Name, Description: td.Description, InputSchema: td.InputSchema}
	}
	return out
}

func toLimits(l wire.Limits) codemode.Limits {
	return codemode.Limits{
		WallClock:          time.Duration(l.WallClock),
		VMExitTimeout:      time.Duration(l.VMExitTimeout),
		HostDrainTimeout:   time.Duration(l.HostDrainTimeout),
		MaxCalls:           l.MaxCalls,
		MaxHostConcurrency: l.MaxHostConcurrency,
		SourceBytes:        l.SourceBytes,
		ArgsBytes:          l.ArgsBytes,
		HostResultBytes:    l.HostResultBytes,
		HostDataBytes:      l.HostDataBytes,
		MaxImages:          l.MaxImages,
		StdoutBytes:        l.StdoutBytes,
		OutputBytes:        l.OutputBytes,
		ProjectionDepth:    l.ProjectionDepth,
		ProjectionElements: l.ProjectionElements,
		GuestSteps:         l.GuestSteps,
		GuestMemoryBytes:   l.GuestMemoryBytes,
	}
}

func toCodemodeFailure(f *wire.Failure) *codemode.Failure {
	return &codemode.Failure{Kind: codemode.FailureKind(f.Kind), Message: f.Message, Value: f.Value}
}

func toWireFailure(f *codemode.Failure) *wire.Failure {
	if f == nil {
		return nil
	}
	return &wire.Failure{Kind: string(f.Kind), Message: f.Message, Value: f.Value}
}

func toWireImages(refs []codemode.ImageRef) []wire.ImageRef {
	out := make([]wire.ImageRef, len(refs))
	for i, r := range refs {
		out[i] = wire.ImageRef{Token: r.Token}
	}
	return out
}

func cutAtRuneBoundary(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }

type readWriter struct {
	r *bufio.Reader
	w io.Writer
}

func (rw readWriter) Read(p []byte) (int, error)  { return rw.r.Read(p) }
func (rw readWriter) Write(p []byte) (int, error) { return rw.w.Write(p) }

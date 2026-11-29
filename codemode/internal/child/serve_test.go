package child

import (
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dailz1/go-agent/codemode/internal/wire"
)

func wireLimits() wire.Limits {
	return wire.Limits{
		WallClock: int64((10 * time.Second)), VMExitTimeout: int64(time.Second), HostDrainTimeout: int64(time.Second),
		MaxCalls: 16, MaxHostConcurrency: 2, SourceBytes: 64 << 10, ArgsBytes: 64 << 10,
		HostResultBytes: 1 << 20, HostDataBytes: 8 << 20, MaxImages: 8, StdoutBytes: 64 << 10,
		OutputBytes: 1 << 20, ProjectionDepth: 32, ProjectionElements: 100000,
	}
}

type parent struct {
	t    *testing.T
	conn *wire.Conn
	code chan int
}

func handshake(t *testing.T, source string, tools []wire.ToolDescriptor, hooks *Hooks) *parent {
	t.Helper()
	hostEnd, childEnd := net.Pipe()
	p := &parent{t: t, code: make(chan int, 1)}
	go func() {
		p.code <- Serve(childEnd, childEnd, hooks)
	}()
	p.conn = wire.NewConn(hostEnd, "epoch-test", "gen-test")
	if err := p.conn.Send(wire.KindHello, 0, 0, wire.HelloBody{EngineVersion: wire.EngineVersion}); err != nil {
		t.Fatal(err)
	}
	if f := p.expect(wire.KindReady); f.Seq != 1 {
		t.Fatalf("ready seq = %d", f.Seq)
	}
	if err := p.conn.Send(wire.KindInit, 0, 0, wire.InitBody{Source: source, Tools: tools, Limits: wireLimits()}); err != nil {
		t.Fatal(err)
	}
	return p
}

func (p *parent) expect(kind wire.Kind) wire.Frame {
	p.t.Helper()
	f, err := p.conn.Recv()
	if err != nil {
		p.t.Fatalf("parent recv %s: %v", kind, err)
	}
	if f.Kind != kind {
		p.t.Fatalf("parent expected %s, got %s (body %s)", kind, f.Kind, f.Body)
	}
	return f
}

func (p *parent) finish(f wire.Frame) {
	p.t.Helper()
	if err := p.conn.Send(wire.KindExit, 0, 0, wire.ExitBody{}); err != nil {
		p.t.Fatal(err)
	}
	select {
	case code := <-p.code:
		if code != ExitOK {
			p.t.Fatalf("child exit code = %d, want %d", code, ExitOK)
		}
	case <-time.After(5 * time.Second):
		p.t.Fatal("child did not exit after exit")
	}
}

func echoTool() wire.ToolDescriptor {
	return wire.ToolDescriptor{Name: "echo", Description: "echoes", InputSchema: json.RawMessage(`{"type":"object"}`)}
}

func toolValue(content string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"value": content, "content": content, "status": "ok"})
	return b
}

func TestServePlainReturn(t *testing.T) {
	p := handshake(t, `return 1 + 1;`, nil, nil)
	set := p.expect(wire.KindSettled)
	if err := p.conn.Send(wire.KindSettledAck, set.RequestID, 0, wire.SettledAckBody{}); err != nil {
		t.Fatal(err)
	}
	done := p.expect(wire.KindDone)
	var db wire.DoneBody
	if err := wire.DecodeBody(done, &db); err != nil {
		t.Fatal(err)
	}
	if string(db.Value) != "2" || db.Failure != nil {
		t.Fatalf("done = %+v", db)
	}
	p.finish(done)
}

func TestServeToolRoundTrip(t *testing.T) {
	p := handshake(t, `const r = await tools["echo"]({a: 1}); return r.value;`, []wire.ToolDescriptor{echoTool()}, nil)
	sub := p.expect(wire.KindSubmit)
	var sb wire.SubmitBody
	if err := wire.DecodeBody(sub, &sb); err != nil || sb.Name != "echo" || string(sb.Args) != `{"a":1}` {
		t.Fatalf("submit = %+v %v", sb, err)
	}
	if err := p.conn.Send(wire.KindSubmitted, sub.RequestID, 5, wire.SubmittedBody{}); err != nil {
		t.Fatal(err)
	}
	res := p.expect(wire.KindReserve)
	if err := p.conn.Send(wire.KindReply, res.RequestID, 5, wire.ReplyBody{OK: true, Value: toolValue("hello")}); err != nil {
		t.Fatal(err)
	}
	set := p.expect(wire.KindSettled)
	if err := p.conn.Send(wire.KindSettledAck, set.RequestID, 0, wire.SettledAckBody{}); err != nil {
		t.Fatal(err)
	}
	fin := p.expect(wire.KindFinish)
	if fin.CallID != 5 {
		t.Fatalf("finish call_id = %d, want 5", fin.CallID)
	}
	if err := p.conn.Send(wire.KindFinished, fin.RequestID, 5, wire.FinishedBody{}); err != nil {
		t.Fatal(err)
	}
	done := p.expect(wire.KindDone)
	var db wire.DoneBody
	if err := wire.DecodeBody(done, &db); err != nil || string(db.Value) != `"hello"` {
		t.Fatalf("done = %+v %v", db, err)
	}
	p.finish(done)
}

// B2 regression at the child: a finishing-phase admission rejection with
// stopped=false must leave the VM alone so the getter still returns 1.
func TestServeGetterRejectionWithoutStopEncodes(t *testing.T) {
	p := handshake(t, `return {get x(){ tools["echo"]({}); return 1; }};`, []wire.ToolDescriptor{echoTool()}, nil)
	set := p.expect(wire.KindSettled)
	if err := p.conn.Send(wire.KindSettledAck, set.RequestID, 0, wire.SettledAckBody{}); err != nil {
		t.Fatal(err)
	}
	sub := p.expect(wire.KindSubmit)
	rej := &wire.Failure{Kind: "internal", Message: "execution no longer accepts calls"}
	if err := p.conn.Send(wire.KindSubmitted, sub.RequestID, 0, wire.SubmittedBody{Failure: rej}); err != nil {
		t.Fatal(err)
	}
	done := p.expect(wire.KindDone)
	var db wire.DoneBody
	if err := wire.DecodeBody(done, &db); err != nil {
		t.Fatal(err)
	}
	if db.Failure != nil || string(db.Value) != `{"x":1}` {
		t.Fatalf("getter must still encode, done = %+v", db)
	}
	p.finish(done)
}

func TestServeToolErrorSingleCopyCatchable(t *testing.T) {
	p := handshake(t, `try { await tools["echo"]({}); return "no"; } catch (e) { return e.kind + ":" + e.result.content; }`, []wire.ToolDescriptor{echoTool()}, nil)
	sub := p.expect(wire.KindSubmit)
	if err := p.conn.Send(wire.KindSubmitted, sub.RequestID, 9, wire.SubmittedBody{}); err != nil {
		t.Fatal(err)
	}
	res := p.expect(wire.KindReserve)
	tv := json.RawMessage(`{"value":null,"content":"boom","status":"error"}`)
	if err := p.conn.Send(wire.KindReply, res.RequestID, 9, wire.ReplyBody{OK: true, Failure: &wire.Failure{Kind: "tool_error", Message: "tool failed", Value: tv}}); err != nil {
		t.Fatal(err)
	}
	set := p.expect(wire.KindSettled)
	if err := p.conn.Send(wire.KindSettledAck, set.RequestID, 0, wire.SettledAckBody{}); err != nil {
		t.Fatal(err)
	}
	fin := p.expect(wire.KindFinish)
	if err := p.conn.Send(wire.KindFinished, fin.RequestID, 9, wire.FinishedBody{}); err != nil {
		t.Fatal(err)
	}
	done := p.expect(wire.KindDone)
	var db wire.DoneBody
	if err := wire.DecodeBody(done, &db); err != nil {
		t.Fatal(err)
	}
	if string(db.Value) != `"tool_error:boom"` {
		t.Fatalf("script must catch the single-copy failure, got %s", db.Value)
	}
	p.finish(done)
}

func TestServeStopInSubmitAnswerEndsRun(t *testing.T) {
	p := handshake(t, `const r = await tools["echo"]({}); while (true) {}`, []wire.ToolDescriptor{echoTool()}, nil)
	sub := p.expect(wire.KindSubmit)
	if err := p.conn.Send(wire.KindSubmitted, sub.RequestID, 0, wire.SubmittedBody{Failure: &wire.Failure{Kind: "internal", Message: "stopped"}, Stopped: true}); err != nil {
		t.Fatal(err)
	}
	done := p.expect(wire.KindDone)
	var db wire.DoneBody
	if err := wire.DecodeBody(done, &db); err != nil {
		t.Fatal(err)
	}
	if db.Failure != nil || (len(db.Value) != 0 && string(db.Value) != "null") {
		t.Fatalf("interrupted run must report an empty outcome, got %+v", db)
	}
	if err := p.conn.Send(wire.KindExit, 0, 0, wire.ExitBody{}); err != nil {
		t.Fatal(err)
	}
	if code := <-p.code; code != ExitOK {
		t.Fatalf("exit code = %d", code)
	}
}

func TestServeHandshakeRejectsEngineMismatch(t *testing.T) {
	hostEnd, childEnd := net.Pipe()
	code := make(chan int, 1)
	go func() { code <- Serve(childEnd, childEnd, nil) }()
	conn := wire.NewConn(hostEnd, "epoch-test", "gen-test")
	if err := conn.Send(wire.KindHello, 0, 0, wire.HelloBody{EngineVersion: "other"}); err != nil {
		t.Fatal(err)
	}
	hostEnd.Close()
	select {
	case c := <-code:
		if c != ExitProtocol {
			t.Fatalf("exit code = %d, want %d", c, ExitProtocol)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("child did not exit")
	}
}

func TestServeParentEOFIsFault(t *testing.T) {
	hostEnd, childEnd := net.Pipe()
	code := make(chan int, 1)
	go func() { code <- Serve(childEnd, childEnd, nil) }()
	hostEnd.Close()
	select {
	case c := <-code:
		if c == ExitOK {
			t.Fatal("EOF before hello must not be a clean exit")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("child did not exit")
	}
}

func TestServePrintChunksAndExhaustion(t *testing.T) {
	long := strings.Repeat("é", 3000)
	p := handshake(t, `console.log(`+strconvQuote(long)+`); return "done";`, nil, nil)
	prints := 0
	var got strings.Builder
	for {
		f, err := p.conn.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if f.Kind == wire.KindSettled {
			if err := p.conn.Send(wire.KindSettledAck, f.RequestID, 0, wire.SettledAckBody{}); err != nil {
				t.Fatal(err)
			}
			break
		}
		if f.Kind != wire.KindPrint {
			t.Fatalf("unexpected %s", f.Kind)
		}
		var pb wire.PrintBody
		if err := wire.DecodeBody(f, &pb); err != nil {
			t.Fatal(err)
		}
		if len(pb.Text) > wire.PrintChunk {
			t.Fatalf("print chunk %d bytes over %d", len(pb.Text), wire.PrintChunk)
		}
		prints++
		got.WriteString(pb.Text)
		if err := p.conn.Send(wire.KindPrinted, f.RequestID, 0, wire.PrintedBody{Written: len(pb.Text)}); err != nil {
			t.Fatal(err)
		}
	}
	if trimmed := strings.TrimSuffix(got.String(), "\n"); trimmed != long || prints < 2 {
		t.Fatalf("stdout chunks = %d, reassembled %q, want %d runes", prints, trimmed, len([]rune(long)))
	}
	done := p.expect(wire.KindDone)
	p.finish(done)
}

func TestServeHooksObserveWaitPoints(t *testing.T) {
	var mu sync.Mutex
	var waited []wire.Kind
	hooks := &Hooks{BeforeRecv: func(k wire.Kind) {
		mu.Lock()
		waited = append(waited, k)
		mu.Unlock()
	}}
	p := handshake(t, `const r = await tools["echo"]({}); return r.value;`, []wire.ToolDescriptor{echoTool()}, hooks)
	sub := p.expect(wire.KindSubmit)
	if err := p.conn.Send(wire.KindSubmitted, sub.RequestID, 1, wire.SubmittedBody{}); err != nil {
		t.Fatal(err)
	}
	res := p.expect(wire.KindReserve)
	if err := p.conn.Send(wire.KindReply, res.RequestID, 1, wire.ReplyBody{OK: true, Value: toolValue("v")}); err != nil {
		t.Fatal(err)
	}
	set := p.expect(wire.KindSettled)
	if err := p.conn.Send(wire.KindSettledAck, set.RequestID, 0, wire.SettledAckBody{}); err != nil {
		t.Fatal(err)
	}
	fin := p.expect(wire.KindFinish)
	if err := p.conn.Send(wire.KindFinished, fin.RequestID, 1, wire.FinishedBody{}); err != nil {
		t.Fatal(err)
	}
	done := p.expect(wire.KindDone)
	p.finish(done)
	mu.Lock()
	defer mu.Unlock()
	want := []wire.Kind{wire.KindSubmitted, wire.KindReply, wire.KindSettledAck, wire.KindFinished}
	if strings.Join(kinds(waited), ",") != strings.Join(kinds(want), ",") {
		t.Fatalf("wait points = %v, want %v", waited, want)
	}
}

func kinds(ks []wire.Kind) []string {
	out := make([]string, len(ks))
	for i, k := range ks {
		out[i] = string(k)
	}
	return out
}

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

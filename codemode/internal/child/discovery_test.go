package child

import (
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/dailz1/go-agent/codemode/internal/wire"
)

func TestServeDiscoveryInit(t *testing.T) {
	echo := echoTool()
	bad := echo
	bad.InputSchema = json.RawMessage(`{"type":"array"}`)
	other := wire.ToolDescriptor{Name: "z�", Description: "find\xff\xfe", InputSchema: echo.InputSchema}
	for _, tc := range []struct {
		name, source, want string
		discovery          bool
		tools              []wire.ToolDescriptor
		corpus             []string
		exit               int
	}{
		{name: "empty", discovery: true, source: `return listTools();`, want: `{"items":[],"nextOffset":null}`},
		{name: "legacy", source: `return typeof searchTools;`, want: `"undefined"`},
		{name: "metadata", discovery: true, tools: []wire.ToolDescriptor{echo, other}, corpus: []string{"echo", "find"},
			source: `return [listTools().items.map(t=>t.name),searchTools("find")[0].description];`, want: `[["echo","z�"],"find��"]`},
		{name: "wrong corpus length", discovery: true, tools: []wire.ToolDescriptor{echo}, exit: ExitProtocol},
		{name: "duplicate names", discovery: true, tools: []wire.ToolDescriptor{echo, echo}, corpus: []string{"x", "y"}, exit: ExitProtocol},
		{name: "empty name", discovery: true, tools: []wire.ToolDescriptor{{InputSchema: echo.InputSchema}}, corpus: []string{"x"}, exit: ExitProtocol},
		{name: "bad schema", discovery: true, tools: []wire.ToolDescriptor{bad}, corpus: []string{"echo"},
			source: `await tools.echo({});`, exit: ExitFault},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hostEnd, childEnd := net.Pipe()
			defer hostEnd.Close()
			_ = hostEnd.SetDeadline(time.Now().Add(5 * time.Second))
			code := make(chan int, 1)
			go func() {
				defer childEnd.Close()
				code <- Serve(childEnd, childEnd, nil)
			}()
			p := &parent{t: t, conn: wire.NewConn(hostEnd, "epoch", "gen"), code: code}
			if err := p.conn.Send(wire.KindHello, 0, 0, wire.HelloBody{EngineVersion: wire.EngineVersion}); err != nil {
				t.Fatal(err)
			}
			p.expect(wire.KindReady)
			if err := p.conn.Send(wire.KindInit, 0, 0, wire.InitBody{
				Source: tc.source, Tools: tc.tools, Limits: wireLimits(), Discovery: tc.discovery, SearchCorpus: tc.corpus,
			}); err != nil {
				t.Fatal(err)
			}
			if tc.exit != ExitOK {
				if f, err := p.conn.Recv(); err == nil {
					t.Fatalf("unexpected frame before failure: %s", f.Kind)
				}
				if got := <-code; got != tc.exit {
					t.Fatalf("exit = %d, want %d", got, tc.exit)
				}
				return
			}
			set := p.expect(wire.KindSettled)
			if err := p.conn.Send(wire.KindSettledAck, set.RequestID, 0, wire.SettledAckBody{}); err != nil {
				t.Fatal(err)
			}
			done := p.expect(wire.KindDone)
			var result wire.DoneBody
			if err := wire.DecodeBody(done, &result); err != nil || result.Failure != nil || string(result.Value) != tc.want {
				t.Fatalf("done = %+v, want %q: %v", result, tc.want, err)
			}
			p.finish(done)
		})
	}
}

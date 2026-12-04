package codemode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dailz1/go-agent/codemode/internal/wire"
	"github.com/dailz1/go-agent/tool"
)

func TestDiscoveryRankingAcrossVMs(t *testing.T) {
	var f struct {
		Tools   []tool.ToolInfo
		Queries []struct {
			Query string
			Limit int
			Want  []string
		}
	}
	raw, err := os.ReadFile("testdata/discovery_rank.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	src := tool.NewRegistry()
	for _, info := range f.Tools {
		src.MustRegister(&backgroundHost{info: info})
	}
	q, err := json.Marshal(f.Queries)
	if err != nil {
		t.Fatal(err)
	}
	code := fmt.Sprintf(`return %s.map(q => searchTools(q.Query,q.Limit).map(x => x.name));`, q)
	opts := []Option{WithToolFilter("alpha", "lookup", "zeta")}
	cfg := Config{DescriptionBudget: 1980}
	m := discoveryFixture(t, src, cfg, opts...)
	if !strings.Contains(m.ToolInfo().Description, "0 listed, 3 omitted") {
		t.Fatal("reference ranking must be over omitted tools")
	}
	sub := discoveryFixture(t, src, cfg, append(opts, WithExecutor(&SubprocessExecutor{}))...)
	res := runScript(t, m.owned, code)
	if res.IsError() {
		t.Fatal(res.Content)
	}
	req := RunRequest{Source: code, Generation: sub.CatalogVersion(), Tools: sub.owned.gen.tools, Limits: Limits{
		SourceBytes: 65536, OutputBytes: 65536, ProjectionDepth: 32, ProjectionElements: 10000,
	}}
	body := subprocessInit(req, DefaultGuestMemory, true, sub.owned.gen.searchCorpus)
	hello, init := captureDiscoveryInit(t, req.Generation, body)
	guest := replayDiscoveryInit(t, req.Generation, hello, init)
	for _, tc := range []struct{ name, value string }{{"goja", res.Content}, {"guest", guest}} {
		var ranking [][]string
		if err := json.Unmarshal([]byte(tc.value), &ranking); err != nil || len(ranking) != len(f.Queries) {
			t.Fatalf("%s: ranking %s: %v", tc.name, tc.value, err)
		}
		for i, query := range f.Queries {
			if !slices.Equal(ranking[i], query.Want) {
				t.Errorf("%s query %q: got %v, want %v", tc.name, query.Query, ranking[i], query.Want)
			}
		}
	}
}

func captureDiscoveryInit(t *testing.T, gen string, body wire.InitBody) (hello, init []byte) {
	t.Helper()
	if err := wire.PreflightInit(body); err != nil {
		t.Fatal(err)
	}
	host, child := net.Pipe()
	defer host.Close()
	defer child.Close()
	deadline := time.Now().Add(5 * time.Second)
	_ = host.SetDeadline(deadline)
	_ = child.SetDeadline(deadline)
	run := guestRun{conn: wire.NewConn(host, "issue38", gen)}
	handshaken := make(chan error, 1)
	go func() { handshaken <- run.handshake(body) }()
	var first, second bytes.Buffer
	if f, err := wire.Decode(io.TeeReader(child, &first)); err != nil || f.Kind != wire.KindHello {
		t.Fatalf("hello: %v, %v", f, err)
	}
	conn := wire.NewConn(child, "issue38", gen)
	if err := conn.Send(wire.KindReady, 0, 0, wire.ReadyBody{EngineVersion: wire.EngineVersion}); err != nil {
		t.Fatal(err)
	}
	if f, err := wire.Decode(io.TeeReader(child, &second)); err != nil || f.Kind != wire.KindInit {
		t.Fatalf("init: %v, %v", f, err)
	}
	if err := <-handshaken; err != nil {
		t.Fatal(err)
	}
	return first.Bytes(), second.Bytes()
}

func replayDiscoveryInit(t *testing.T, gen string, hello, init []byte) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestIssue38GuestHelper$")
	cmd.Env = append(os.Environ(), "CODEMODE_ISSUE38_GUEST=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	if _, err := stdin.Write(hello); err != nil {
		t.Fatal(err)
	}
	if f, err := wire.Decode(stdout); err != nil || f.Kind != wire.KindReady {
		t.Fatalf("ready: %v, %v", f, err)
	}
	if _, err := stdin.Write(init); err != nil {
		t.Fatal(err)
	}
	// Advance the parent's send state past the two replayed frames and its
	// receive state past the ready frame; subsequent messages are live.
	stream := streamRW{r: stdout, w: stdin}
	conn := wire.NewConnAfter(stream, "issue38", gen, 1)
	set, err := conn.Recv()
	if err != nil || set.Kind != wire.KindSettled {
		t.Fatalf("expected settled without submit: %v, %v", set, err)
	}
	ack := wire.Frame{Version: wire.Version, Epoch: "issue38", Generation: gen, Seq: 3, Kind: wire.KindSettledAck, RequestID: set.RequestID, Body: json.RawMessage(`{}`)}
	if err := wire.Encode(stdin, ack); err != nil {
		t.Fatal(err)
	}
	done, err := conn.Recv()
	var db wire.DoneBody
	if err != nil || done.Kind != wire.KindDone || wire.DecodeBody(done, &db) != nil || db.Failure != nil {
		t.Fatalf("done: %v, %v", done, err)
	}
	exit := wire.Frame{Version: wire.Version, Epoch: "issue38", Generation: gen, Seq: 4, Kind: wire.KindExit, Body: json.RawMessage(`{}`)}
	if err := wire.Encode(stdin, exit); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	return string(db.Value)
}

func TestDiscoveryOldReadySendsNoInit(t *testing.T) {
	synctest.Test(t, testDiscoveryOldReadySendsNoInit)
}

func testDiscoveryOldReadySendsNoInit(t *testing.T) {
	host, child := net.Pipe()
	defer host.Close()
	defer child.Close()
	guest := &oldReadyGuest{Conn: host, killed: make(chan struct{}), exited: make(chan struct{}), reclaim: make(chan struct{}), reclaimed: make(chan struct{})}
	control := &oldReadyControl{}
	readerStarted, loopStarted := false, false
	r := &guestRun{
		req: RunRequest{Control: control, Limits: Limits{VMExitTimeout: time.Second}},
		g:   guest, conn: wire.NewConn(host, "issue38", "gen-1"),
		finished: make(chan struct{}), exited: make(chan struct{}), fail: make(chan error, 3),
		reqQ: make(chan wire.Frame, 2), wrQ: make(chan writeJob, 2), readerDone: make(chan struct{}),
		hooks: &subprocessTestHooks{
			BeforeConsume:   func(int, bool) { loopStarted = true },
			AfterReaderDone: func() { readerStarted = true },
		},
	}
	result := make(chan RunOutcome, 1)
	go func() {
		result <- r.runOwner(wire.InitBody{Discovery: true})
	}()
	if _, err := wire.Decode(child); err != nil {
		t.Fatal(err)
	}
	// Encode rejects old versions itself, so emit a length-prefixed v1 ready.
	ready := fmt.Sprintf(`{"version":1,"epoch":"issue38","generation":"gen-1","seq":1,"kind":"ready","request_id":0,"call_id":0,"body":{"engine_version":%q}}`, wire.EngineVersion)
	n := len(ready)
	if _, err := child.Write(append([]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}, ready...)); err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
	if len(result) != 0 || r.started || loopStarted || readerStarted {
		t.Fatal("failed handshake returned before exit or started the protocol loop")
	}
	select {
	case <-guest.killed:
	default:
		t.Fatal("owner did not request guest termination")
	}
	if len(control.faults) == 0 || !strings.Contains(control.faults[0].Error(), "version 1, expected 2") {
		t.Fatalf("handshake faults: %v", control.faults)
	}
	close(guest.exited)
	synctest.Wait()
	if len(result) != 0 || len(guest.reclaimed) != 0 || !guest.treeClean {
		t.Fatal("owner did not await final reclamation after guest exit")
	}
	close(guest.reclaim)
	<-result
	if _, err := wire.Decode(child); err != io.EOF {
		t.Fatalf("expected no init and EOF, got %v", err)
	}
	select {
	case <-guest.reclaimed:
	default:
		t.Fatal("owner returned before reclaim completed")
	}
}

type oldReadyControl struct {
	nopControl
	faults []error
}

func (c *oldReadyControl) ExecutorFailed(err error) { c.faults = append(c.faults, err) }

type oldReadyGuest struct {
	net.Conn
	killed, exited, reclaim, reclaimed chan struct{}
	killOnce                           sync.Once
	treeClean                          bool
}

func (g *oldReadyGuest) Stdin() io.WriteCloser   { return g.Conn }
func (g *oldReadyGuest) Stdout() io.ReadCloser   { return g.Conn }
func (g *oldReadyGuest) Stderr() io.Reader       { return strings.NewReader("") }
func (g *oldReadyGuest) Exited() <-chan struct{} { return g.exited }
func (g *oldReadyGuest) WaitErr() error          { return nil }
func (g *oldReadyGuest) PID() int                { return 1 }
func (g *oldReadyGuest) Leaf() string            { return "old-ready" }
func (g *oldReadyGuest) Kill() error {
	g.killOnce.Do(func() { close(g.killed) })
	return nil
}
func (g *oldReadyGuest) WaitTreeClean(time.Duration) error {
	g.treeClean = true
	return nil
}
func (g *oldReadyGuest) Close() error {
	<-g.reclaim
	close(g.reclaimed)
	return g.Conn.Close()
}

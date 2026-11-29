package codemode

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

type fakeHost struct {
	replies chan CallReply
	nextID  uint64
}

func (h *fakeHost) Submit(string, json.RawMessage) (uint64, *Failure) {
	h.nextID++
	return h.nextID, nil
}

func (h *fakeHost) Reserve() (CallReply, bool) {
	reply, ok := <-h.replies
	return reply, ok
}

func (h *fakeHost) FinishDelivery(uint64) {}

type nopControl struct{}

func (nopControl) RegisterInterrupt(func())       {}
func (nopControl) StopRequested() bool            { return false }
func (nopControl) ScriptSettled()                 {}
func (nopControl) PrintString(string) (int, bool) { return 0, false }
func (nopControl) ExecutorFailed(error)           {}

func fakeLimits() Limits {
	return Limits{
		SourceBytes: 64 << 10, ArgsBytes: 64 << 10, HostResultBytes: 1 << 20,
		HostDataBytes: 8 << 20, MaxImages: 8, StdoutBytes: 64 << 10,
		OutputBytes: 1 << 20, ProjectionDepth: 32, ProjectionElements: 100000,
	}
}

func TestGojaLayerAwait(t *testing.T) {
	exec := NewGojaExecutor()
	host := &fakeHost{replies: make(chan CallReply, 8)}
	req := RunRequest{
		Source:     `const r = await tools["t"]({}); return r.value + 1;`,
		Generation: "g1",
		Tools:      []ToolDescriptor{{Name: "t"}},
		Host:       host,
		Limits:     fakeLimits(),
		Control:    nopControl{},
	}
	done := make(chan RunOutcome, 1)
	go func() {
		out, err := exec.Run(context.Background(), req)
		if err != nil {
			t.Errorf("run error: %v", err)
		}
		done <- out
	}()
	time.Sleep(100 * time.Millisecond)
	tv, _ := json.Marshal(ToolValue{Value: json.RawMessage("41")})
	host.replies <- CallReply{CallID: 1, Value: tv}
	select {
	case out := <-done:
		if out.Failure != nil {
			t.Fatalf("unexpected failure: %s", out.Failure.Message)
		}
		if string(out.Value) != "42" {
			t.Fatalf("want 42, got %s", out.Value)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("run did not settle")
	}
}

func TestGojaLayerSyncReturn(t *testing.T) {
	exec := NewGojaExecutor()
	host := &fakeHost{replies: make(chan CallReply, 8)}
	req := RunRequest{
		Source:     `return "sync";`,
		Generation: "g1",
		Tools:      []ToolDescriptor{{Name: "t"}},
		Host:       host,
		Limits:     fakeLimits(),
		Control:    nopControl{},
	}
	done := make(chan RunOutcome, 1)
	go func() {
		out, _ := exec.Run(context.Background(), req)
		done <- out
	}()
	select {
	case out := <-done:
		if out.Failure != nil {
			t.Fatalf("unexpected failure: %s", out.Failure.Message)
		}
		if string(out.Value) != `"sync"` {
			t.Fatalf("want \"sync\", got %s", out.Value)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("sync run did not settle")
	}
}

func TestGojaLayerSyncThrow(t *testing.T) {
	exec := NewGojaExecutor()
	host := &fakeHost{replies: make(chan CallReply, 8)}
	req := RunRequest{
		Source:     `throw new Error("early")`,
		Generation: "g1",
		Tools:      []ToolDescriptor{{Name: "t"}},
		Host:       host,
		Limits:     fakeLimits(),
		Control:    nopControl{},
	}
	done := make(chan RunOutcome, 1)
	go func() {
		out, _ := exec.Run(context.Background(), req)
		done <- out
	}()
	select {
	case out := <-done:
		if out.Failure == nil || out.Failure.Kind != FailureScript {
			t.Fatalf("want script failure, got %+v", out)
		}
		if out.Failure.Message != "Error: early" {
			t.Logf("note: message %q", out.Failure.Message)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("sync throw did not settle")
	}
}

func TestGojaRenderAPIIncludesPurpose(t *testing.T) {
	exec := NewGojaExecutor()
	tools := []ToolDescriptor{
		{Name: "listIssues", Description: "lists issues for a project", InputSchema: json.RawMessage(`{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"]}`)},
		{Name: "applyTag", InputSchema: json.RawMessage(`{"type":"object","properties":{"a":{"type":"string"}},"required":["a"]}`)},
	}
	docs, err := exec.RenderAPI(tools)
	if err != nil {
		t.Fatalf("render api: %v", err)
	}
	if !strings.Contains(docs.Declarations, "// lists issues for a project\ntools[\"listIssues\"](args: { \"n\": number; }): Promise<ToolValue>") {
		t.Fatalf("declarations missing purpose line: %q", docs.Declarations)
	}
	if !strings.Contains(docs.Declarations, "// \"applyTag\"\n") {
		t.Fatalf("empty description must fall back to the quoted name: %q", docs.Declarations)
	}
	if !strings.Contains(docs.Instructions, "Business tools live on the frozen \"tools\" object") {
		t.Fatalf("instructions must keep the goja entry guidance: %q", docs.Instructions)
	}
	if !strings.Contains(docs.Instructions, "Declaration notes:") || !strings.Contains(docs.Instructions, "integer") {
		t.Fatalf("integer note must still reach instructions: %q", docs.Instructions)
	}
	if len(docs.Diagnostics) != 0 {
		t.Fatalf("clean schemas must not produce diagnostics: %v", docs.Diagnostics)
	}
	for _, n := range docs.Notes {
		if strings.Contains(n, "lists issues") || strings.Contains(n, "applyTag") {
			t.Fatalf("purpose must not leak into notes: %q", n)
		}
	}
}

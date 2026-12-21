package main

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestPTYKilledRoundRestartRefusesAtOnce kills the example in the middle
// of a round, restarts it over the same directories and checks that the
// restarted session reaches its prompt, refuses the first prompt with the
// recovering text at once (a run refused at its claim has no finishing
// work to wait for), and leaves with the pending duty reported.
func TestPTYKilledRoundRestartRefusesAtOnce(t *testing.T) {
	entered := make(chan struct{})
	gate := make(chan struct{})
	model := newScriptedModel(map[string][]modelStep{
		"write slowly": {{calls: []modelCall{{ID: "c1", Name: "edit_file", Args: `{"path":"a.txt","content":"slow"}`}}, entered: entered, gate: gate}},
	})
	server := httptest.NewServer(model)
	t.Cleanup(server.Close)
	settings := ptySettings(t, 0)
	first := startPTY(t, settings, terminalEnv(server)...)
	t.Cleanup(func() { keepTranscript(t, "killed-restart-first", first) })
	first.expect(t, "> ")
	first.line(t, "write slowly")
	select {
	case <-entered:
	case <-time.After(ptyBound):
		t.Fatal("the model was never asked")
	}
	if err := first.cmd.Process.Kill(); err != nil {
		t.Fatalf("kill the example: %v", err)
	}
	close(gate)
	if code := first.waitBounded(t, ptyBound); code == 0 {
		t.Fatal("a killed example left with 0")
	}

	second := startPTY(t, settings, terminalEnv(server)...)
	t.Cleanup(func() { keepTranscript(t, "killed-restart-second", second) })
	second.expect(t, "> ")
	started := time.Now()
	round := second.round(t, "write a.txt")
	if !strings.Contains(round, "the session recovers; run Recover and settle its decisions first") {
		t.Fatalf("the restarted session did not refuse the prompt with the recovering text:\n%s", round)
	}
	if took := time.Since(started); took > 30*time.Second {
		t.Fatalf("the refusal took %v: a run refused at its claim must not wait for the savepoint", took)
	}
	second.line(t, "/quit")
	code := second.waitBounded(t, ptyBound)
	if code != 1 || !strings.Contains(drain(second), "the session still owns work and did not close") {
		t.Fatalf("the restarted example left with %d, want 1 with the pending duty reported:\n%s", code, second.transcript())
	}
}

// drain reads what the terminal still shows after the example left.
func drain(p *ptyTerminal) string {
	var out strings.Builder
	for chunk := range p.chunks {
		out.WriteString(chunk)
	}
	return out.String()
}

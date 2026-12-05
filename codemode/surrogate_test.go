package codemode

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/dop251/goja"
)

type replyHost struct {
	submitted []json.RawMessage
	pending   []uint64
}

func (h *replyHost) Submit(_ string, args json.RawMessage) (uint64, *Failure) {
	h.submitted = append(h.submitted, args)
	id := uint64(len(h.submitted))
	h.pending = append(h.pending, id)
	return id, nil
}

func (h *replyHost) Reserve() (CallReply, bool) {
	if len(h.pending) == 0 {
		return CallReply{}, false
	}
	id := h.pending[0]
	h.pending = h.pending[1:]
	return CallReply{CallID: id, Value: json.RawMessage(`{"value":"ok"}`)}, true
}

func (h *replyHost) FinishDelivery(uint64) {}

type recordingControl struct {
	nopControl
	chunks []string
}

func (c *recordingControl) PrintString(s string) (int, bool) {
	c.chunks = append(c.chunks, s)
	return len(s), false
}

func flatFixture(t *testing.T, rt *goja.Runtime, expr string) goja.Value {
	t.Helper()
	v, err := rt.RunString(expr)
	if err != nil {
		t.Fatalf("%s: %v", expr, err)
	}
	if !isFlatString(v) {
		t.Fatalf("%s: fixture must be a flat string, got %T", expr, v)
	}
	return v
}

func TestConsoleLoneSurrogateReplaced(t *testing.T) {
	rt := goja.New()
	flat := flatFixture(t, rt, `["𐐀".repeat(510), "\uD800X\uDC00TAIL"].join("")`)
	rope, err := rt.RunString(`(() => { let h = "head ".repeat(10); return h + "\uD800𐐀\uDC00TAIL"; })()`)
	if err != nil {
		t.Fatal(err)
	}
	if !isConcatString(rope.(goja.String)) {
		t.Fatalf("fixture must be a rope, got %T", rope)
	}
	cases := []struct {
		name string
		v    goja.Value
		want string
	}{
		{"flat", flat, strings.Repeat("𐐀", 510) + "\uFFFDX\uFFFDTAIL"},
		{"rope", rope, strings.Repeat("head ", 10) + "\uFFFD𐐀\uFFFDTAIL"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			control := &recordingControl{}
			writeConsoleString(control, c.v)
			var got strings.Builder
			for _, chunk := range control.chunks {
				if !utf8.ValidString(chunk) {
					t.Fatalf("chunk is not valid UTF-8: %q", chunk)
				}
				if len(chunk) > 2048 {
					t.Fatalf("chunk is %d bytes, want at most 2048", len(chunk))
				}
				got.WriteString(chunk)
			}
			if got.String() != c.want {
				t.Fatalf("console output %q, want %q", got.String(), c.want)
			}
		})
	}
	flatCtl := &recordingControl{}
	writeConsoleString(flatCtl, flat)
	if len(flatCtl.chunks) != 2 {
		t.Fatalf("518 runes must cross the 512-rune flush: %d chunks", len(flatCtl.chunks))
	}
}

func TestConsoleLoneSurrogateStdoutBudget(t *testing.T) {
	rt := goja.New()
	v := flatFixture(t, rt, `"A\uD800B"`)
	cases := []struct {
		budget int
		want   string
	}{
		{3, "A"},
		{5, "A\uFFFDB"},
	}
	for _, c := range cases {
		control := &executionControl{e: &execution{limits: Limits{StdoutBytes: c.budget}}}
		writeConsoleString(control, v)
		if got := string(control.e.stdoutBuf); got != c.want || !utf8.ValidString(got) {
			t.Fatalf("budget %d: stdout %q, want %q", c.budget, got, c.want)
		}
	}
}

func TestToolArgsLoneSurrogateRejected(t *testing.T) {
	rt := goja.New()
	flatFixture(t, rt, `"A\uD800B"`)
	host := &replyHost{}
	limits := fakeLimits()
	out, err := NewGojaExecutor().Run(context.Background(), RunRequest{
		Source: `
			const s = "A\uD800B";
			try { await tools["t"]({content: s, tail: "after"}); return null; }
			catch (e) { return {kind: e.kind, message: e.message}; }
		`,
		Generation: "g1",
		Tools:      []ToolDescriptor{{Name: "t"}},
		Host:       host,
		Limits:     limits,
		Control:    nopControl{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Failure != nil {
		t.Fatalf("unexpected failure: %+v", out.Failure)
	}
	var caught struct{ Kind, Message string }
	if err := json.Unmarshal(out.Value, &caught); err != nil {
		t.Fatalf("outcome %s: %v", out.Value, err)
	}
	if caught.Kind != "args_invalid" || caught.Message != "argument string contains an unpaired surrogate; call toWellFormed() if replacement is intended" {
		t.Fatalf("caught %+v", caught)
	}
	if len(host.submitted) != 0 {
		t.Fatalf("host received %d submissions: %s", len(host.submitted), host.submitted[0])
	}
}

func TestToolArgsLiteralReplacementCharWithinBudget(t *testing.T) {
	rt := goja.New()
	flatFixture(t, rt, `"A\uFFFDB"`)
	want := `{"content":"A` + "\uFFFD" + `B","tail":"after"}`
	cases := []struct {
		name      string
		argsBytes int
		submit    bool
	}{
		{"exact", len(want), true},
		{"one short", len(want) - 1, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			host := &replyHost{}
			limits := fakeLimits()
			limits.ArgsBytes = c.argsBytes
			source := `
				const s = "A\uFFFDB";
				try { await tools["t"]({content: s, tail: "after"}); return "done"; }
				catch (e) { return "rejected:" + e.kind + ":" + e.message; }
			`
			out, err := NewGojaExecutor().Run(context.Background(), RunRequest{
				Source: source, Generation: "g1",
				Tools: []ToolDescriptor{{Name: "t"}},
				Host:  host, Limits: limits, Control: nopControl{},
			})
			if err != nil || out.Failure != nil {
				t.Fatalf("run: %v %+v", err, out.Failure)
			}
			if c.submit {
				if string(out.Value) != `"done"` || len(host.submitted) != 1 || string(host.submitted[0]) != want {
					t.Fatalf("value %s, submitted %q (want %q)", out.Value, host.submitted, want)
				}
				return
			}
			wantRejected := fmt.Sprintf(`"rejected:args_invalid:tool \"t\" arguments are not one JSON object within %d bytes"`, c.argsBytes)
			if string(out.Value) != wantRejected || len(host.submitted) != 0 {
				t.Fatalf("value %s, want %s; submitted %q", out.Value, wantRejected, host.submitted)
			}
		})
	}
}

func TestReturnValueLoneSurrogateReplaced(t *testing.T) {
	rt := goja.New()
	flatFixture(t, rt, `"A\uD800B"`)
	const want = `"A` + "\uFFFD" + `B"`
	if len(want) != 7 {
		t.Fatalf("expected JSON must be 7 bytes, got %d", len(want))
	}
	cases := []struct {
		name      string
		output    int
		omitted   bool
		wantValue string
	}{
		{"exact", outputMarkerReserve + 7, false, want},
		{"no room for closing quote", outputMarkerReserve + 6, true, ""},
		{"no room for replacement", outputMarkerReserve + 4, true, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			limits := fakeLimits()
			limits.OutputBytes = c.output
			out, err := NewGojaExecutor().Run(context.Background(), RunRequest{
				Source:     `return "A\uD800B";`,
				Generation: "g1",
				Host:       &replyHost{},
				Limits:     limits,
				Control:    nopControl{},
			})
			if err != nil || out.Failure != nil {
				t.Fatalf("run: %v %+v", err, out.Failure)
			}
			if out.ValueOmitted != c.omitted || string(out.Value) != c.wantValue {
				t.Fatalf("budget %d: omitted=%v value=%q", c.output, out.ValueOmitted, out.Value)
			}
			if !c.omitted && !json.Valid(out.Value) {
				t.Fatalf("budget %d: invalid JSON %q", c.output, out.Value)
			}
		})
	}
}

func TestEncoderLoneSurrogatePolicy(t *testing.T) {
	rt := goja.New()
	rope, err := rt.RunString(`(() => { let h = "head ".repeat(10); return h + "\uD800𐐀\uDC00\n\"TAIL"; })()`)
	if err != nil {
		t.Fatal(err)
	}
	if !isConcatString(rope.(goja.String)) {
		t.Fatalf("fixture must be a rope, got %T", rope)
	}
	replace := newBoundedEncoder(rt, 32, 100000, 1<<20, replaceUnpairedSurrogates)
	raw, ferr := replace.encode(rope)
	if ferr != nil || !json.Valid(raw) {
		t.Fatalf("replace mode: %s %v", raw, ferr)
	}
	var got string
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("replace mode: %v", err)
	}
	if want := strings.Repeat("head ", 10) + "\uFFFD𐐀\uFFFD\n\"TAIL"; got != want {
		t.Fatalf("replace mode: %q, want %q", got, want)
	}
	reject := newBoundedEncoder(rt, 32, 100000, 1<<20, rejectUnpairedSurrogates)
	raw, ferr = reject.encode(rope)
	if raw != nil || ferr == nil || ferr.Kind != FailureEncoding || !strings.Contains(ferr.Message, "toWellFormed()") {
		t.Fatalf("reject mode: %s %+v", raw, ferr)
	}
}

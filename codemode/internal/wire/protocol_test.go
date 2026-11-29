package wire

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
)

func defaultLimits() Limits {
	return Limits{HostResultBytes: 1 << 20, ArgsBytes: 64 << 10, OutputBytes: 1 << 20, MaxImages: 8}
}

func frameForTest(seq uint64, kind Kind, body string) Frame {
	return Frame{Version: Version, Epoch: "e", Generation: "g", Seq: seq, Kind: kind, Body: json.RawMessage(body)}
}

func TestFrameRoundTrip(t *testing.T) {
	cases := []struct {
		kind Kind
		body string
	}{
		{KindHello, `{"engine_version":"x"}`},
		{KindSubmitted, `{"failure":null,"stopped":false}`},
		{KindReply, `{"ok":true,"value":{"value":null,"content":"hi","status":"ok"},"failure":null}`},
		{KindReply, `{"ok":true,"failure":{"kind":"tool_error","message":"m","value":{"content":"c"}}}`},
		{KindReply, `{"ok":false,"failure":null}`},
		{KindDone, `{"value":null,"value_omitted":false,"images":[{"ref":"img-1"}],"failure":null}`},
		{KindFinish, `{}`},
	}
	for _, tc := range cases {
		var buf bytes.Buffer
		f := frameForTest(7, tc.kind, tc.body)
		f.RequestID, f.CallID = 3, 11
		if err := Encode(&buf, f); err != nil {
			t.Fatalf("encode %s: %v", tc.kind, err)
		}
		got, err := Decode(&buf)
		if err != nil {
			t.Fatalf("decode %s: %v", tc.kind, err)
		}
		if got.Kind != tc.kind || got.Seq != 7 || got.RequestID != 3 || got.CallID != 11 || got.Epoch != "e" || got.Generation != "g" {
			t.Fatalf("envelope mismatch: %+v", got)
		}
		if string(got.Body) != tc.body {
			t.Fatalf("body changed on the wire:\n got %s\nwant %s", got.Body, tc.body)
		}
	}
}

func TestEncodeEmbedsRawMessageVerbatim(t *testing.T) {
	var buf bytes.Buffer
	body := json.RawMessage(`{"text":"a\u0001b\"c"}`)
	if err := Encode(&buf, frameForTest(1, KindPrint, string(body))); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `,"body":{"text":"a\u0001b\"c"}}`) {
		t.Fatalf("RawMessage must be embedded verbatim, got %s", buf.String())
	}
	if strings.Contains(buf.String(), `\\u0001`) {
		t.Fatalf("raw JSON was re-escaped: %s", buf.String())
	}
}

// F1: the guest encodes "<", ">" and "&" verbatim; the wire must not
// turn them into six-byte escapes, or the terminal value grows on the
// way to the host and the OutputBytes check disagrees with the guest's.
func TestEncodeKeepsHTMLCharactersVerbatim(t *testing.T) {
	var buf bytes.Buffer
	body := json.RawMessage(`{"text":"<a>&amp;</a>"}`)
	if err := Encode(&buf, frameForTest(1, KindPrint, string(body))); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), `\u003c`) || strings.Contains(buf.String(), `\u003e`) || strings.Contains(buf.String(), `\u0026`) {
		t.Fatalf("HTML characters were escaped on the wire: %s", buf.String())
	}
	got, err := Decode(&buf)
	if err != nil || string(got.Body) != string(body) {
		t.Fatalf("body changed: %s (%v)", got.Body, err)
	}
	raw, err := MarshalBody(map[string]string{"k": "<&>"})
	if err != nil || string(raw) != `{"k":"<&>"}` {
		t.Fatalf("MarshalBody escaped HTML: %s (%v)", raw, err)
	}
}

func TestEncodeRejectsOversizedBeforeWriting(t *testing.T) {
	var buf bytes.Buffer
	big := json.RawMessage(`{"text":"` + strings.Repeat("x", MaxFrame) + `"}`)
	err := Encode(&buf, frameForTest(1, KindPrint, string(big)))
	if !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("want ErrFrameTooLarge, got %v", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("nothing may be written for an oversized frame, wrote %d bytes", buf.Len())
	}
}

func TestDecodeRejects(t *testing.T) {
	raw := func(jsonText string) []byte {
		data := []byte(jsonText)
		out := make([]byte, 4, 4+len(data))
		out[0] = byte(len(data) >> 24)
		out[1] = byte(len(data) >> 16)
		out[2] = byte(len(data) >> 8)
		out[3] = byte(len(data))
		return append(out, data...)
	}
	valid := func(body string) []byte {
		var buf bytes.Buffer
		_ = Encode(&buf, frameForTest(1, KindPrint, body))
		return buf.Bytes()
	}
	const envelope = `{"version":1,"epoch":"e","generation":"g","seq":%d,"kind":"%s","request_id":0,"call_id":0,"body":%s}`
	cases := []struct {
		name string
		in   []byte
		want string
	}{
		{"giant length before allocation", []byte{0xFF, 0xFF, 0xFF, 0xFF}, "frame exceeds"},
		{"duplicate key top level", valid(`{"text":"a","text":"b"}`), "duplicate JSON key"},
		{"duplicate key nested", valid(`{"text":"a","x":{"k":1,"k":2}}`), "duplicate JSON key"},
		{"duplicate key in array element", valid(`{"text":"a","x":[{"k":1},{"k":2,"k":3}]}`), "duplicate JSON key"},
		{"null body", raw(fmt.Sprintf(envelope, 1, "print", `null`)), "missing or invalid body"},
		{"unknown envelope field", raw(`{"version":1,"epoch":"e","generation":"g","seq":1,"kind":"print","request_id":0,"call_id":0,"extra":true,"body":{}}`), "malformed frame"},
	}
	for _, tc := range cases {
		_, err := Decode(bytes.NewReader(tc.in))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: want error containing %q, got %v", tc.name, tc.want, err)
		}
	}
	for _, tc := range []struct {
		name, frame, want string
	}{
		{"unknown envelope field", `{"version":1,"epoch":"e","generation":"g","seq":1,"kind":"print","request_id":0,"call_id":0,"extra":true,"body":{}}`, "malformed frame"},
		{"wrong version", `{"version":2,"epoch":"e","generation":"g","seq":1,"kind":"print","request_id":0,"call_id":0,"body":{}}`, "version 2"},
		{"unknown kind", `{"version":1,"epoch":"e","generation":"g","seq":1,"kind":"bogus","request_id":0,"call_id":0,"body":{}}`, "unknown kind"},
		{"zero seq", `{"version":1,"epoch":"e","generation":"g","seq":0,"kind":"print","request_id":0,"call_id":0,"body":{}}`, "seq must start at 1"},
		{"trailing data", `{"version":1,"epoch":"e","generation":"g","seq":1,"kind":"print","request_id":0,"call_id":0,"body":{}}{}`, "trailing data"},
	} {
		if _, err := Decode(bytes.NewReader(raw(tc.frame))); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: want error containing %q, got %v", tc.name, tc.want, err)
		}
	}
	full := valid(`{"text":"a"}`)
	if _, err := Decode(bytes.NewReader(full[:len(full)-3])); !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		t.Fatalf("half frame must surface as EOF, got %v", err)
	}
}

func TestDecodeBodyIsStrict(t *testing.T) {
	f := frameForTest(1, KindPrinted, `{"written":3,"exhausted":false,"extra":true}`)
	var pb PrintedBody
	if err := DecodeBody(f, &pb); err == nil {
		t.Fatal("unknown body field must be rejected")
	}
	f.Body = json.RawMessage(`{"written":3,"exhausted":false}`)
	if err := DecodeBody(f, &pb); err != nil || pb.Written != 3 || pb.Exhausted {
		t.Fatalf("valid body: %v %+v", err, pb)
	}
}

func TestConnSeqAndBinding(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	type received struct {
		f   Frame
		err error
	}
	child := make(chan received, 2)
	go func() {
		cb := NewConn(b, "epoch-1", "gen-1")
		f, err := cb.Recv()
		child <- received{f, err}
		f, err = cb.Recv()
		child <- received{f, err}
	}()
	ca := NewConn(a, "epoch-1", "gen-1")
	if err := ca.Send(KindHello, 1, 0, HelloBody{EngineVersion: EngineVersion}); err != nil {
		t.Fatal(err)
	}
	got := <-child
	if got.err != nil || got.f.Kind != KindHello || got.f.Seq != 1 {
		t.Fatalf("recv hello: %v %+v", got.err, got.f)
	}
	var hb HelloBody
	if err := DecodeBody(got.f, &hb); err != nil || hb.EngineVersion != EngineVersion {
		t.Fatalf("hello body: %v %+v", err, hb)
	}
	gap := Frame{Version: Version, Epoch: "epoch-1", Generation: "gen-1", Seq: 3, Kind: KindExit, Body: json.RawMessage(`{}`)}
	if err := Encode(a, gap); err != nil {
		t.Fatal(err)
	}
	got = <-child
	if got.err == nil || !strings.Contains(got.err.Error(), "seq 3, expected 2") {
		t.Fatalf("seq gap must be rejected, got %v", got.err)
	}

	x, y := net.Pipe()
	defer x.Close()
	defer y.Close()
	mismatch := make(chan error, 1)
	go func() {
		cy := NewConn(y, "epoch-2", "gen-1")
		_, err := cy.Recv()
		mismatch <- err
	}()
	_ = Encode(x, Frame{Version: Version, Epoch: "epoch-1", Generation: "gen-1", Seq: 1, Kind: KindExit, Body: json.RawMessage(`{}`)})
	if err := <-mismatch; err == nil || !strings.Contains(err.Error(), "epoch/generation mismatch") {
		t.Fatalf("epoch mismatch must be rejected, got %v", err)
	}
}

func TestValidateReply(t *testing.T) {
	cases := []struct {
		name string
		body ReplyBody
		ok   bool
	}{
		{"failure with single copy", ReplyBody{OK: true, Failure: &Failure{Kind: "tool_error", Message: "m", Value: json.RawMessage(`{"content":"c"}`)}}, true},
		{"failure with second copy", ReplyBody{OK: true, Value: json.RawMessage(`{"content":"c"}`), Failure: &Failure{Kind: "tool_error", Message: "m", Value: json.RawMessage(`{"content":"c"}`)}}, false},
		{"ok false empty", ReplyBody{}, true},
		{"ok false with failure", ReplyBody{Failure: &Failure{Kind: "x"}}, false},
		{"success with value", ReplyBody{OK: true, Value: json.RawMessage(`null`)}, true},
		{"success without value", ReplyBody{OK: true}, false},
	}
	for _, tc := range cases {
		err := ValidateReply(tc.body)
		if tc.ok && err != nil {
			t.Fatalf("%s: unexpected error %v", tc.name, err)
		}
		if !tc.ok && err == nil {
			t.Fatalf("%s: must be rejected", tc.name)
		}
	}
}

func TestPreflightDefaults(t *testing.T) {
	if err := Preflight(defaultLimits(), []string{"applyTag", "listIssues"}); err != nil {
		t.Fatalf("default budgets must pass: %v", err)
	}
	// Worst legal tool_error (1 MiB of U+0001 Content) under the
	// single-copy reply bound: 1024 + 12H + 128*(I+1) + 6*512.
	if reply := SkeletonBound + 12*(1<<20) + 128*(8+1) + 6*maxDiagnostic; reply != 12588160 {
		t.Fatalf("reply bound arithmetic changed: %d", reply)
	}
	// 1024 + 6O + 6*512.
	if done := SkeletonBound + 6*(1<<20) + 6*maxDiagnostic; done != 6295552 {
		t.Fatalf("done base bound arithmetic changed: %d", done)
	}
}

func TestPreflightRejects(t *testing.T) {
	big := defaultLimits()
	big.HostResultBytes = 2 << 20
	if err := Preflight(big, nil); err == nil || !strings.Contains(err.Error(), "reply needs up to") {
		t.Fatalf("2 MiB results cannot fit a 16 MiB frame, got %v", err)
	}
	// E_submit=1024, Q(name)=6n+2, A=64 KiB: n=2,730,495 fits, n+1 does not.
	bound := strings.Repeat("n", 2730495)
	if err := Preflight(defaultLimits(), []string{bound}); err != nil {
		t.Fatalf("name at the bound must pass: %v", err)
	}
	if err := Preflight(defaultLimits(), []string{bound + "n"}); err == nil || !strings.Contains(err.Error(), "submit for tool") {
		t.Fatalf("name one byte over the bound must fail, got %v", err)
	}
	over := defaultLimits()
	over.HostResultBytes = int(^uint(0) >> 1)
	if err := Preflight(over, nil); err == nil {
		t.Fatal("overflowing arithmetic must not pass silently")
	}
	neg := defaultLimits()
	neg.OutputBytes = -1
	if err := Preflight(neg, nil); err == nil {
		t.Fatal("negative limits must not pass silently")
	}
}

func TestMarshalBody(t *testing.T) {
	if got, _ := MarshalBody(nil); string(got) != "{}" {
		t.Fatalf("nil body must encode as {}, got %s", got)
	}
	if got, _ := MarshalBody(json.RawMessage(nil)); string(got) != "{}" {
		t.Fatalf("empty raw body must encode as {}, got %s", got)
	}
	if _, err := MarshalBody(json.RawMessage(`{not json`)); err == nil {
		t.Fatal("invalid raw JSON must be rejected")
	}
	got, err := MarshalBody(FinishBody{})
	if err != nil || string(got) != "{}" {
		t.Fatalf("empty struct body: %v %s", err, got)
	}
}

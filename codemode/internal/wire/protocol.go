// Package wire defines the subprocess executor's IPC protocol: the
// length-prefixed JSON frames exchanged over the two dedicated pipes
// between the host process and one guest process, the strict validation
// both sides apply to every frame, and the pre-flight size checks the
// host runs before it sends any script. It is stdlib-only and imported
// by both the parent-side executor and the child, so it never imports
// codemode: the ToolDescriptor, Limits, Failure and ImageRef mirrors
// reproduce the parent types' JSON keys (Go field names, no tags).
package wire

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
)

// Version is the protocol version both sides must report; it changes
// whenever a message or its behavior changes incompatibly.
const Version uint32 = 2

// EngineVersion names the pinned interpreter build. Parent and child
// must report exactly this string.
const EngineVersion = "github.com/dop251/goja@v0.0.0-20261110204830-f493a2b600d6"

// MaxFrame is the largest JSON frame (the 4-byte length prefix is not
// counted) either side will encode or decode.
const MaxFrame = 16 << 20

// SkeletonBound bounds the fully populated envelope plus field names,
// punctuation and fixed-size identifiers of any standard message.
const SkeletonBound = 1024

// maxDiagnostic is the longest Failure.Message the bridge produces; the
// pre-flight arithmetic budgets six bytes per character for escaping.
const maxDiagnostic = 512

// Kind names one message type.
type Kind string

const (
	KindHello      Kind = "hello"
	KindReady      Kind = "ready"
	KindInit       Kind = "init"
	KindSubmit     Kind = "submit"
	KindSubmitted  Kind = "submitted"
	KindReserve    Kind = "reserve"
	KindReply      Kind = "reply"
	KindFinish     Kind = "finish"
	KindFinished   Kind = "finished"
	KindSettled    Kind = "settled"
	KindSettledAck Kind = "settled_ack"
	KindPrint      Kind = "print"
	KindPrinted    Kind = "printed"
	KindDone       Kind = "done"
	KindExit       Kind = "exit"
)

var kinds = map[Kind]struct{}{
	KindHello: {}, KindReady: {}, KindInit: {}, KindSubmit: {}, KindSubmitted: {},
	KindReserve: {}, KindReply: {}, KindFinish: {}, KindFinished: {}, KindSettled: {},
	KindSettledAck: {}, KindPrint: {}, KindPrinted: {}, KindDone: {}, KindExit: {},
}

// Frame is the envelope every message travels in. Epoch is a random
// 128-bit identifier the parent mints per Run; Generation is the catalog
// version the wrapper was started with; Seq counts frames per direction
// from 1 without gaps. RequestID correlates a synchronous request with
// its answer; CallID only ever carries an ID the real Host returned.
type Frame struct {
	Version    uint32          `json:"version"`
	Epoch      string          `json:"epoch"`
	Generation string          `json:"generation"`
	Seq        uint64          `json:"seq"`
	Kind       Kind            `json:"kind"`
	RequestID  uint64          `json:"request_id"`
	CallID     uint64          `json:"call_id"`
	Body       json.RawMessage `json:"body"`
}

type HelloBody struct {
	EngineVersion string `json:"engine_version"`
}

type ReadyBody struct {
	EngineVersion string `json:"engine_version"`
}

// ToolDescriptor mirrors codemode.ToolDescriptor on the wire.
type ToolDescriptor struct {
	Name        string          `json:"Name"`
	Description string          `json:"Description"`
	InputSchema json.RawMessage `json:"InputSchema"`
}

// Limits mirrors codemode.Limits; durations travel as nanoseconds.
type Limits struct {
	WallClock          int64  `json:"WallClock"`
	VMExitTimeout      int64  `json:"VMExitTimeout"`
	HostDrainTimeout   int64  `json:"HostDrainTimeout"`
	MaxCalls           int    `json:"MaxCalls"`
	MaxHostConcurrency int    `json:"MaxHostConcurrency"`
	SourceBytes        int    `json:"SourceBytes"`
	ArgsBytes          int    `json:"ArgsBytes"`
	HostResultBytes    int    `json:"HostResultBytes"`
	HostDataBytes      int    `json:"HostDataBytes"`
	MaxImages          int    `json:"MaxImages"`
	StdoutBytes        int    `json:"StdoutBytes"`
	OutputBytes        int    `json:"OutputBytes"`
	ProjectionDepth    int    `json:"ProjectionDepth"`
	ProjectionElements int    `json:"ProjectionElements"`
	GuestSteps         uint64 `json:"GuestSteps"`
	GuestMemoryBytes   uint64 `json:"GuestMemoryBytes"`
}

type InitBody struct {
	Source       string           `json:"source"`
	Tools        []ToolDescriptor `json:"tools"`
	Limits       Limits           `json:"limits"`
	Discovery    bool             `json:"discovery,omitempty"`
	SearchCorpus []string         `json:"search_corpus,omitempty"`
}

type SubmitBody struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

// SubmittedBody answers a submit. Failure is null on admission, when the
// envelope's CallID carries the real Host's ID. Stopped is the parent's
// real stop state read after the real Submit ran: the only signal the
// child may turn into a local interrupt, never the FailureKind.
type SubmittedBody struct {
	Failure *Failure `json:"failure"`
	Stopped bool     `json:"stopped"`
}

// ReplyBody answers a reserve. OK=false means no reservation. OK=true
// carries either a success value or a failure; a failure carries exactly
// one copy of the ToolValue in Failure.Value and no top-level Value.
type ReplyBody struct {
	OK      bool            `json:"ok"`
	Value   json.RawMessage `json:"value,omitempty"`
	Failure *Failure        `json:"failure"`
}

type FinishBody struct{}
type FinishedBody struct{}
type SettledBody struct{}
type ReserveBody struct{}

type SettledAckBody struct {
	Stopped bool `json:"stopped"`
}

// PrintChunk is the largest UTF-8 chunk a print request may carry.
const PrintChunk = 2048

// MaxImageToken bounds the length of an image ref token the host accepts
// (bridge tokens are well below it); refs are validated against it.
const MaxImageToken = 64

// DoneSize is a cheap, conservative estimate of a done body's encoded
// size: the value at six bytes per input byte (control characters
// escape), each ref token likewise. An estimate within MaxFrame proves
// the body fits; a larger one is inconclusive (the body may still fit)
// and the caller must measure the real encoding instead of refusing.
func DoneSize(value json.RawMessage, refs []ImageRef) int {
	n := SkeletonBound + 6*len(value)
	for _, ref := range refs {
		n += 12 + 6*len(ref.Token)
	}
	return n
}

type PrintBody struct {
	Text string `json:"text"`
}

type PrintedBody struct {
	Written   int  `json:"written"`
	Exhausted bool `json:"exhausted"`
}

// DoneBody is the child's candidate RunOutcome; Failure.Kind may only be
// script, result_encoding or internal.
type DoneBody struct {
	Value        json.RawMessage `json:"value"`
	ValueOmitted bool            `json:"value_omitted"`
	Images       []ImageRef      `json:"images"`
	Failure      *Failure        `json:"failure"`
}

type ExitBody struct{}

// Failure mirrors codemode.Failure; Value, when set, is the canonical
// ToolValue JSON of the failed tool result (the only copy on the wire).
type Failure struct {
	Kind    string          `json:"kind"`
	Message string          `json:"message"`
	Value   json.RawMessage `json:"value,omitempty"`
}

// ImageRef mirrors codemode.ImageRef: an opaque token into the parent's
// image table.
type ImageRef struct {
	Token string `json:"ref"`
}

// ProtocolError reports a frame or ordering violation; either side ends
// the execution when it sees one.
type ProtocolError struct {
	Reason string
	Err    error
}

func (e *ProtocolError) Error() string { return "codemode wire: " + e.Reason }
func (e *ProtocolError) Unwrap() error { return e.Err }

// ErrFrameTooLarge is returned before any buffer is allocated for an
// oversized frame, and by Encode when a message cannot fit.
var ErrFrameTooLarge = errors.New("codemode wire: frame exceeds MaxFrame")

// Conn is one direction-pair over a byte stream. Send assigns Seq and
// writes the whole frame under one lock; Recv reads exactly one frame and
// validates version, epoch, generation, kind, Seq continuity, unknown
// fields and duplicate keys before returning it.
type Conn struct {
	r          *bufio.Reader
	w          io.Writer
	mu         sync.Mutex
	epoch      string
	generation string
	sendSeq    uint64
	recvSeq    uint64
}

// NewConn wraps a stream bound to one epoch and generation.
func NewConn(rw io.ReadWriter, epoch, generation string) *Conn {
	return NewConnAfter(rw, epoch, generation, 0)
}

// NewConnAfter wraps a stream whose first recvSeq frames were already
// consumed by a raw handshake (the child reads hello before it knows
// the binding); the next frame must carry Seq recvSeq+1.
func NewConnAfter(rw io.ReadWriter, epoch, generation string, recvSeq uint64) *Conn {
	return &Conn{r: bufio.NewReaderSize(rw, 64<<10), w: rw, epoch: epoch, generation: generation, recvSeq: recvSeq}
}

// Epoch returns the binding epoch.
func (c *Conn) Epoch() string { return c.epoch }

// Generation returns the binding generation.
func (c *Conn) Generation() string { return c.generation }

// Send encodes body (a JSON value, json.RawMessage or nil for "{}"),
// stamps the envelope with the next Seq and writes it atomically.
func (c *Conn) Send(kind Kind, requestID, callID uint64, body any) error {
	raw, err := MarshalBody(body)
	if err != nil {
		return &ProtocolError{Reason: "encode body", Err: err}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sendSeq++
	f := Frame{Version: Version, Epoch: c.epoch, Generation: c.generation, Seq: c.sendSeq, Kind: kind, RequestID: requestID, CallID: callID, Body: raw}
	return Encode(c.w, f)
}

// Recv reads and validates the next frame. The caller binds the Conn
// only after the handshake, so every frame must already match.
func (c *Conn) Recv() (Frame, error) {
	f, err := Decode(c.r)
	if err != nil {
		return Frame{}, err
	}
	if f.Epoch != c.epoch || f.Generation != c.generation {
		return Frame{}, &ProtocolError{Reason: fmt.Sprintf("epoch/generation mismatch (%q/%q)", f.Epoch, f.Generation)}
	}
	if f.Seq != c.recvSeq+1 {
		return Frame{}, &ProtocolError{Reason: fmt.Sprintf("seq %d, expected %d", f.Seq, c.recvSeq+1)}
	}
	c.recvSeq = f.Seq
	return f, nil
}

// encodeJSON marshals v with HTML escaping disabled and no trailing
// newline: a RawMessage must travel exactly as its producer encoded it,
// otherwise the guest's terminal value grows on the wire (every "<", ">"
// and "&" would become a six-byte escape) and the host's OutputBytes
// check disagrees with the guest's.
func encodeJSON(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return json.RawMessage(bytes.TrimRight(buf.Bytes(), "\n")), nil
}

// MarshalBody encodes a body value; nil and empty raw messages become
// "{}" and json.RawMessage passes through as the raw JSON value.
func MarshalBody(body any) (json.RawMessage, error) {
	switch b := body.(type) {
	case nil:
		return json.RawMessage(`{}`), nil
	case json.RawMessage:
		if len(b) == 0 {
			return json.RawMessage(`{}`), nil
		}
		if !json.Valid(b) {
			return nil, errors.New("body is not valid JSON")
		}
		return b, nil
	default:
		return encodeJSON(body)
	}
}

// Encode writes one frame: a 4-byte big-endian length followed by the
// JSON envelope with Body embedded verbatim. The frame is marshalled
// into a bounded buffer first; a message that cannot fit MaxFrame fails
// with ErrFrameTooLarge and nothing is written.
func Encode(w io.Writer, f Frame) error {
	if len(f.Body) == 0 {
		f.Body = json.RawMessage(`{}`)
	}
	// The envelope adds at most a few hundred bytes; refusing here keeps
	// the marshal bounded and never allocates a second full-size buffer.
	if len(f.Body)+SkeletonBound > MaxFrame {
		return ErrFrameTooLarge
	}
	data, err := encodeJSON(f)
	if err != nil {
		return &ProtocolError{Reason: "encode envelope", Err: err}
	}
	if len(data) > MaxFrame {
		return ErrFrameTooLarge
	}
	var prefix [4]byte
	binary.BigEndian.PutUint32(prefix[:], uint32(len(data)))
	if _, err := w.Write(prefix[:]); err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

// Decode reads one frame: the length is checked against MaxFrame before
// the buffer is allocated; the JSON is then validated for duplicate keys,
// unknown fields, a known kind and a positive Seq.
func Decode(r io.Reader) (Frame, error) {
	var prefix [4]byte
	if _, err := io.ReadFull(r, prefix[:]); err != nil {
		return Frame{}, err
	}
	n := binary.BigEndian.Uint32(prefix[:])
	if n > MaxFrame {
		return Frame{}, ErrFrameTooLarge
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return Frame{}, err
	}
	if err := rejectDuplicateKeys(buf); err != nil {
		return Frame{}, &ProtocolError{Reason: "duplicate JSON key", Err: err}
	}
	dec := json.NewDecoder(bytes.NewReader(buf))
	dec.DisallowUnknownFields()
	var f Frame
	if err := dec.Decode(&f); err != nil {
		return Frame{}, &ProtocolError{Reason: "malformed frame", Err: err}
	}
	if dec.More() {
		return Frame{}, &ProtocolError{Reason: "trailing data after frame"}
	}
	if f.Version != Version {
		return Frame{}, &ProtocolError{Reason: fmt.Sprintf("version %d, expected %d", f.Version, Version)}
	}
	if _, ok := kinds[f.Kind]; !ok {
		return Frame{}, &ProtocolError{Reason: fmt.Sprintf("unknown kind %q", f.Kind)}
	}
	if f.Seq == 0 {
		return Frame{}, &ProtocolError{Reason: "seq must start at 1"}
	}
	if len(f.Body) == 0 || !json.Valid(f.Body) || bytes.Equal(f.Body, []byte("null")) {
		return Frame{}, &ProtocolError{Reason: "missing or invalid body"}
	}
	return f, nil
}

// DecodeBody strictly decodes a frame body into dst.
func DecodeBody(f Frame, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(f.Body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return &ProtocolError{Reason: fmt.Sprintf("malformed %s body", f.Kind), Err: err}
	}
	if dec.More() {
		return &ProtocolError{Reason: fmt.Sprintf("trailing data in %s body", f.Kind)}
	}
	return nil
}

// ValidateReply enforces the single-copy failure rule: a reply with a
// failure carries no top-level value; ok=false carries nothing at all;
// a success reply carries a value (possibly the literal null).
func ValidateReply(b ReplyBody) error {
	switch {
	case b.Failure != nil && len(b.Value) != 0:
		return &ProtocolError{Reason: "reply carries both failure and top-level value"}
	case !b.OK && (b.Failure != nil || len(b.Value) != 0):
		return &ProtocolError{Reason: "reply with ok=false carries payload"}
	case b.OK && b.Failure == nil && len(b.Value) == 0:
		return &ProtocolError{Reason: "success reply without value"}
	}
	return nil
}

// rejectDuplicateKeys walks the JSON with the streaming decoder and
// reports the first object that names a key twice. Inside an object the
// token order is key, value, key, value; a value may itself open a
// nested container, so the per-container state is a stack.
func rejectDuplicateKeys(raw []byte) error {
	type container struct {
		object    bool
		expectKey bool
		seen      map[string]struct{}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	var stack []container
	afterValue := func() {
		if n := len(stack); n > 0 && stack[n-1].object {
			stack[n-1].expectKey = true
		}
	}
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case json.Delim:
			switch t {
			case '{':
				stack = append(stack, container{object: true, expectKey: true, seen: map[string]struct{}{}})
			case '[':
				stack = append(stack, container{})
			default:
				if len(stack) == 0 {
					return errors.New("unbalanced container")
				}
				stack = stack[:len(stack)-1]
				afterValue()
			}
		case string:
			if n := len(stack); n > 0 && stack[n-1].object && stack[n-1].expectKey {
				top := &stack[n-1]
				if _, dup := top.seen[t]; dup {
					return fmt.Errorf("duplicate key %q", t)
				}
				top.seen[t] = struct{}{}
				top.expectKey = false
				continue
			}
			afterValue()
		default:
			afterValue()
		}
	}
}

// Preflight verifies, with overflow-safe arithmetic, that the largest
// legal reply, every legal submit and the done base payload fit within
// MaxFrame for the resolved limits and this generation's tool names. It
// runs before init is sent; a failure means the backend is configured
// incompatibly and no script starts.
func Preflight(l Limits, toolNames []string) error {
	F := int64(MaxFrame)
	H, A, O, I := int64(l.HostResultBytes), int64(l.ArgsBytes), int64(l.OutputBytes), int64(l.MaxImages)
	if err := fits("reply", add(SkeletonBound, mul(12, H), mul(128, add(I, 1)), mul(6, maxDiagnostic)), F); err != nil {
		return err
	}
	for _, name := range toolNames {
		q := add(mul(6, int64(len(name))), 2)
		if err := fits("submit for tool "+strconv.Quote(name), add(SkeletonBound, q, mul(6, A)), F); err != nil {
			return err
		}
	}
	return fits("done base payload", add(SkeletonBound, mul(6, O), mul(6, maxDiagnostic)), F)
}

// overflowSafe arithmetic: a negative or wrapping result surfaces as
// "does not fit" instead of a silent pass.
func mul(a, b int64) int64 {
	if a == 0 || b == 0 {
		return 0
	}
	if a < 0 || b < 0 || a > mathMaxInt64/b {
		return -1
	}
	return a * b
}

func add(terms ...int64) int64 {
	var sum int64
	for _, t := range terms {
		if t < 0 || (sum > 0 && t > mathMaxInt64-sum) {
			return -1
		}
		sum += t
	}
	return sum
}

const mathMaxInt64 = int64(^uint64(0) >> 1)

func fits(what string, size, limit int64) error {
	if size < 0 || size > limit {
		return fmt.Errorf("codemode wire: %s needs up to %d bytes, over the %d-byte frame limit", what, size, limit)
	}
	return nil
}

// PreflightInit bounds the init frame before it is marshalled: source,
// every tool's name, description and schema and the limits skeleton each
// expand to at most six bytes per input byte. It lets the caller refuse
// an oversized init without first building the full JSON buffer.
func PreflightInit(body InitBody) error {
	size := initTextSize(SkeletonBound, 0, int64(len(body.Source)))
	for _, t := range body.Tools {
		size = initTextSize(size, 256, int64(len(t.Name)), int64(len(t.Description)), int64(len(t.InputSchema)))
		if size < 0 {
			break
		}
	}
	if body.Discovery {
		size = add(size, 40)
		for _, text := range body.SearchCorpus {
			size = initTextSize(size, 4, int64(len(text)))
			if size < 0 {
				break
			}
		}
	}
	return fits("init", size, int64(MaxFrame))
}

// initTextSize adds a record's fixed cost and the escaped size of its strings.
func initTextSize(total, overhead int64, lengths ...int64) int64 {
	total = add(total, overhead)
	for _, length := range lengths {
		total = add(total, mul(6, length))
	}
	return total
}

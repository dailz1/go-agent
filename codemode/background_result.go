package codemode

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/dailz1/go-agent/tool"
)

const (
	backgroundMetadataReserve = 2 << 10
	runningStdoutLimit        = 16 << 10
)

type runFailure struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

type runCleanup struct {
	VMExited   bool `json:"vm_exited"`
	Host       int  `json:"host_outstanding"`
	Deliveries int  `json:"deliveries_in_flight"`
	Complete   bool `json:"complete"`
}

func (r *runRecord) cleanupLocked() runCleanup {
	if e := r.execution; e != nil {
		return runCleanup{e.vmExited, e.hostOutstanding, e.deliveriesInFlight, r.realExit}
	}
	return runCleanup{VMExited: true, Complete: true}
}

type terminalPayload struct {
	value           json.RawMessage
	images          []tool.Image
	resultOmitted   bool
	imagesOmitted   int
	stdout          string
	stdoutBase      int
	stdoutTruncated bool
}

type observationEnvelope struct {
	Status             string          `json:"status"`
	RunID              string          `json:"run_id"`
	Generation         string          `json:"generation"`
	Elapsed            int64           `json:"elapsed_ms"`
	ApprovalWait       int64           `json:"approval_wait_ms"`
	Remaining          int64           `json:"remaining_ms"`
	Stdout             string          `json:"stdout"`
	From               int             `json:"stdout_from"`
	To                 int             `json:"stdout_to"`
	More               bool            `json:"stdout_more"`
	Truncated          bool            `json:"stdout_truncated"`
	Next               string          `json:"next,omitempty"`
	Stopping           bool            `json:"stopping,omitempty"`
	Finishing          bool            `json:"finishing,omitempty"`
	Result             json.RawMessage `json:"result,omitempty"`
	ResultOmitted      bool            `json:"result_omitted,omitempty"`
	ImagesOmitted      int             `json:"images_omitted,omitempty"`
	Error              *runFailure     `json:"error,omitempty"`
	Cleanup            *runCleanup     `json:"cleanup,omitempty"`
	ExpiresIn          *int64          `json:"expires_in_ms,omitempty"`
	HardFault          bool            `json:"hard_fault,omitempty"`
	HardErrorDelivered bool            `json:"hard_error_delivered,omitempty"`
}

func jsonReply(v any, images []tool.Image, failed bool) *tool.ToolResult {
	b, err := json.Marshal(v)
	if err != nil {
		// All input reaching this encoder is fixed metadata, or a terminal
		// value validated by freezePayload.
		return tool.NewErrorResult("codemode could not encode observation: %v", err)
	}
	res := &tool.ToolResult{Content: string(b), Images: images}
	if failed {
		res.Status = tool.ResultError
	}
	return res
}

// jsonStringPrefix measures the default encoding/json string escaping
// without first encoding unbounded input. The budget excludes quotes.
func jsonStringPrefix(s string, budget int) (n int) {
	for n < len(s) && budget > 0 {
		r, size := utf8.DecodeRuneInString(s[n:])
		cost := size
		switch {
		case r == utf8.RuneError && size == 1,
			r == '<' || r == '>' || r == '&' || r == '\u2028' || r == '\u2029':
			cost = 6
		case r == '\n' || r == '\r' || r == '\t' || r == '\b' || r == '\f' || r == '"' || r == '\\':
			cost = 2
		case r < ' ':
			cost = 6
		}
		if cost > budget {
			break
		}
		budget -= cost
		n += size
	}
	return n
}

func boundJSONMessage(s string) string {
	return strings.Clone(s[:jsonStringPrefix(s, 512-2)])
}

// Appends never change bytes below an existing slice's length. Copying and
// encoding that immutable prefix outside both locks is therefore safe.
func (e *execution) stdoutView() ([]byte, bool) {
	e.stdoutMu.Lock()
	defer e.stdoutMu.Unlock()
	return e.stdoutBuf, e.stdoutFull
}

func imageCost(img tool.Image) int {
	return len(img.Data) + len(img.URL) + len(img.MIMEType) + 128
}

func copyImages(images []tool.Image) []tool.Image {
	if len(images) == 0 {
		return nil
	}
	out := append([]tool.Image(nil), images...)
	for i := range out {
		out[i].Data = bytes.Clone(out[i].Data)
	}
	return out
}

func (e *execution) freezePayload(outcome *RunOutcome, failure *runFailure, cursor int) (*terminalPayload, *runFailure) {
	p := &terminalPayload{stdoutBase: cursor}
	budget := e.limits.OutputBytes - backgroundMetadataReserve
	var encodeFailure *runFailure
	if failure == nil {
		switch {
		case outcome == nil || outcome.ValueOmitted || len(outcome.Value) > budget:
			p.resultOmitted = true
		default:
			raw := outcome.Value
			if len(raw) == 0 {
				raw = json.RawMessage("null")
			}
			var compact bytes.Buffer
			if err := json.Compact(&compact, raw); err != nil {
				encodeFailure = &runFailure{string(FailureEncoding), "The executor returned invalid result JSON."}
			} else if cost := rawJSONCost(compact.Bytes(), budget); cost > budget {
				p.resultOmitted = true
			} else {
				p.value = compact.Bytes()
				budget -= cost
			}
		}
		initialBudget := e.limits.OutputBytes - backgroundMetadataReserve
		if outcome != nil && encodeFailure == nil {
			for _, ref := range outcome.Images {
				img, ok := e.lookupImage(ref.Token)
				if !ok {
					encodeFailure = &runFailure{string(FailureEncoding), "Image ref is unknown for this execution."}
					break
				}
				cost := imageCost(img)
				if cost > budget {
					p.imagesOmitted++
					continue
				}
				budget -= cost
				p.images = append(p.images, img)
			}
		}
		if encodeFailure != nil {
			p = &terminalPayload{stdoutBase: cursor}
			budget = initialBudget
		}
	}
	stdout, full := e.stdoutView()
	// A bounded-drain terminal may publish while a custom executor still
	// owns PrintString. Retain only the immutable prefix seen here.
	tail := string(stdout[cursor:])
	n := jsonStringPrefix(tail, budget)
	p.stdout = strings.Clone(tail[:n])
	p.stdoutTruncated = full || n < len(tail)
	return p, encodeFailure
}

// The raw value is already compact and valid. Marshal adds HTML escaping
// inside its strings; count that growth before allocating a reply.
func rawJSONCost(raw []byte, limit int) int {
	cost := len(raw)
	for i := 0; i < len(raw) && cost <= limit; i++ {
		switch raw[i] {
		case '<', '>', '&':
			cost += 5
		case 0xe2:
			if i+2 < len(raw) && raw[i+1] == 0x80 && (raw[i+2] == 0xa8 || raw[i+2] == 0xa9) {
				cost += 3
				i += 2
			}
		}
	}
	return cost
}

package codemode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"time"

	"github.com/dailz1/go-agent/tool"
)

var runIDPattern = regexp.MustCompile(`^cm-[0-9a-f]{32}-[0-9a-f]{32}$`)

type waitCodeTool struct {
	mode              *CodeMode
	name, description string
	maxWait           time.Duration
}

func (w *waitCodeTool) Info() tool.ToolInfo {
	ps := tool.NewParameterSchema()
	ps.Properties["run_id"] = tool.Property{Type: "string", Description: "The exact run_id returned by the submit tool."}
	ps.Properties["wait_ms"] = tool.Property{Type: "integer", Description: fmt.Sprintf("Observation window in milliseconds (0 to %d); defaults to %d.", w.maxWait.Milliseconds(), w.maxWait.Milliseconds())}
	ps.Properties["terminate"] = tool.Property{Type: "boolean", Description: "If true, request termination without waiting or consuming output."}
	ps.Required = []string{"run_id"}
	noExtra := false
	ps.AdditionalProperties = &noExtra
	return tool.ToolInfo{Name: w.name, Description: w.description, Parameters: ps}
}

type waitArgs struct {
	id        string
	duration  time.Duration
	terminate bool
}

func (w *waitCodeTool) parse(raw json.RawMessage) (waitArgs, bool) {
	in := waitArgs{duration: w.maxWait}
	d := json.NewDecoder(bytes.NewReader(raw))
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return in, false
	}
	seen := make(map[string]bool, 3)
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return in, false
		}
		name, ok := key.(string)
		if !ok || seen[name] {
			return in, false
		}
		seen[name] = true
		var v json.RawMessage
		if err := d.Decode(&v); err != nil || bytes.Equal(v, []byte("null")) {
			return in, false
		}
		switch name {
		case "run_id":
			if json.Unmarshal(v, &in.id) != nil || !runIDPattern.MatchString(in.id) {
				return in, false
			}
		case "wait_ms":
			ms, err := strconv.ParseInt(string(v), 10, 64)
			if err != nil || ms < 0 || ms > w.maxWait.Milliseconds() {
				return in, false
			}
			in.duration = time.Duration(ms) * time.Millisecond
		case "terminate":
			if json.Unmarshal(v, &in.terminate) != nil {
				return in, false
			}
		default:
			return in, false
		}
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') {
		return in, false
	}
	_, err := d.Token()
	return in, err == io.EOF && seen["run_id"]
}

type unavailableReply struct {
	Status   string       `json:"status"`
	RunID    string       `json:"run_id"`
	Error    runFailure   `json:"error"`
	Cause    **runFailure `json:"cause,omitempty"`
	Cleanup  *runCleanup  `json:"cleanup,omitempty"`
	Resubmit bool         `json:"resubmit_automatically"`
}

func unavailable(id string, expired bool, cause *runFailure, cleanup runCleanup) *tool.ToolResult {
	v := unavailableReply{
		Status: "unavailable", RunID: id,
		Error: runFailure{"run_unavailable", "Run unavailable; results may be lost and external effects may have completed."},
	}
	if expired {
		v.Error = runFailure{"result_expired", "Result expired; cleanup is still live."}
		v.Cause, v.Cleanup = &cause, &cleanup
	}
	return jsonReply(v, nil, true)
}

func waitError(kind, message, id string) *tool.ToolResult {
	return jsonReply(struct {
		Status string     `json:"status"`
		RunID  string     `json:"run_id,omitempty"`
		Error  runFailure `json:"error"`
	}{"unavailable", id, runFailure{kind, message}}, nil, true)
}

func cancelledObservation(id string) *tool.ToolResult {
	return waitError("observation_cancelled", "The observation was cancelled; the script was not stopped.", id)
}

type pinnedResult struct {
	payload *terminalPayload
	hard    error
}

func (w *waitCodeTool) Execute(ctx context.Context, raw json.RawMessage) (*tool.ToolResult, error) {
	if ctx.Value(nestedExecKey{}) != nil {
		return tool.NewErrorResult("recursive codemode call is rejected"), nil
	}
	in, ok := w.parse(raw)
	if !ok {
		return waitError("args_invalid", "Expected run_id and optional wait_ms and terminate.", ""), nil
	}
	m := w.mode
	if ctx.Err() != nil {
		return cancelledObservation(in.id), nil
	}
	if m.closed.Load() {
		return waitError("codemode_closed", "CodeMode is closed.", in.id), nil
	}
	m.reach("wait_open_checked", in.id)
	m.admissionMu.Lock()
	if m.closed.Load() {
		m.admissionMu.Unlock()
		return waitError("codemode_closed", "CodeMode is closed.", in.id), nil
	}
	if ctx.Err() != nil {
		m.admissionMu.Unlock()
		return cancelledObservation(in.id), nil
	}
	m.bg.operations.Add(1)
	m.admissionMu.Unlock()
	defer m.operationDone(in.id)
	m.reach("operation_registered", in.id)

	// At lookup, pin the category and (for ordinary waits) reserve the
	// single observation slot before releasing the ledger lock. The
	// terminate path has no observation-slot dependency.
	m.liveMu.Lock()
	now := m.runtime.Clock.Now()
	m.expireLocked(now)
	r := m.bg.records[in.id]
	if r == nil {
		m.liveMu.Unlock()
		return unavailable(in.id, false, nil, runCleanup{}), nil
	}
	r.mu.Lock()
	m.liveMu.Unlock()
	if r.published && r.terminal == nil {
		cause, cleanup := r.cause, r.cleanupLocked()
		r.mu.Unlock()
		return unavailable(in.id, true, cause, cleanup), nil
	}
	if in.terminate {
		effect, cause, cleanup := r.terminateLocked()
		r.mu.Unlock()
		return jsonReply(struct {
			Status  string      `json:"status"`
			RunID   string      `json:"run_id"`
			Action  string      `json:"action"`
			Effect  string      `json:"effect"`
			Cause   *runFailure `json:"cause"`
			Cleanup runCleanup  `json:"cleanup"`
		}{"control", in.id, "terminate", effect, cause, cleanup}, nil, false), nil
	}
	if r.observing {
		r.mu.Unlock()
		return waitError("observation_busy", "Another observation is already waiting for this run.", in.id), nil
	}
	r.observing = true
	pinned := pinnedResult{r.terminal, r.hard}
	r.mu.Unlock()
	return m.observe(ctx, r, pinned, now.Add(in.duration), false)
}

func (r *runRecord) terminateLocked() (effect string, cause *runFailure, cleanup runCleanup) {
	if r.published {
		return "already_terminal", r.cause, r.cleanupLocked()
	}
	e := r.execution
	effect = "already_stopping"
	if e.registerCauseLocked(FailureCancelled, "termination requested") {
		effect = "requested"
		e.stopLocked()
	}
	return effect, e.failureLocked(), r.cleanupLocked()
}

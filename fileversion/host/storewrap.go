package host

// The session store wrapper of the redirect lane.
//
// The kernel appends the lifecycle records of an invocation through this
// wrapper: the original start and the natural terminal. Before one of
// those is forwarded, the wrapper records the fingerprint of the exact
// record in the project ledger (a session_expect record), under the lock
// of the session and outside every thread lock of the store; a failure of
// that record prevents the forwarding. The expectation says that the
// kernel proposed these bytes; whether they landed is a separate fact the
// host confirms afterwards through the full history and SyncThreadRecord.
//
// Only the lifecycle appends of the admitted invocation are observed. The
// records of the settlement and of the steering (run_cancelled,
// input_queued) pass through untouched, and so does everything the kernel
// appends while no run of the session is admitted to the thread.

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/store"
)

// sessionExpectUnconfirmed is the report of a lifecycle append the
// wrapper did not forward because its expectation did not land.
const sessionExpectUnconfirmed = "会话预期未确认落盘"

// envelopeType reads the type of an agent_event envelope as the kernel
// encodes it (agent/persist.go, eventEnvelope).
type envelopeType struct {
	Type string `json:"type"`
}

// lifecycleRole names the role of a lifecycle record of an invocation:
// the start is the run_started record, and the terminal is the Done
// envelope (agent_event of type done) or the run_closed record. Every
// other kind is not a lifecycle append of the invocation.
func lifecycleRole(record store.Record) (string, bool) {
	switch record.Kind {
	case store.KindRunStarted:
		return fileversion.SessionRoleStart, true
	case store.KindRunClosed:
		return fileversion.SessionRoleTerminal, true
	case store.KindAgentEvent:
		var envelope envelopeType
		if err := json.Unmarshal(record.Payload, &envelope); err == nil && envelope.Type == "done" {
			return fileversion.SessionRoleTerminal, true
		}
	}
	return "", false
}

// observedStore is the durable store of a session with the write-ahead
// session expectation in front of the lifecycle appends of the admitted
// invocation.
type observedStore struct {
	DurableStore

	// admitted returns the run whose invocation may append lifecycle
	// records to the thread, nil when no run of the session is admitted
	// to it.
	admitted func(thread string) *Run
}

// Append records the expectation of every lifecycle record of the
// admitted invocation before the batch is forwarded. A failure of an
// expectation returns before anything is forwarded.
func (o *observedStore) Append(ctx context.Context, thread string, expected int64, records ...store.Record) (int64, error) {
	if run := o.admitted(thread); run != nil {
		for _, record := range records {
			role, lifecycle := lifecycleRole(record)
			if !lifecycle {
				continue
			}
			if err := run.expectSession(ctx, role, record); err != nil {
				return 0, fmt.Errorf("fileversion/host: %s: %w", sessionExpectUnconfirmed, err)
			}
		}
	}
	return o.DurableStore.Append(ctx, thread, expected, records...)
}

// observedStoreOf builds the wrapper the kernel of the session writes
// through. The host itself keeps the raw durable store: its reads and its
// confirmations never pass through the wrapper.
func (s *Session) observedStoreOf() *observedStore {
	return &observedStore{DurableStore: s.store.Store, admitted: s.admittedRun}
}

// admittedRun returns the run of the session that is admitted to append
// lifecycle records to the thread, nil when none is.
func (s *Session) admittedRun(thread string) *Run {
	run := s.currentRun()
	if run == nil || run.request.ThreadID != thread {
		return nil
	}
	return run
}

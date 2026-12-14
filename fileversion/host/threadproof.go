package host

// The exact-record confirmation of a queued notice.
//
// The kernel writes the queue record and returns its identifier. The host
// finds that exact record in the whole log of the thread, including the
// part a checkpoint hides, checks that it is the input_queued record of
// schema 2 whose payload is the kernel's encoding of {input: text}, and
// hands the actual record, never a digest, to SyncThreadRecord. The
// confirmation succeeds only when the store synced the record, its file and
// the directory chain; the reference it returns hashes the original raw
// payload.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/store"
)

// ErrThreadRecordUnconfirmed is returned when the record an enqueue
// returned was not found as the exact input_queued record of the notice, or
// when its durability was not confirmed.
var ErrThreadRecordUnconfirmed = errors.New("fileversion/host: thread record unconfirmed")

// queuedInputPayload is the kernel's encoding of an input_queued payload
// (agent/steering.go, inputQueuedPayload): {input: text}. The comparison
// with the stored payload is byte for byte.
type queuedInputPayload struct {
	Input string `json:"input"`
}

// consumedInputs is the kernel's encoding of an input_consumed payload: the
// queue entries a drain took into the history.
type consumedInputs struct {
	Inputs []struct {
		ID    string `json:"id"`
		Input string `json:"input"`
	} `json:"inputs"`
}

// confirmQueuedRecord finds the one record the enqueue returned in the
// whole log of the thread, checks it against the notice and confirms it
// durable. The returned reference names the thread of the notice and
// hashes the raw payload of the record.
func confirmQueuedRecord(ctx context.Context, durable DurableStore, thread fileversion.ThreadRef, queuedID, text string) (fileversion.SessionRef, error) {
	records, err := durable.History(ctx, thread.ThreadID, 0)
	if err != nil {
		return fileversion.SessionRef{}, fmt.Errorf("%w: read the log of thread %q: %w", ErrThreadRecordUnconfirmed, thread.ThreadID, err)
	}
	payload, err := json.Marshal(queuedInputPayload{Input: text})
	if err != nil {
		return fileversion.SessionRef{}, fmt.Errorf("%w: encode the notice: %w", ErrThreadRecordUnconfirmed, err)
	}
	var found []store.Record
	for _, record := range records {
		if record.ID == queuedID {
			found = append(found, record)
		}
	}
	if len(found) != 1 {
		return fileversion.SessionRef{}, fmt.Errorf("%w: %d records of thread %q carry the returned ID %q, want exactly one",
			ErrThreadRecordUnconfirmed, len(found), thread.ThreadID, queuedID)
	}
	record := found[0]
	if record.Kind != store.KindInputQueued || record.Schema != store.SchemaV2 || !bytes.Equal(record.Payload, payload) {
		return fileversion.SessionRef{}, fmt.Errorf("%w: the record %q at seq %d of thread %q is a %s of schema %d with %d payload bytes, "+
			"not the input_queued record of the notice", ErrThreadRecordUnconfirmed, record.ID, record.Seq, thread.ThreadID,
			record.Kind, record.Schema, len(record.Payload))
	}
	if err := durable.SyncThreadRecord(ctx, thread.ThreadID, record); err != nil {
		return fileversion.SessionRef{}, fmt.Errorf("%w: sync the record %q at seq %d of thread %q: %w",
			ErrThreadRecordUnconfirmed, record.ID, record.Seq, thread.ThreadID, err)
	}
	return sessionRefOf(thread, record), nil
}

// consumedIntoHistory reports whether a drain of the thread took the queue
// record into the history: an input_consumed record names its identifier.
func consumedIntoHistory(ctx context.Context, durable DurableStore, thread, queuedID string) (bool, error) {
	records, err := durable.History(ctx, thread, 0)
	if err != nil {
		return false, err
	}
	for _, record := range records {
		if record.Kind != store.KindInputConsumed {
			continue
		}
		var payload consumedInputs
		if err := json.Unmarshal(record.Payload, &payload); err != nil {
			continue
		}
		for _, entry := range payload.Inputs {
			if entry.ID == queuedID {
				return true, nil
			}
		}
	}
	return false, nil
}

// sessionRefOf hashes the raw payload of a record into its session
// reference.
func sessionRefOf(thread fileversion.ThreadRef, record store.Record) fileversion.SessionRef {
	sum := sha256.Sum256(record.Payload)
	return fileversion.SessionRef{
		Thread:        thread,
		Seq:           uint64(record.Seq),
		RecordID:      record.ID,
		Kind:          record.Kind,
		Schema:        uint64(record.Schema),
		PayloadSHA256: hex.EncodeToString(sum[:]),
	}
}

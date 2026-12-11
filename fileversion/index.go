package fileversion

import (
	"bytes"
	"encoding/json"
	"fmt"
)

type index struct {
	nextNode NodeID
	nextLine LineID
	nodes    map[NodeID]*indexNodeState // Includes tombstones and their revision history.
	lines    map[LineID]LineInfo
	names    map[string]LineID
	receipts map[receiptKey]receipt
	seq      uint64
}

type indexNodeState struct {
	NodeInfo
	root      Hash
	deleted   bool
	revisions []descriptionRevision
}

type descriptionRevision struct {
	seq  uint64
	desc Description
}

type receiptKey struct{ op, step string }

type receipt struct {
	seq      uint64
	kind     string
	ask, out json.RawMessage
}

func newIndex() *index {
	return &index{
		nextNode: 1, nextLine: 1,
		nodes:    make(map[NodeID]*indexNodeState),
		lines:    make(map[LineID]LineInfo),
		names:    make(map[string]LineID),
		receipts: make(map[receiptKey]receipt),
	}
}

// fold rebuilds the projection from the log alone, even when objects from
// earlier (now-deleted) versions have already been reclaimed.
func fold(records []record) (*index, error) {
	idx := newIndex()
	for _, r := range records {
		if err := idx.apply(r); err != nil {
			return nil, err
		}
	}
	if err := idx.checkInvariants(); err != nil {
		return nil, fmt.Errorf("%w at seq %d: %v", ErrCorruptLog, idx.seq, err)
	}
	return idx, nil
}

type recordPlanner func(*index, record) (func(), error)

// Handlers validate without changing the index and return a projection
// update. Replay applies it immediately; append waits for the frame sync.
var indexRecordPlanners = map[uint64]map[string]map[string]recordPlanner{
	logFormat: {
		kindNode:     {stepCommit: planIndexRecord((*index).planNode)},
		kindLineName: {stepCommit: planIndexRecord((*index).planLineName)},
		kindDescribe: {stepCommit: planIndexRecord((*index).planDescribe)},
		kindDelete:   {stepCommit: planIndexRecord((*index).planDelete)},
	},
}

func planIndexRecord[A, O any](plan func(*index, uint64, A, O) (func(), error)) recordPlanner {
	return func(idx *index, r record) (func(), error) {
		var ask A
		var out O
		if err := decodeCanonicalShape(r.Ask, &ask); err != nil {
			return nil, fmt.Errorf("invalid ask: %w", err)
		}
		if err := decodeCanonicalShape(r.Out, &out); err != nil {
			return nil, fmt.Errorf("invalid out: %w", err)
		}
		return plan(idx, r.Seq, ask, out)
	}
}

func (idx *index) prepare(r record) (func(), error) {
	handler := indexRecordPlanners[r.Fmt][r.Kind][r.Step]
	if handler == nil {
		return nil, fmt.Errorf("%w at seq %d: fmt=%d kind=%q step=%q", ErrUnsupportedFormat, r.Seq, r.Fmt, r.Kind, r.Step)
	}
	if want := idx.seq + 1; r.Seq != want || want == 0 {
		return nil, fmt.Errorf("%w: seq %d does not match position %d", ErrCorruptLog, r.Seq, want)
	}
	if !validOp(r.Op) {
		return nil, fmt.Errorf("%w at seq %d: invalid operation ID", ErrCorruptLog, r.Seq)
	}
	key := receiptKey{r.Op, r.Step}
	if _, exists := idx.receipts[key]; exists {
		return nil, fmt.Errorf("%w at seq %d: duplicate operation %q step %q", ErrCorruptLog, r.Seq, r.Op, r.Step)
	}
	update, err := handler(idx, r)
	if err != nil {
		return nil, fmt.Errorf("%w at seq %d (%s): %v", ErrCorruptLog, r.Seq, r.Kind, err)
	}
	return func() {
		update()
		idx.seq = r.Seq
		idx.receipts[key] = receipt{r.Seq, r.Kind, bytes.Clone(r.Ask), bytes.Clone(r.Out)}
	}, nil
}

func (idx *index) apply(r record) error {
	update, err := idx.prepare(r)
	if err == nil {
		update()
	}
	return err
}

// lookupReceipt returns a zero receipt on a miss. Callers can check at
// request entry, before any source reads or allocation of a new result.
func (idx *index) lookupReceipt(op, step, kind string, ask []byte) (receipt, error) {
	found := idx.receipts[receiptKey{op, step}]
	if found.seq == 0 {
		return receipt{}, nil
	}
	if found.kind != kind || !bytes.Equal(found.ask, ask) {
		return receipt{}, fmt.Errorf("%w: %q step %q", ErrOperationMismatch, op, step)
	}
	found.ask, found.out = bytes.Clone(found.ask), bytes.Clone(found.out)
	return found, nil
}

// appendRecord requires the project lock and the index of the confirmed log
// prefix. On an append error the caller must recover that index from the log
// before reuse: a complete frame may have reached disk despite the error.
func (s *Store) appendRecord(idx *index, r record) (receipt, error) {
	if prior, err := idx.lookupReceipt(r.Op, r.Step, r.Kind, r.Ask); err != nil || prior.seq != 0 {
		return prior, err
	}
	update, err := idx.prepare(r)
	if err != nil {
		return receipt{}, err
	}
	body, err := encodeCanonical(r)
	if err != nil {
		return receipt{}, err
	}
	if _, err := s.appendFrame(body); err != nil {
		return receipt{}, err
	}
	update()
	return idx.lookupReceipt(r.Op, r.Step, r.Kind, r.Ask)
}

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
	ext      *extIndex // The projection of the typed operation records.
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
		ext:      newExtIndex(),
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
	if err := idx.checkExtInvariants(); err != nil {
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
	plan, err := idx.prepareOperation(r)
	if err != nil {
		return nil, err
	}
	return plan.apply, nil
}

// prepareOperation validates one record against the refreshed projection and
// returns the change it applies together with the references it declares.
//
// The dispatch is additive: the four core kinds keep their own planners and
// the typed operation records add one entry per kind. An unknown kind, an
// unknown step and a format this build does not know stop the reader.
func (idx *index) prepareOperation(r record) (operationPlan, error) {
	handler := indexRecordPlanners[r.Fmt][r.Kind][r.Step]
	planner := operationRecordPlanners[r.Kind]
	if handler == nil && (planner == nil || r.Fmt != logFormat || r.Step != r.Kind) {
		return operationPlan{}, fmt.Errorf("%w at seq %d: fmt=%d kind=%q step=%q",
			ErrUnsupportedFormat, r.Seq, r.Fmt, r.Kind, r.Step)
	}
	if want := idx.seq + 1; r.Seq != want || want == 0 {
		return operationPlan{}, fmt.Errorf("%w: seq %d does not match position %d", ErrCorruptLog, r.Seq, want)
	}
	if !validOp(r.Op) {
		return operationPlan{}, fmt.Errorf("%w at seq %d: invalid operation ID", ErrCorruptLog, r.Seq)
	}
	key := receiptKey{r.Op, r.Step}
	if _, exists := idx.receipts[key]; exists {
		return operationPlan{}, fmt.Errorf("%w at seq %d: duplicate operation %q step %q", ErrCorruptLog, r.Seq, r.Op, r.Step)
	}
	if handler != nil {
		update, err := handler(idx, r)
		if err != nil {
			return operationPlan{}, fmt.Errorf("%w at seq %d (%s): %v", ErrCorruptLog, r.Seq, r.Kind, err)
		}
		if r.Kind == kindDelete {
			if err := idx.checkPinnedDelete(r.Ask); err != nil {
				return operationPlan{}, fmt.Errorf("%w at seq %d (%s): %v", ErrCorruptLog, r.Seq, r.Kind, err)
			}
		}
		return operationPlan{apply: func() {
			update()
			idx.seq = r.Seq
			idx.receipts[key] = receipt{r.Seq, r.Kind, bytes.Clone(r.Ask), bytes.Clone(r.Out)}
		}}, nil
	}
	plan, err := planner(idx, r)
	if err != nil {
		return operationPlan{}, fmt.Errorf("%w at seq %d (%s): %v", ErrCorruptLog, r.Seq, r.Kind, err)
	}
	apply := plan.apply
	plan.apply = func() {
		apply()
		idx.ext.applyRefs(holderKey{Op: r.Op, Kind: r.Kind}, plan.refs)
		idx.ext.kinds[r.Kind]++
		idx.ext.ops[r.Op] = true
		idx.ext.records[recordKey(r.Op, r.Step)] = recordInfo{Kind: r.Kind, Seq: r.Seq, Op: r.Op, Step: r.Step}
		idx.seq = r.Seq
		idx.receipts[key] = receipt{r.Seq, r.Kind, bytes.Clone(r.Ask), bytes.Clone(r.Out)}
	}
	return plan, nil
}

// checkPinnedDelete refuses a deletion of a node a pending record pins.
func (idx *index) checkPinnedDelete(raw []byte) error {
	var ask deleteAsk
	if err := decodeCanonicalShape(raw, &ask); err != nil {
		return fmt.Errorf("invalid ask: %w", err)
	}
	pins := idx.ext.pinnedNodes()
	for _, id := range ask.IDs {
		if _, pinned := pins[id]; pinned {
			return fmt.Errorf("node %v is pinned by a pending record: %w", id, ErrProtected)
		}
	}
	return nil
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

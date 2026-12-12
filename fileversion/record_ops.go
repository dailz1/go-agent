package fileversion

import "fmt"

// The typed operation records share the storage core's frames, canonical
// JSON and log writer. This file holds the plumbing every family uses: the
// catalog of the new kinds, the three reference classes of R2, the
// projection of the operation records and the append path.

// operationKinds maps a record kind to its catalog entry.
var operationKinds = func() map[string]CatalogKind {
	m := make(map[string]CatalogKind)
	for _, k := range CatalogKinds() {
		m[k.Kind] = k
	}
	return m
}()

// operationRecordPlanners maps a record kind to the planner of its family.
// The step of a typed operation record is its kind.
var operationRecordPlanners = mergeOperationPlanners(
	bindingRecordPlanners,
	reserveRecordPlanners,
	captureRecordPlanners,
	captureWriteRecordPlanners,
	captureTerminalRecordPlanners,
	runRecordPlanners,
	switchRecordPlanners,
	switchRelocateRecordPlanners,
	branchRecordPlanners,
	outboxRecordPlanners,
	redirectRecordPlanners,
	programRecordPlanners,
	programLoadRecordPlanners,
)

// mergeOperationPlanners joins the family tables into the dispatch table of
// the fold. A kind claimed by two families is a programming error; the
// catalog test reports it.
func mergeOperationPlanners(tables ...map[string]operationPlanner) map[string]operationPlanner {
	merged := make(map[string]operationPlanner)
	for _, table := range tables {
		for kind, planner := range table {
			if _, exists := merged[kind]; exists {
				continue
			}
			merged[kind] = planner
		}
	}
	return merged
}

// recordRefs are the references one record declares: the nodes it pins, the
// objects it roots and the non-object resources it reserves. Every record
// kind declares its own references; the shared code only carries them.
type recordRefs struct {
	// Nodes are the pinned nodes. A pinned node cannot be deleted and its
	// parent edge cannot be rewired while the pin is held.
	Nodes []NodeID

	// Objects are the rooted object hashes. A rooted object survives a
	// sweep. Only a published object may be rooted: a hash that is only a
	// predicate is not an object root.
	Objects []string

	// Reservations are the reserved non-object resources: a seat, a stage
	// slot, a target path or a thread key.
	Reservations []reservationRef

	// Extra holds references under their own holder key, so a later record
	// can release exactly those.
	Extra []holderRefs
}

// holderRefs are references held under a key of their own.
type holderRefs struct {
	// Key is the holder key.
	Key string

	// Refs are the references the key holds.
	Refs recordRefs
}

// reservationRef is one non-object reservation.
type reservationRef struct {
	// Class is the kind of resource: a seat, a stage slot, a target path
	// or a thread key.
	Class string

	// ID identifies the reserved resource.
	ID string
}

// The reservation classes of R2.
const (
	reservationSeat   = "seat"
	reservationStage  = "stage"
	reservationTarget = "target"
	reservationThread = "thread"
)

// maxTerminalList bounds the list a record carries. A longer list belongs
// in a content object, not in a frame.
const maxTerminalList = 64

// maxPlanPartBytes bounds the payload of one plan part. The rows of a plan
// are chunked into parts of at most 256 KiB.
const maxPlanPartBytes = 256 << 10

// boundedList checks the length of a list in a record.
func boundedList(name string, length int) error {
	if length > maxTerminalList {
		return fmt.Errorf("the list %s holds %d entries, more than the bound %d",
			name, length, maxTerminalList)
	}
	return nil
}

// lastNodeHigh returns the high-water mark of the allocated node IDs.
//
// The node IDs are dense and start at one, so the last allocated one is
// the next allocation minus one.
func lastNodeHigh(next NodeID) uint64 {
	if next == 0 {
		return 0
	}
	return uint64(next) - 1
}

// lastLineHigh returns the high-water mark of the allocated line IDs.
func lastLineHigh(next LineID) uint64 {
	if next == 0 {
		return 0
	}
	return uint64(next) - 1
}

// operationPlan is the validated effect of one typed record: the references
// it declares and the change it applies to the projection.
type operationPlan struct {
	refs  recordRefs
	apply func()
}

// operationPlanner validates one typed record against the refreshed
// projection and returns the plan it applies.
type operationPlanner func(idx *index, r record) (operationPlan, error)

// planOperation decodes the ask and the out of one record kind and calls the
// validation of its family. The decode is strict: an unknown field, a
// missing field or a non-canonical payload is corruption. The assignment
// arrays of the out must carry the next legal high-water values.
func planOperation[A RecordAsk, O RecordOut](
	plan func(*index, record, *A, *O) (recordRefs, func(), error),
) operationPlanner {
	return func(idx *index, r record) (operationPlan, error) {
		ask, out := new(A), new(O)
		if err := decodeAskInto(r.Ask, ask); err != nil {
			return operationPlan{}, err
		}
		if err := decodeOutInto(r.Out, out); err != nil {
			return operationPlan{}, err
		}
		result, ok := any(out).(RecordOut)
		if !ok {
			return operationPlan{}, fmt.Errorf("fileversion: %T is not a record result", out)
		}
		if err := CheckAssignments(result, lastNodeHigh(idx.nextNode), lastLineHigh(idx.nextLine),
			idx.ext.nextCopyCode, idx.ext.nextRunNo); err != nil {
			return operationPlan{}, err
		}
		refs, apply, err := plan(idx, r, ask, out)
		if err != nil {
			return operationPlan{}, err
		}
		if apply == nil {
			apply = func() {}
		}
		return operationPlan{refs: refs, apply: apply}, nil
	}
}

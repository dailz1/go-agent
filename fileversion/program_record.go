package fileversion

import (
	"fmt"
	"math"
)

// The program lane holds the resident programs: the boundary they open, the
// instance they attach, the dirty version they carry and the save they
// prepare.

// The states a program instance is attached in.
const (
	// programStateClean is an instance with a verified matching paired
	// content and without unsaved changes.
	programStateClean = "clean"

	// programStateUnpaired is an instance without a paired point. It opens
	// a baseline save duty: the high water is one and the saved through
	// mark is zero.
	programStateUnpaired = "unpaired"

	// programStateUnloaded is an instance of an independent directory. It
	// holds no paired point and no save duty.
	programStateUnloaded = "unloaded"
)

// programRecordPlanners maps the kinds of the program lane to their
// validation.
var programRecordPlanners = map[string]operationPlanner{
	"boundary_open":  planOperation((*index).planBoundaryOpen),
	"program_attach": planOperation((*index).planProgramAttach),
	"dirty_bump":     planOperation((*index).planDirtyBump),
	"save_intent":    planOperation((*index).planSaveIntent),
	"save_prepared":  planOperation((*index).planSavePrepared),
}

// planBoundaryOpen opens the boundary duty of a manual save or of the save
// of a switch source. It shares the physical seat with its parent and keeps
// its own save duty.
func (idx *index) planBoundaryOpen(r record, ask *BoundaryOpenAsk, out *BoundaryOpenOut) (recordRefs, func(), error) {
	if err := idx.requireKind("bind"); err != nil {
		return recordRefs{}, nil, err
	}
	if _, exists := idx.ext.obligations[string(ask.Obligation)]; exists {
		return recordRefs{}, nil, fmt.Errorf("obligation %q is already open", ask.Obligation)
	}
	if _, ok := idx.ext.copies[ask.Copy.CopyID]; !ok {
		return recordRefs{}, nil, fmt.Errorf("copy %q is not registered", ask.Copy.CopyID)
	}
	switch ask.Purpose {
	case "manualSave", "switchSource":
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown boundary purpose %q", ask.Purpose)
	}
	if ask.SaveOp == "" {
		return recordRefs{}, nil, fmt.Errorf("the boundary names no save operation")
	}
	if ask.Version.NodeID != 0 && !idx.alive(ask.Version.NodeID) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", ask.Version.NodeID)
	}
	if err := idx.checkBoundaryRun(ask, out); err != nil {
		return recordRefs{}, nil, err
	}
	refs := recordRefs{
		Nodes: compactNodes(ask.Version.NodeID),
		Reservations: []reservationRef{
			{Class: reservationSeat, ID: ask.Copy.CopyID},
		},
	}
	return refs, func() {
		idx.ext.obligations[string(ask.Obligation)] = &obligationState{
			Op:         r.Op,
			Obligation: ask.Obligation,
			ParentO:    ask.ParentO,
			Copy:       ask.Copy,
			Owner:      ask.Owner,
			Thread:     boundaryThread(ask.Thread),
			Version:    ask.Version,
			Mode:       ask.Purpose,
			SaveOp:     ask.SaveOp,
			RunNo:      out.HostRunNo,
			Dirty:      make(map[uint64]bool),
		}
		if len(out.NewRunNos) == 1 {
			idx.ext.nextRunNo++
		}
		idx.addHolder(r.Op, "boundary_open", r.Seq, refs, "the boundary holds its source")
	}, nil
}

// boundaryThread returns the thread a boundary names, or none.
func boundaryThread(thread *ThreadRef) ThreadRef {
	if thread == nil {
		return ThreadRef{}
	}
	return *thread
}

// checkBoundaryRun verifies the host run number of a boundary.
//
// A boundary is not a new kernel run. Without an enclosing run it takes a
// host task number from the assigned run numbers; with one it inherits the
// run number of its parent.
func (idx *index) checkBoundaryRun(ask *BoundaryOpenAsk, out *BoundaryOpenOut) error {
	if ask.ParentO == nil {
		if len(out.NewRunNos) != 1 || out.HostRunNo != out.NewRunNos[0] {
			return fmt.Errorf("the boundary without an enclosing run names no assigned host run number")
		}
		return nil
	}
	parent, ok := idx.ext.obligations[string(*ask.ParentO)]
	if !ok {
		return fmt.Errorf("the parent obligation %q is not open", *ask.ParentO)
	}
	if len(out.NewRunNos) != 0 {
		return fmt.Errorf("the boundary with an enclosing run allocates no host run number")
	}
	if out.HostRunNo != parent.RunNo {
		return fmt.Errorf("the boundary names the host run %d, not the run %d of its parent",
			out.HostRunNo, parent.RunNo)
	}
	return nil
}

// planProgramAttach gives a program an instance identity that is never
// reused. An unpaired program opens a baseline save duty with a high water
// of one.
func (idx *index) planProgramAttach(r record, ask *ProgramAttachAsk, _ *ProgramAttachOut) (recordRefs, func(), error) {
	if err := idx.requireObligationKind(ask.Obligation, "boundary_open"); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.Program.InstanceID == "" || ask.Program.EngineeringProjectID == "" {
		return recordRefs{}, nil, fmt.Errorf("the program names no instance or no engineering project")
	}
	if _, exists := idx.ext.programs[ask.Program.InstanceID]; exists {
		return recordRefs{}, nil, fmt.Errorf("the program instance %q is already attached", ask.Program.InstanceID)
	}
	switch ask.State {
	case programStateClean:
		if ask.PairedNode == nil || ask.PairedTree == "" {
			return recordRefs{}, nil, fmt.Errorf("the clean program names no paired point")
		}
	case programStateUnpaired, programStateUnloaded:
		if ask.PairedNode != nil || ask.PairedTree != "" {
			return recordRefs{}, nil, fmt.Errorf("the %s program names a paired point", ask.State)
		}
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown program state %q", ask.State)
	}
	if ask.PairedNode != nil && !idx.alive(*ask.PairedNode) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", *ask.PairedNode)
	}
	refs := recordRefs{
		Nodes:   compactNodes(valueNode(ask.PairedNode)),
		Objects: rootHash(ask.PairedTree),
	}
	return refs, func() {
		high, savedThrough := uint64(1), uint64(1)
		if ask.State == programStateUnpaired {
			savedThrough = 0
		}
		if ask.State == programStateUnloaded {
			high, savedThrough = 0, 0
		}
		program := &programState{
			InstanceID:           ask.Program.InstanceID,
			EngineeringProjectID: ask.Program.EngineeringProjectID,
			PairedTree:           ask.PairedTree,
			PairedNode:           valueNode(ask.PairedNode),
			Obligation:           ask.Obligation,
			Copy:                 ask.Copy,
			State:                ask.State,
			High:                 high,
			SavedThrough:         savedThrough,
			Outstanding:          map[uint64]bool{},
			Abandoned:            map[uint64]bool{},
			ResidentLoaded:       ask.State != programStateUnloaded,
		}
		if ask.State == programStateUnpaired {
			program.Outstanding[1] = true
			if duty, ok := idx.ext.obligations[string(ask.Obligation)]; ok {
				duty.Dirty[1] = true
			}
		}
		idx.ext.programs[ask.Program.InstanceID] = program
		idx.addHolder(r.Op, "program_attach", r.Seq, refs, "the program holds its paired point")
	}, nil
}

// planDirtyBump marks the program dirty before any resident change. The new
// version follows the old one exactly.
func (idx *index) planDirtyBump(r record, ask *DirtyBumpAsk, _ *DirtyBumpOut) (recordRefs, func(), error) {
	obligation, ok := idx.ext.obligations[string(ask.Obligation)]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("obligation %q is not open", ask.Obligation)
	}
	if ask.PreviousVersion == math.MaxUint64 {
		return recordRefs{}, nil, fmt.Errorf("the dirty version %d cannot be followed by another one: %w",
			ask.PreviousVersion, ErrInvalid)
	}
	next, err := nextDirtyVersion(ask.PreviousVersion)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if ask.NewVersion != next {
		return recordRefs{}, nil, fmt.Errorf("the version %d does not follow %d", ask.NewVersion, ask.PreviousVersion)
	}
	program, ok := idx.ext.programs[ask.Program.InstanceID]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("the program instance %q is not attached", ask.Program.InstanceID)
	}
	if program.High != ask.PreviousVersion {
		return recordRefs{}, nil, fmt.Errorf("the high water of the program is %d, not %d", program.High, ask.PreviousVersion)
	}
	if program.Copy.CopyID != ask.Copy.CopyID {
		return recordRefs{}, nil, fmt.Errorf("the program holds the copy %q, not %q", program.Copy.CopyID, ask.Copy.CopyID)
	}
	refs := recordRefs{Objects: rootHash(program.PairedTree)}
	return refs, func() {
		program.High = ask.NewVersion
		program.Outstanding[ask.NewVersion] = true
		obligation.Dirty[ask.NewVersion] = true
		idx.addHolder(r.Op, "dirty_bump", r.Seq, refs, "the dirty program holds its paired point")
	}, nil
}

// nextDirtyVersion returns the version that follows the given one.
//
// The counter of the versions cannot wrap: the version after the highest
// one does not exist.
func nextDirtyVersion(previous uint64) (uint64, error) {
	if previous == math.MaxUint64 {
		return 0, fmt.Errorf("the dirty version %d cannot be followed by another one: %w", previous, ErrInvalid)
	}
	return previous + 1, nil
}

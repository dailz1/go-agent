package fileversion

import "fmt"

// The program lane holds the resident programs: the boundary they open, the
// instance they attach, the dirty version they carry and the save they
// prepare.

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
	if len(out.NewRunNos) == 1 && out.HostRunNo != out.NewRunNos[0] {
		return recordRefs{}, nil, fmt.Errorf("the run number %d is not the assigned one", out.HostRunNo)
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
			Copy:       ask.Copy,
			Owner:      ask.Owner,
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

// planProgramAttach gives a program an instance identity that is never
// reused. An unpaired program opens a save duty with a high water of one.
func (idx *index) planProgramAttach(r record, ask *ProgramAttachAsk, _ *ProgramAttachOut) (recordRefs, func(), error) {
	if err := idx.requireObligationKind(ask.Obligation, "boundary_open"); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.Program.InstanceID == "" {
		return recordRefs{}, nil, fmt.Errorf("the program has no instance")
	}
	if _, exists := idx.ext.programs[ask.Program.InstanceID]; exists {
		return recordRefs{}, nil, fmt.Errorf("the program instance %q is already attached", ask.Program.InstanceID)
	}
	switch ask.State {
	case "paired", "unpaired":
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
		high := uint64(1)
		dirty := ask.State == "unpaired"
		idx.ext.programs[ask.Program.InstanceID] = &programState{
			InstanceID: ask.Program.InstanceID,
			PairedTree: ask.PairedTree,
			Obligation: ask.Obligation,
			High:       high,
			Dirty:      dirty,
		}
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
	if ask.NewVersion != ask.PreviousVersion+1 {
		return recordRefs{}, nil, fmt.Errorf("the version %d does not follow %d", ask.NewVersion, ask.PreviousVersion)
	}
	program, ok := idx.ext.programs[ask.Program.InstanceID]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("the program instance %q is not attached", ask.Program.InstanceID)
	}
	if program.High != ask.PreviousVersion {
		return recordRefs{}, nil, fmt.Errorf("the high water of the program is %d, not %d", program.High, ask.PreviousVersion)
	}
	refs := recordRefs{Objects: rootHash(program.PairedTree)}
	return refs, func() {
		program.High = ask.NewVersion
		program.Dirty = true
		obligation.Dirty[ask.NewVersion] = true
		idx.addHolder(r.Op, "dirty_bump", r.Seq, refs, "the dirty program holds its paired point")
	}, nil
}

// planSaveIntent registers one unused attempt of a save. It pins the
// source, the last paired point, the stage and the reservations.
func (idx *index) planSaveIntent(r record, ask *SaveIntentAsk, _ *SaveIntentOut) (recordRefs, func(), error) {
	if _, ok := idx.ext.obligations[string(ask.Obligation)]; !ok {
		return recordRefs{}, nil, fmt.Errorf("obligation %q is not open", ask.Obligation)
	}
	if _, ok := idx.ext.programs[ask.Program.InstanceID]; !ok {
		return recordRefs{}, nil, fmt.Errorf("the program instance %q is not attached", ask.Program.InstanceID)
	}
	switch ask.Mode {
	case "inPlace", "export":
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown save mode %q", ask.Mode)
	}
	if err := boundedList("the reservations of the save", len(ask.ReservationIDs)); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.Credential.DirtyVersion != ask.High {
		return recordRefs{}, nil, fmt.Errorf("the credential carries version %d, not %d", ask.Credential.DirtyVersion, ask.High)
	}
	if ask.SaveOp == "" || ask.AttemptOp == "" {
		return recordRefs{}, nil, fmt.Errorf("the save names no operation")
	}
	refs := recordRefs{
		Nodes: compactNodes(ask.SourceV.NodeID),
		Reservations: []reservationRef{
			{Class: reservationStage, ID: ask.Stage.StageID},
		},
	}
	for _, id := range ask.ReservationIDs {
		refs.Reservations = append(refs.Reservations, reservationRef{Class: reservationStage, ID: id})
	}
	return refs, func() {
		idx.addHolder(r.Op, "save_intent", r.Seq, refs, "the save intent holds its source")
	}, nil
}

// planSavePrepared pins the image that was read from the disk and synced. It
// cleans no dirty state.
func (idx *index) planSavePrepared(r record, ask *SavePreparedAsk, _ *SavePreparedOut) (recordRefs, func(), error) {
	if err := idx.requireOp(string(ask.SaveOp), "save_intent"); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.J.Type != "regular" || ask.J.Blob == nil {
		return recordRefs{}, nil, fmt.Errorf("the prepared image is not a regular file")
	}
	if err := boundedList("the reservations of the preparation", len(ask.ReservationIDs)); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.ImageJ.NodeID != 0 && !idx.alive(ask.ImageJ.NodeID) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", ask.ImageJ.NodeID)
	}
	if err := idx.checkSeal(ask.PlanSeal); err != nil {
		return recordRefs{}, nil, err
	}
	refs := recordRefs{
		Nodes:   compactNodes(ask.ImageJ.NodeID),
		Objects: append(fileStateRoots(&ask.J), nodeImageRoots(&ask.ImageJ)...),
	}
	for _, id := range ask.ReservationIDs {
		refs.Reservations = append(refs.Reservations, reservationRef{Class: reservationStage, ID: id})
	}
	return refs, func() {
		idx.addHolder(r.Op, "save_prepared", r.Seq, refs, "the prepared save holds its image")
	}, nil
}

package fileversion

import "slices"

// The dirty version of a resident program: the counter of its versions,
// the mark the saves reached and the versions no paired commit cleared.

// ProgramDirtyState is the dirty state of one resident program.
//
// A program with an outstanding version is never clean, and a program
// without a verified paired point is never clean either: the pair of
// facts is what the caller of a save needs.
type ProgramDirtyState struct {
	// InstanceID names the program instance.
	InstanceID string

	// EngineeringProjectID names the engineering project the instance
	// holds.
	EngineeringProjectID string

	// State is the state the instance was attached in: "clean",
	// "unpaired" or "unloaded".
	State string

	// Paired reports that the instance holds a verified paired point.
	Paired bool

	// High is the high water mark of the dirty versions. A save never
	// lowers it.
	High uint64

	// SavedThrough is the version the saves reached.
	SavedThrough uint64

	// Outstanding are the dirty versions that no paired commit cleared, in
	// version order.
	Outstanding []uint64

	// Abandoned are the dirty versions a loss decision abandoned. They
	// stay outstanding: an abandoned version was never saved.
	Abandoned []uint64

	// ResidentLoaded reports that the resident state of the instance is
	// still loaded. A lost program leaves the slot unloaded.
	ResidentLoaded bool

	// Clean reports that the instance holds a verified paired point and
	// no outstanding dirty version.
	Clean bool
}

// ProgramSummary is one resident program of the ledger.
type ProgramSummary struct {
	// InstanceID names the program instance.
	InstanceID string

	// EngineeringProjectID names the engineering project it holds.
	EngineeringProjectID string

	// Obligation is the duty the program belongs to.
	Obligation ObligationID

	// PairedTree is the tree of the last paired point, empty when the
	// program has none.
	PairedTree string

	// Dirty is the dirty state of the program.
	Dirty ProgramDirtyState
}

// programSummariesOf lists the resident programs of the ledger, in
// instance-ID order.
func programSummariesOf(idx *index) []ProgramSummary {
	out := make([]ProgramSummary, 0, len(idx.ext.programs))
	for _, program := range idx.ext.programs {
		out = append(out, ProgramSummary{
			InstanceID:           program.InstanceID,
			EngineeringProjectID: program.EngineeringProjectID,
			Obligation:           program.Obligation,
			PairedTree:           program.PairedTree,
			Dirty:                programDirtyStateOf(program),
		})
	}
	slices.SortFunc(out, func(a, b ProgramSummary) int {
		switch {
		case a.InstanceID < b.InstanceID:
			return -1
		case a.InstanceID > b.InstanceID:
			return 1
		}
		return 0
	})
	return out
}

// programDirtyStateOf builds the dirty state of one program.
//
// The outstanding versions are the dirty versions the program carries. The
// high water is the counter of the versions and the saved through mark is
// the version the saves reached; neither of them moves when a save
// happens.
func programDirtyStateOf(program *programState) ProgramDirtyState {
	state := ProgramDirtyState{
		InstanceID:           program.InstanceID,
		EngineeringProjectID: program.EngineeringProjectID,
		State:                program.State,
		Paired:               program.State == programStateClean,
		High:                 program.High,
		SavedThrough:         program.SavedThrough,
		ResidentLoaded:       program.ResidentLoaded,
	}
	for version := range program.Outstanding {
		state.Outstanding = append(state.Outstanding, version)
	}
	for version := range program.Abandoned {
		state.Abandoned = append(state.Abandoned, version)
	}
	slices.Sort(state.Outstanding)
	slices.Sort(state.Abandoned)
	state.Clean = state.Paired && len(state.Outstanding) == 0
	return state
}

// clearVersions drops the cleared versions from the dirty state of the
// programs of one copy and moves their saved through mark.
//
// The high water never moves: a save does not reset the counter, and the
// versions that are still dirty stay dirty.
func (idx *index) clearVersions(copy CopyState, versions []uint64) {
	if len(versions) == 0 {
		return
	}
	highest := versions[0]
	for _, version := range versions {
		if version > highest {
			highest = version
		}
	}
	for _, program := range idx.ext.programs {
		if program.Copy.CopyID != copy.CopyID {
			continue
		}
		for _, version := range versions {
			delete(program.Outstanding, version)
		}
		if highest > program.SavedThrough {
			program.SavedThrough = highest
		}
	}
}

package fileversion

import (
	"context"
	"fmt"
	"slices"
)

// The loss of a resident program.
//
// A resident program can disappear without a complete verified export: the
// process died, the machine went down, the program was closed. What
// survives is the last paired point and the pre-images that were pinned
// before the program was dispatched.
//
// The disposition of the owner records that loss. The dirty versions the
// program carried are shown as unsaved and marked as abandoned by the
// decision; they are never listed among the cleared versions, and no new
// paired project is advertised. The recoverable data is retained.

// ProgramLossRequest is the request that records the loss of a resident
// program.
type ProgramLossRequest struct {
	// Obligation names the duty the program belongs to.
	Obligation ObligationID

	// SaveOp names the operation that owns the intent of the attempt.
	SaveOp OperationID

	// AttemptOp names the operation that owns the attempt of the save.
	AttemptOp OperationID

	// CredentialID names the credential of the attempt.
	CredentialID string

	// Copy is the copy the program ran on.
	Copy CopyState

	// Owner is the holder that owns the duty.
	Owner Owner

	// Program is the resident program that was lost.
	Program Program

	// Reason describes why the resident state was lost.
	Reason string

	// DecisionID names the decision of the owner.
	DecisionID string

	// Versions are the dirty versions the decision abandons. They stay
	// unsaved.
	Versions []uint64

	// Proof is the stop proof of the writers of the program. It is
	// required when the decision abandons versions.
	Proof *RecordRef
}

// ProgramLossOutcome is what the loss disposition offers.
//
// The last paired point and the retained pre-images are the material the
// owner can recover from. The abandoned versions are shown as unsaved.
type ProgramLossOutcome struct {
	// LastPairedNode is the node of the last paired point of the
	// program.
	LastPairedNode NodeID

	// LastPairedTree is the tree of the last paired point.
	LastPairedTree string

	// Retained are the pinned pre-images that survive the loss.
	Retained []PreparedPath

	// Abandoned are the versions the decision abandoned. They stay
	// unsaved.
	Abandoned []uint64

	// Unloaded reports that the resident slot is left unloaded.
	Unloaded bool
}

// LostResident records the loss of a resident program.
//
// The disposition keeps the recoverable data: the last paired point and
// the pre-images that were pinned before the program was dispatched. The
// versions the program carried are marked as abandoned by the decision
// and stay unsaved, the resident slot is left unloaded, and no new paired
// project is advertised.
func (s *Seat) LostResident(ctx context.Context, req ProgramLossRequest) (ProgramLossOutcome, error) {
	w := s.workspace
	if w == nil {
		return ProgramLossOutcome{}, fmt.Errorf("fileversion: the seat holds no workspace: %w", ErrInvalid)
	}
	if req.DecisionID == "" || req.Reason == "" {
		return ProgramLossOutcome{}, fmt.Errorf("fileversion: the loss names no decision or no reason: %w", ErrInvalid)
	}
	var out ProgramLossOutcome
	err := w.withProject(ctx, func(idx *index) error {
		program, ok := idx.ext.programs[req.Program.InstanceID]
		if !ok {
			return fmt.Errorf("fileversion: the program instance %q is not attached: %w",
				req.Program.InstanceID, ErrNotFound)
		}
		duty, ok := idx.ext.obligations[string(req.Obligation)]
		if !ok {
			return fmt.Errorf("fileversion: the duty %q is not open: %w", req.Obligation, ErrNotFound)
		}
		if len(req.Versions) > 0 && req.Proof == nil {
			return fmt.Errorf("fileversion: the loss abandons %d versions without a stop proof: %w",
				len(req.Versions), ErrStopUnconfirmed)
		}
		for _, version := range req.Versions {
			if !duty.Dirty[version] {
				return fmt.Errorf("fileversion: the version %d of the duty is not dirty: %w", version, ErrInvalid)
			}
			if !program.Outstanding[version] {
				return fmt.Errorf("fileversion: the version %d of the program is not outstanding: %w",
					version, ErrInvalid)
			}
		}
		retained := idx.preparedOf(string(req.SaveOp))
		refs := make([]RecordRef, 0, len(retained))
		for _, path := range retained {
			refs = append(refs, RecordRef{Op: preparedOpOf(string(req.SaveOp), path.Path), Step: "save_prepared"})
		}
		ask := &ProgramLossAsk{
			Project: w.project, Obligation: req.Obligation, AttemptOp: req.AttemptOp,
			CredentialID: req.CredentialID, Copy: req.Copy, Owner: req.Owner,
			Reason: req.Reason, ContentRef: program.PairedTree, DecisionID: req.DecisionID,
			Versions: req.Versions,
			JRefs:    refs,
			StopRefs: stopRefs(req.Proof),
		}
		op := OperationID(string(req.AttemptOp) + ":loss")
		if _, err := w.appendProgramRecord(op, ask,
			&ProgramLossOut{AtUTCns: timeNow().UnixNano()}, nil); err != nil {
			return err
		}
		out = ProgramLossOutcome{
			LastPairedTree: program.PairedTree,
			LastPairedNode: idx.ext.pairedNodeOf(program),
			Retained:       retained,
			Abandoned:      slices.Clone(req.Versions),
			Unloaded:       true,
		}
		return nil
	})
	if err != nil {
		return ProgramLossOutcome{}, err
	}
	return out, nil
}

// stopRefs lists the stop proofs of a loss.
func stopRefs(proof *RecordRef) []RecordRef {
	if proof == nil {
		return nil
	}
	return []RecordRef{*proof}
}

// preparedOpOf returns the operation of the preparation of one path.
func preparedOpOf(saveOp, path string) string {
	return saveOp + ":prepared:" + path
}

// pairedNodeOf returns the node of the last paired point of a program.
//
// The node is the one the program was attached with; a program without a
// paired point has none.
func (x *extIndex) pairedNodeOf(program *programState) NodeID {
	if program.PairedNode == 0 {
		return 0
	}
	return program.PairedNode
}

// preparedOf returns the pre-images that were pinned for one save.
//
// The preparations hold the pre-image of every approved path of the
// in-place save, and they survive the loss of the resident state.
func (idx *index) preparedOf(saveOp string) []PreparedPath {
	var paths []PreparedPath
	for key, r := range idx.receipts {
		if key.step != "save_prepared" {
			continue
		}
		var ask SavePreparedAsk
		if err := decodeCanonicalShape(r.ask, &ask); err != nil {
			continue
		}
		if string(ask.SaveOp) != saveOp {
			continue
		}
		paths = append(paths, PreparedPath{
			Path: ask.Path,
			J:    ask.J,
			Row:  PlanRow{Path: ask.Path, ExpectedF: ask.J},
		})
	}
	slices.SortFunc(paths, func(a, b PreparedPath) int {
		return slices.Compare([]string{a.Path}, []string{b.Path})
	})
	return paths
}

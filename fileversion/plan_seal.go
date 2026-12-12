package fileversion

// The seal of an approved plan.
//
// The host approves the rows of a call and the lane that acts on the call
// must name the same rows. The seal carries the digest over the canonical
// rows, so both sides agree on one digest without either of them carrying
// the encoding of the other.

import "fmt"

// SealPlanRows seals the approved rows of one plan.
//
// The rows are the approved parameters of one call: the paths it may
// touch and the state it expects to find there. The digest is computed
// over the rows as they are, so the order of the rows is part of the
// approval.
//
// An empty row list has no seal: the digest of nothing approves nothing.
func SealPlanRows(planID string, rows []PlanRow) (PlanSeal, error) {
	if len(rows) == 0 {
		return PlanSeal{}, fmt.Errorf("fileversion: the plan %q has no rows: %w", planID, ErrInvalid)
	}
	digest := planPartDigest(rows)
	if digest == "" {
		return PlanSeal{}, fmt.Errorf("fileversion: the rows of the plan %q cannot be encoded: %w", planID, ErrInvalid)
	}
	return PlanSeal{
		PlanID:    planID,
		PartCount: 1,
		RowCount:  uint64(len(rows)),
		Digest:    digest,
	}, nil
}

package fileversion

import "fmt"

// The save duty of the program lane: the intent that registers one unused
// attempt and the preparation that pins the image read from the disk.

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
	if ask.Mode == "inPlace" {
		// An in-place save needs a sealed target plan: the rows the
		// adapter may replace are the approved ones.
		if ask.PlanSeal == nil {
			return recordRefs{}, nil, fmt.Errorf("the in-place save names no sealed plan")
		}
		if err := idx.checkSeal(*ask.PlanSeal); err != nil {
			return recordRefs{}, nil, err
		}
	} else if ask.PlanSeal != nil {
		return recordRefs{}, nil, fmt.Errorf("the private export names a target plan")
	}
	if err := boundedList("the reservations of the save", len(ask.ReservationIDs)); err != nil {
		return recordRefs{}, nil, err
	}
	if ask.SavedThrough > ask.High {
		return recordRefs{}, nil, fmt.Errorf("the save covers the versions %d to %d", ask.SavedThrough, ask.High)
	}
	if err := checkSaveCredential(idx, ask); err != nil {
		return recordRefs{}, nil, err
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
		idx.ext.credentials[ask.Credential.CredentialID] = string(ask.AttemptOp)
		idx.addHolder(r.Op, "save_intent", r.Seq, refs, "the save intent holds its source")
	}, nil
}

// planSavePrepared pins the image that was read from the disk and synced. It
// cleans no dirty state.
func (idx *index) planSavePrepared(r record, ask *SavePreparedAsk, _ *SavePreparedOut) (recordRefs, func(), error) {
	if err := idx.requireOp(string(ask.SaveOp), "save_intent"); err != nil {
		return recordRefs{}, nil, err
	}
	intent, err := idx.intentOf(string(ask.SaveOp))
	if err != nil {
		return recordRefs{}, nil, err
	}
	// A preparation belongs to an in-place save: a private export writes
	// nowhere near the managed tree.
	if intent.mode != "inPlace" {
		return recordRefs{}, nil, fmt.Errorf("the preparation belongs to a %q save", intent.mode)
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
	// The preparation belongs to the attempt of the intent, and it
	// prepares the rows of the sealed plan.
	if !sameProgramIdentity(ask.Credential, intent.credential) {
		return recordRefs{}, nil, fmt.Errorf("the preparation names another attempt than the intent issued: %w",
			ErrProgramIdentityMismatch)
	}
	if !samePlanSeal(ask.PlanSeal, intent) {
		return recordRefs{}, nil, fmt.Errorf("the preparation names another plan than the intent sealed: %w",
			ErrInvalid)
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

// samePlanSeal reports whether a preparation names the plan the intent
// sealed.
//
// The seal is the digest over the approved rows: the preparation and the
// intent must agree on the very rows the adapter may replace.
func samePlanSeal(seal PlanSeal, intent programIntent) bool {
	if intent.planSeal == nil {
		return false
	}
	return seal.PlanID == intent.planSeal.PlanID &&
		seal.PartCount == intent.planSeal.PartCount &&
		seal.RowCount == intent.planSeal.RowCount &&
		seal.Digest == intent.planSeal.Digest
}

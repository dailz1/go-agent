package fileversion

import "fmt"

// The run lane holds the lifecycle of a managed run: its establishment, its
// exit and the session record a host expects to be written.

// runRecordPlanners maps the kinds of the run lane to their validation.
var runRecordPlanners = map[string]operationPlanner{
	"run_established": planOperation((*index).planRunEstablished),
	"run_exit":        planOperation((*index).planRunExit),
	"session_expect":  planOperation((*index).planSessionExpect),
}

// planRunEstablished proves that the invocation of an obligation started. It
// makes the opening result publishable and takes no reference.
func (idx *index) planRunEstablished(_ record, ask *RunEstablishedAsk, _ *RunEstablishedOut) (recordRefs, func(), error) {
	obligation, ok := idx.ext.obligations[string(ask.Obligation)]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("obligation %q is not open", ask.Obligation)
	}
	if obligation.Established {
		return recordRefs{}, nil, fmt.Errorf("obligation %q is already established", ask.Obligation)
	}
	switch ask.Witness {
	case "directRequest", "exitToken", "confirmedDurableStart":
	default:
		return recordRefs{}, nil, fmt.Errorf("unknown establishment witness %q", ask.Witness)
	}
	if _, err := idx.resolveRef(ask.StartRef); err != nil {
		return recordRefs{}, nil, err
	}
	return recordRefs{}, func() { obligation.Established = true }, nil
}

// planRunExit records the result of the joined invocation. It releases no
// seat and asserts nothing about writers outside the run.
func (idx *index) planRunExit(_ record, ask *RunExitAsk, _ *RunExitOut) (recordRefs, func(), error) {
	obligation, ok := idx.ext.obligations[string(ask.Obligation)]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("obligation %q is not open", ask.Obligation)
	}
	if !obligation.Established {
		return recordRefs{}, nil, fmt.Errorf("obligation %q has no established run", ask.Obligation)
	}
	if ask.Owner.HolderID != obligation.Owner.HolderID {
		return recordRefs{}, nil, fmt.Errorf("the exit comes from another holder")
	}
	if ask.ExitClass == "" {
		return recordRefs{}, nil, fmt.Errorf("the exit names no class")
	}
	return recordRefs{}, func() { obligation.Exited = true }, nil
}

// planSessionExpect declares an expected session write. It never claims that
// the write happened.
func (idx *index) planSessionExpect(_ record, ask *SessionExpectAsk, _ *SessionExpectOut) (recordRefs, func(), error) {
	if _, ok := idx.ext.obligations[string(ask.Obligation)]; !ok {
		return recordRefs{}, nil, fmt.Errorf("obligation %q is not open", ask.Obligation)
	}
	obligation := idx.ext.obligations[string(ask.Obligation)]
	if ask.RecordID == "" || ask.Kind == "" || ask.PayloadSHA256 == "" || ask.KernelRunID == "" {
		return recordRefs{}, nil, fmt.Errorf("the session expectation is incomplete")
	}
	if ask.HostRunNo != obligation.RunNo || ask.Thread != obligation.Thread {
		return recordRefs{}, nil, fmt.Errorf("the session expectation names run %d of thread %q, not run %d of thread %q",
			ask.HostRunNo, ask.Thread.ThreadID, obligation.RunNo, obligation.Thread.ThreadID)
	}
	return recordRefs{}, func() {}, nil
}

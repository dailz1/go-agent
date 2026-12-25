package fileversion

import "testing"

// ownerIndex files records in an index without the fold: the recovery
// reads the folded projection alone, so a test of how it reads a record
// needs the records and nothing else.
type ownerIndex struct {
	*index
	seq uint64
}

func newOwnerIndex() *ownerIndex {
	return &ownerIndex{index: newIndex()}
}

// record files one record under an operation and a kind.
func (o *ownerIndex) record(op, kind string, ask any) RecordRef {
	o.seq++
	raw, err := encodeCanonical(ask)
	if err != nil {
		panic(err)
	}
	o.receipts[receiptKey{op, kind}] = receipt{seq: o.seq, kind: kind, ask: raw}
	o.ext.records[recordKey(op, kind)] = recordInfo{Kind: kind, Seq: o.seq, Op: op, Step: kind}
	return RecordRef{Seq: o.seq, Op: op, Step: kind}
}

// hold marks the record of an operation and a kind as pending.
func (o *ownerIndex) hold(op, kind string) {
	o.addHolder(op, kind, o.seq, recordRefs{}, "held by the test")
}

func (o *ownerIndex) survey() *recoverySurvey {
	return &recoverySurvey{idx: o.index, project: operationProject, steps: map[string]*RecoveryStep{}}
}

// TestRecoveryChildrenByRecord holds the children of a request to the
// records that answer it: a lane or a preparation filed under any ID is a
// child, and one that answers another request is not.
func TestRecoveryChildrenByRecord(t *testing.T) {
	o := newOwnerIndex()
	request := o.record("op:b", "switch_request", SwitchRequestAsk{Project: operationProject})
	o.record("op:c", "switch_request", SwitchRequestAsk{Project: operationProject})
	o.record("lane-x", "dir_intent", DirIntentAsk{Project: operationProject, SourceRef: request})
	o.hold("lane-x", "dir_intent")
	o.record("op:b:lane", "dir_intent", DirIntentAsk{
		Project: operationProject, SourceRef: RecordRef{Op: "op:c", Step: "switch_request"},
	})
	o.hold("op:b:lane", "dir_intent")
	o.record("prep-x", "restore_prepared", RestorePreparedAsk{Project: operationProject, SourceRef: request})
	o.hold("prep-x", "restore_prepared")
	s := o.survey()
	if got := s.childrenOf("op:b", "dir_intent"); len(got) != 1 || got[0] != "lane-x" {
		t.Fatalf("the directory children of the request are %v, want the lane that answers it", got)
	}
	if got := s.childrenOf("op:b", "restore_prepared"); len(got) != 1 || got[0] != "prep-x" {
		t.Fatalf("the preparations of the request are %v, want the one that answers it", got)
	}
}

// TestRecoveryWriteOwnerByRecord holds a write to the call it names: the
// call a write belongs to is the owner the record carries, whatever ID
// the record was filed under.
func TestRecoveryWriteOwnerByRecord(t *testing.T) {
	o := newOwnerIndex()
	o.record("call-1", "prepared", PreparedAsk{Project: operationProject, Obligation: "duty-1"})
	o.record("w-1", "write_intent", WriteIntentAsk{Project: operationProject, OwnerOp: "call-1", Ordinal: 1})
	o.hold("w-1", "write_intent")
	s := o.survey()
	if got := s.owedCaptureOf("duty-1"); len(got) != 1 || got[0] != "w-1" {
		t.Fatalf("the captures owed by the duty are %v, want the write of the call", got)
	}
	s.surveyCapture([]pendingHolder{{Kind: "write_intent", Op: "w-1"}})
	step := s.steps["w-1\x00write_intent"]
	if step == nil || len(step.Prerequisites) != 1 || step.Prerequisites[0] != "call-1" {
		t.Fatalf("the step of the write is %+v, want the call as its prerequisite", step)
	}
}

// TestRecoveryStagedPlanByRecord holds a staged call to the plan that
// names it: the write plan of a call is found by the call it carries.
func TestRecoveryStagedPlanByRecord(t *testing.T) {
	o := newOwnerIndex()
	o.record("call-1", "prepared", PreparedAsk{Project: operationProject, Obligation: "duty-1"})
	o.record("plan-x", "write_plan", WritePlanAsk{Project: operationProject, CaptureOp: "call-1"})
	o.record("stop-1", "stopped", StoppedAsk{
		Project: operationProject, OwnerOp: "call-1", Proof: StopProof{Disposition: "neverStarted"},
	})
	s := o.survey()
	s.surveyStaged(pendingHolder{Kind: "prepared", Op: "call-1"})
	if step := s.steps["call-1\x00prepared"]; step == nil || step.Action != RecoveryAdvance {
		t.Fatalf("the staged call is %+v, want an advance: its stop and its plan are on record", step)
	}
}

// TestRecoveryForkByRecord holds a pending fork to the record it was
// filed under, and a preparation to the fork that names it.
func TestRecoveryForkByRecord(t *testing.T) {
	o := newOwnerIndex()
	o.record("call-1", "restore_prepared", RestorePreparedAsk{Project: operationProject})
	o.record("fork-x", "backup_line_pending", BackupLinePendingAsk{
		Project: operationProject, CaptureOp: "call-1", Copy: CopyState{CopyID: "copy-1", Generation: 1},
	})
	o.hold("fork-x", "backup_line_pending")
	s := o.survey()
	s.surveyPendingFork(pendingHolder{Kind: "backup_line_pending", Op: "fork-x"})
	if step := s.steps["fork-x\x00backup_line_pending"]; step == nil || step.Action != RecoveryAdvance {
		t.Fatalf("the pending fork is %+v, want an advance: its capture is a switch preparation", step)
	}
	s.surveyPrepared(pendingHolder{Kind: "restore_prepared", Op: "call-1"})
	step := s.steps["call-1\x00restore_prepared"]
	if step == nil || step.Action != RecoveryHold || len(step.Prerequisites) != 1 || step.Prerequisites[0] != "fork-x" {
		t.Fatalf("the preparation is %+v, want a hold on its pending fork", step)
	}
}

// TestRecoveryDirectionAndObservationByRecord holds a direction, the
// third states and the observation digest of a preparation to the records
// that name it.
func TestRecoveryDirectionAndObservationByRecord(t *testing.T) {
	o := newOwnerIndex()
	request := o.record("op:b", "switch_request", SwitchRequestAsk{Project: operationProject})
	prepared := o.record("prep-x", "restore_prepared", RestorePreparedAsk{Project: operationProject, SourceRef: request})
	o.record("dir-x", "restore_direction", RestoreDirectionAsk{
		Project: operationProject, PreparedRef: prepared, Direction: "reverse",
	})
	if got := o.directionOf("prep-x"); got != "dir-x" {
		t.Fatalf("the direction of the preparation is %q, want the record that names it", got)
	}
	o.record("plan-y", "plan_part", PlanPartAsk{
		Project: operationProject, OwnerOp: "op:b", PlanID: string(switchPlanOp("op:b")),
		Rows: []PlanRow{{Path: "a.txt"}},
	})
	observed := RestoreObservedAsk{Project: operationProject, OwnerRef: prepared, Row: 1, Side: ObserveSideThird}
	o.record("obs-x", "restore_observed", observed)
	// An observation filed under the conventional name of the preparation
	// that names another preparation.
	o.record("prep-x:observe:1", "restore_observed", RestoreObservedAsk{
		Project: operationProject, OwnerRef: RecordRef{Op: "op:other", Step: "restore_prepared"},
		Row: 2, Side: ObserveSideThird,
	})
	paths, reasons := o.survey().thirdStatesOf("prep-x")
	if len(paths) != 1 || paths[0] != "a.txt" || len(reasons) != 1 || reasons[0] != ReportThirdState {
		t.Fatalf("the third states of the preparation are %v / %v, want the row that names it", paths, reasons)
	}
	// The digest holds the observations that name the preparation and
	// nothing else: an index with the same observation alone agrees.
	ref := newOwnerIndex()
	ref.record("prep-x", "restore_prepared", RestorePreparedAsk{Project: operationProject, SourceRef: request})
	ref.record("obs-x", "restore_observed", observed)
	if o.observationDigest("prep-x") != ref.observationDigest("prep-x") {
		t.Fatal("the digest of the preparation holds an observation that names another preparation")
	}
}

// TestRecoveryPendingOrderByKind orders the pending holders of one
// operation by kind.
func TestRecoveryPendingOrderByKind(t *testing.T) {
	o := newOwnerIndex()
	for _, kind := range []string{"write_intent", "stopped", "dir_handoff"} {
		o.record("op:x", kind, StoppedAsk{Project: operationProject})
		o.hold("op:x", kind)
	}
	holders := o.survey().pending()
	for i, kind := range []string{"dir_handoff", "stopped", "write_intent"} {
		if i >= len(holders) || holders[i].Kind != kind || holders[i].Op != "op:x" {
			t.Fatalf("the pending holder %d is %+v, want the holders ordered by operation and kind", i, holders)
		}
	}
}

package fileversion

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
)

// The managed load of a resident program.
//
// The tests below cover the durable intent, the live verification of the
// target, the evidence the committer receives, the crash of the load and
// the refusals of the load.

// loadFakeProgram is the resident program of the load tests.
//
// It answers the live status, loads the target when it is asked to, and
// it can pause at a named point so a test can look at the durable state
// while the load is in flight.
type loadFakeProgram struct {
	// program is the identity of the instance.
	program Program

	// loaded is the content hash the instance holds.
	loaded string

	// instanceID and projectID are what the status reports. They differ
	// from the program when the test wants the status of another
	// instance.
	instanceID string
	projectID  string

	// unsaved reports unsaved changes in the status.
	unsaved bool

	// state is the state the status reports.
	state string

	// fault is the fault of the receipt.
	fault string

	// loads counts the loads the program was asked for.
	loads atomic.Int64

	// onLoad runs inside the load, before the receipt is built.
	onLoad func()

	// onStatus runs inside the status query, before the answer is built.
	onStatus func()

	// entered is closed when the load reaches the pause point.
	entered chan struct{}

	// pause blocks the load until the test releases it.
	pause chan struct{}

	// pauseAfter blocks the load after the receipt was built, before it
	// is handed over.
	pauseAfter chan struct{}

	// lost is the error the load reports instead of a receipt.
	lost error
}

// Status answers the live state of the instance.
func (p *loadFakeProgram) Status(_ context.Context, query ProgramQuery) (ProgramStatus, error) {
	if p.onStatus != nil {
		p.onStatus()
	}
	instance := p.instanceID
	if instance == "" {
		instance = p.program.InstanceID
	}
	project := p.projectID
	if project == "" {
		project = p.program.EngineeringProjectID
	}
	state := p.state
	if state == "" {
		state = ProgramStateUnused
	}
	return ProgramStatus{
		InstanceID:            instance,
		EngineeringProjectID:  project,
		State:                 state,
		OpenedHash:            p.loaded,
		HasUnsavedChanges:     p.unsaved,
		OperationID:           query.AttemptOp,
		InstanceStateRevision: 1,
	}, nil
}

// Save is not part of a load.
func (p *loadFakeProgram) Save(_ context.Context, _ SaveRequest) (SaveReceipt, error) {
	return SaveReceipt{}, errors.New("the fake program does not save")
}

// Load opens the target of the credential in the program.
func (p *loadFakeProgram) Load(_ context.Context, req LoadRequest) (LoadReceipt, error) {
	p.loads.Add(1)
	if p.onLoad != nil {
		p.onLoad()
	}
	if p.entered != nil {
		close(p.entered)
	}
	if p.pause != nil {
		<-p.pause
	}
	if p.lost != nil {
		return LoadReceipt{}, p.lost
	}
	receipt := LoadReceipt{
		ProgramReceipt: ProgramReceipt{
			Credential:                 req.Credential,
			Action:                     programLoadAction,
			ActualInstanceID:           p.program.InstanceID,
			ActualEngineeringProjectID: p.program.EngineeringProjectID,
			ActualDirtyVersion:         req.Credential.DirtyVersion,
			Outcome:                    "complete",
			FilesTree:                  req.Credential.ExpectedHash,
			ActualHash:                 req.Credential.ExpectedHash,
			InstanceStateRevision:      1,
		},
		OpenedHash:        req.Credential.ExpectedHash,
		HasUnsavedChanges: false,
		OperationState:    "complete",
	}
	switch p.fault {
	case "instance":
		receipt.ActualInstanceID = "prog-other"
	case "project":
		receipt.ActualEngineeringProjectID = "eng-other"
	case "hash":
		receipt.OpenedHash = "0000000000000000000000000000000000000000000000000000000000000000"
	case "unsaved":
		receipt.HasUnsavedChanges = true
	case "outcome":
		receipt.Outcome = "failed"
	case "state":
		receipt.OperationState = ProgramStateUnknown
	}
	if p.pauseAfter != nil {
		<-p.pauseAfter
	}
	return receipt, nil
}

// loadProgramFixture is a managed workspace with a run duty, a boundary
// duty, a resident program, a target version and the restore preparation
// of a switch.
type loadProgramFixture struct {
	*workspaceFixture
	seat       *Seat
	obligation ObligationID
	boundary   ObligationID
	owner      Owner
	state      CopyState
	base       VersionRef
	program    Program
	targetV    VersionRef
	tree       string
	plan       []PlanRow
	stopProof  RecordRef
	prepareRef RecordRef
}

// newLoadProgramFixture builds the fixture.
func newLoadProgramFixture(t *testing.T) *loadProgramFixture {
	t.Helper()
	f := newWorkspaceFixture(t)
	state := CopyState{
		CopyID:         "copy-1",
		RegistrationID: f.workspace.Registration().RegistrationID,
		Generation:     1,
	}
	thread := ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}
	seat, err := f.workspace.Acquire(t.Context(), AdmissionRequest{
		CopyID: "copy-1", Thread: thread, Mode: "write",
	})
	requireOK(t, err)
	t.Cleanup(func() { _ = seat.Release(t.Context()) })
	base := VersionRef{LineID: f.line, NodeID: f.node}
	owner := Owner{HolderID: "holder-1", ClaimEpoch: 1}
	duty, err := f.workspace.BeginRun(t.Context(), RunObligationRequest{
		Operation: "op:ob-load", Seat: seat, Obligation: "ob-load",
		Thread: thread, Copy: state, Version: base, Owner: owner, Mode: "managed",
		ThreadHead: base, PrepareOp: OpeningOperation("ob-load"), SaveOp: SaveOperation("ob-load"),
	})
	requireOK(t, err)
	_, err = f.workspace.RecordExecution(t.Context(), ExecutionRecord{
		Operation: "op:ob-load:established", Obligation: duty.Obligation, Kind: "established",
		Owner: owner, Start: duty.Start, Witness: "directRequest", KernelRunID: "run-1",
	})
	requireOK(t, err)
	_, err = f.workspace.RecordExecution(t.Context(), ExecutionRecord{
		Operation: "op:ob-load:exit", Obligation: duty.Obligation, Kind: "exit",
		Owner: owner, ExitClass: "completed", LastC: state,
	})
	requireOK(t, err)
	// The boundary duty of the switch source shares the seat of the run.
	appendRecord(t, f.store, "op:boundary", &BoundaryOpenAsk{
		Project: operationProject, Obligation: "ob-boundary", ParentO: &duty.Obligation,
		Purpose: "switchSource", Copy: state, Version: base,
		Thread: &thread, Owner: owner, SaveOp: "op:save", LoadOp: "op:load",
	}, &BoundaryOpenOut{AtUTCns: 10, HostRunNo: duty.HostRunNo})
	program := Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"}
	appendRecord(t, f.store, "op:attach", &ProgramAttachAsk{
		Project: operationProject, Obligation: "ob-boundary", Copy: state,
		Program: program, State: programStateClean,
		PairedNode: &base.NodeID, PairedTree: f.tree,
	}, &ProgramAttachOut{AtUTCns: 11})
	// The stop proof of the writers of the program.
	appendRecord(t, f.store, "op:stopped", &StoppedAsk{
		Project: operationProject, OwnerOp: "op:ob-load", Copy: state,
		Proof: StopProof{
			Stop: StopEvidence{
				Method: "cgroup", IssuerID: "host", InstanceID: "inst-1",
				ExecutionDomain: "domain-1", ArmID: "arm-1", OperationID: "op:ob-load",
				Copy: state,
			},
			Disposition: "joined", SealID: "seal-1", LastWriteOrdinal: 1,
		},
	}, &StoppedOut{AtUTCns: 12})
	// The target of the switch is a version after the source.
	target := commitNode(t, f.store, "op:target", NodeRequest{
		Line: f.line, Parent: f.node,
		Changes: []Change{blobChange("a.txt", "three", 0o644)},
	})
	tree := nodeTreeHash(t, f.store, target.ID)
	content := ContentID([]byte("three"))
	plan := []PlanRow{{
		Path:           "a.txt",
		AllowedActions: []string{"replace"},
		ExpectedF:      FileState{Type: fileTypeRegular, Blob: &content, Size: 5, Mode: 0o644},
		DesiredF:       &FileState{Type: fileTypeRegular, Blob: &content, Size: 5, Mode: 0o644},
		MaxNewBytes:    1 << 20,
	}}
	seal, err := SealPlanRows("plan-1", plan)
	requireOK(t, err)
	// The preparation of the switch lane demands the load of the target.
	appendRecord(t, f.store, "op:prepared", &RestorePreparedAsk{
		Project:   operationProject,
		SourceRef: holderRef(t, f.store, "op:attach", "program_attach"),
		SourceC:   state, OldG: 1, NewG: 2, P: f.node,
		TargetV: VersionRef{LineID: f.line, NodeID: target.ID},
		Selection: Selection{Action: "whole", Route: "lineHead",
			TargetV: VersionRef{LineID: f.line, NodeID: target.ID}},
		SourceScope: Scope{MaxFileBytes: 1 << 20}, TargetScope: Scope{MaxFileBytes: 1 << 20},
		Seal: seal, SiteBeforeTree: f.tree,
		ResultI: &NodeImage{Kind: "existing", NodeID: target.ID, Tree: tree},
		ProgramRequirement: &ProgramRequirement{
			OperationID: "op:load", Target: "eng-1", Hash: tree,
		},
	}, &RestorePreparedOut{AtUTCns: 13, SpareLine: 1, NewLine: 2})
	return &loadProgramFixture{
		workspaceFixture: f,
		seat:             seat,
		obligation:       duty.Obligation,
		boundary:         "ob-boundary",
		owner:            owner,
		state:            state,
		base:             base,
		program:          program,
		targetV:          VersionRef{LineID: f.line, NodeID: target.ID},
		tree:             tree,
		plan:             plan,
		stopProof:        holderRef(t, f.store, "op:stopped", "stopped"),
		prepareRef:       holderRef(t, f.store, "op:prepared", "restore_prepared"),
	}
}

// loadRequest builds the request of one managed load.
func (f *loadProgramFixture) loadRequest(t *testing.T, adapter ProgramAdapter) ManagedLoadRequest {
	t.Helper()
	return ManagedLoadRequest{
		Obligation:         f.boundary,
		LoadOp:             "op:load",
		ParentSwitchOp:     "op:prepared",
		AttemptOp:          "op:attempt",
		Owner:              f.owner,
		Copy:               f.state,
		SourceV:            f.base,
		SourceHigh:         1,
		SourceSavedThrough: 1,
		TargetC:            f.state,
		TargetV:            f.targetV,
		TargetProgram:      f.program,
		ExpectedTree:       f.tree,
		Plan:               f.plan,
		Adapter:            adapter,
		RestoreRef:         f.prepareRef,
		Proof:              f.stopProof,
	}
}

// copyState returns the state of the registered copy.
func (f *loadProgramFixture) copyState(t *testing.T) (uint64, NodeID, Expectation) {
	t.Helper()
	var generation uint64
	var node NodeID
	var expectation Expectation
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		state := idx.ext.copies["copy-1"]
		generation = state.Generation
		node = state.Node
		expectation = idx.ext.threads[threadKey(ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"})]
		return nil
	}))
	return generation, node, expectation
}

// programDirty returns the dirty state of the program of the fixture.
func (f *loadProgramFixture) programDirty(t *testing.T) ProgramDirtyState {
	t.Helper()
	ledger, err := f.workspace.ReadLedger(t.Context())
	requireOK(t, err)
	for _, program := range ledger.Programs {
		if program.InstanceID == f.program.InstanceID {
			return program.Dirty
		}
	}
	t.Fatal("the program of the fixture is not attached")
	return ProgramDirtyState{}
}

// issuedCredentials returns the credentials the ledger holds.
func (f *loadProgramFixture) issuedCredentials(t *testing.T) map[string]string {
	t.Helper()
	issued := map[string]string{}
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		for id, attempt := range idx.ext.credentials {
			issued[id] = attempt
		}
		return nil
	}))
	return issued
}

// putTargetOnDisk writes the target content into the managed directory.
//
// The file on the disk looks like the target. It proves nothing: the load
// asks the program.
func (f *loadProgramFixture) putTargetOnDisk(t *testing.T) {
	t.Helper()
	path := filepath.Join(f.root, "a.txt")
	requireOK(t, os.WriteFile(path, []byte("three"), 0o644))
}

// TestLoadProgramLoadsTargetAndKeepsBinding covers the happy path: the
// load produces the evidence the committer needs and the binding stays at
// the source.
func TestLoadProgramLoadsTargetAndKeepsBinding(t *testing.T) {
	f := newLoadProgramFixture(t)
	adapter := &loadFakeProgram{program: f.program}
	generation, node, expectation := f.copyState(t)

	evidence, err := f.seat.LoadProgram(t.Context(), f.loadRequest(t, adapter))
	requireOK(t, err)

	if adapter.loads.Load() != 1 {
		t.Fatalf("the program was asked to load %d times, want 1", adapter.loads.Load())
	}
	if evidence.Load.Method != programLoadLoaded {
		t.Fatalf("the evidence names the method %q, want %q", evidence.Load.Method, programLoadLoaded)
	}
	if evidence.Load.VerifiedTree != f.tree {
		t.Fatalf("the evidence names the tree %q, want %q", evidence.Load.VerifiedTree, f.tree)
	}
	if evidence.Load.Credential.Program != f.program {
		t.Fatalf("the evidence names the program %v, want %v", evidence.Load.Credential.Program, f.program)
	}
	if evidence.Load.Credential.TargetNode == nil || *evidence.Load.Credential.TargetNode != f.targetV.NodeID {
		t.Fatalf("the evidence names the target node %v, want %v",
			evidence.Load.Credential.TargetNode, f.targetV.NodeID)
	}
	if evidence.Receipt == nil || evidence.Receipt.ActualInstanceID != f.program.InstanceID {
		t.Fatalf("the evidence carries no receipt of the instance %q", f.program.InstanceID)
	}
	if evidence.Load.ReceiptOrStatusBlob != ContentID(evidence.Blob) {
		t.Fatalf("the evidence names the blob %q, the bytes hash to %q",
			evidence.Load.ReceiptOrStatusBlob, ContentID(evidence.Blob))
	}
	if evidence.Load.IntentRef.Step != "load_intent" {
		t.Fatalf("the evidence names the intent %v, want the load intent", evidence.Load.IntentRef)
	}
	// The binding, the generation and the thread expectation are still
	// the source's: this side does not commit them.
	after, moved, afterExpectation := f.copyState(t)
	if after != generation || moved != node {
		t.Fatalf("the copy moved to the generation %d and the node %v, want %d and %v",
			after, moved, generation, node)
	}
	if afterExpectation != expectation {
		t.Fatalf("the thread expectation moved to %v, want %v", afterExpectation, expectation)
	}
}

// TestLoadIntentDurableBeforeInvoke holds that the load intent is durable
// before the program is asked to load, and that the credential is redeemed
// before the side effect of the program.
func TestLoadIntentDurableBeforeInvoke(t *testing.T) {
	f := newLoadProgramFixture(t)
	adapter := &loadFakeProgram{program: f.program}
	adapter.onLoad = func() {
		requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
			if _, ok := idx.ext.records[recordKey("op:load", "load_intent")]; !ok {
				t.Error("the program was asked to load before the load intent was committed")
			}
			if _, ok := idx.ext.records[recordKey("op:load:start", "program_start")]; !ok {
				t.Error("the program was asked to load before its credential was redeemed")
			}
			return nil
		}))
	}
	_, err := f.seat.LoadProgram(t.Context(), f.loadRequest(t, adapter))
	requireOK(t, err)
	if adapter.loads.Load() != 1 {
		t.Fatalf("the program was asked to load %d times, want 1", adapter.loads.Load())
	}
}

// TestLoadRequiresLiveTargetAndAtomicBinding holds that the load needs a
// live proof of the target and that it never publishes the target before
// the proof.
func TestLoadRequiresLiveTargetAndAtomicBinding(t *testing.T) {
	t.Run("the files on the disk are no proof", func(t *testing.T) {
		f := newLoadProgramFixture(t)
		f.putTargetOnDisk(t)
		adapter := &loadFakeProgram{program: f.program}
		evidence, err := f.seat.LoadProgram(t.Context(), f.loadRequest(t, adapter))
		requireOK(t, err)
		if adapter.loads.Load() != 1 {
			t.Fatalf("the program was asked to load %d times, want 1: the files on the disk are no proof",
				adapter.loads.Load())
		}
		if evidence.Load.Method != programLoadLoaded {
			t.Fatalf("the evidence names the method %q, want %q", evidence.Load.Method, programLoadLoaded)
		}
	})
	t.Run("the status of another instance is no proof", func(t *testing.T) {
		f := newLoadProgramFixture(t)
		adapter := &loadFakeProgram{program: f.program, instanceID: "prog-other", loaded: f.tree}
		evidence, err := f.seat.LoadProgram(t.Context(), f.loadRequest(t, adapter))
		requireOK(t, err)
		if adapter.loads.Load() != 1 {
			t.Fatalf("the program was asked to load %d times, want 1: the status of another instance is no proof",
				adapter.loads.Load())
		}
		if evidence.Load.Method != programLoadLoaded {
			t.Fatalf("the evidence names the method %q, want %q", evidence.Load.Method, programLoadLoaded)
		}
	})
	t.Run("the target is not published before the proof", func(t *testing.T) {
		f := newLoadProgramFixture(t)
		adapter := &loadFakeProgram{program: f.program}
		generation, node, _ := f.copyState(t)
		_, err := f.seat.LoadProgram(t.Context(), f.loadRequest(t, adapter))
		requireOK(t, err)
		after, moved, _ := f.copyState(t)
		if after != generation || moved != node {
			t.Fatalf("the copy moved to the generation %d and the node %v, want %d and %v",
				after, moved, generation, node)
		}
	})
	t.Run("the source instance is not reused for another directory", func(t *testing.T) {
		f := newLoadProgramFixture(t)
		f.registerCopy(t, "copy-2", 2)
		adapter := &loadFakeProgram{program: f.program}
		req := f.loadRequest(t, adapter)
		req.Copy = CopyState{
			CopyID:         "copy-2",
			RegistrationID: f.workspace.Registration().RegistrationID,
			Generation:     1,
		}
		req.TargetC = req.Copy
		_, err := f.seat.LoadProgram(t.Context(), req)
		requireError(t, err, ErrProgramIdentityMismatch)
		if adapter.loads.Load() != 0 {
			t.Fatalf("the program was asked to load %d times, want 0", adapter.loads.Load())
		}
		// The source instance stays with the copy it belongs to.
		requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
			program := idx.ext.programs[f.program.InstanceID]
			if program.Copy.CopyID != "copy-1" {
				t.Errorf("the program %q moved to the copy %q", program.InstanceID, program.Copy.CopyID)
			}
			return nil
		}))
	})
}

// TestLoadSkipsOnlyWhenTheLiveStatusProvesTheTarget holds that the load
// is skipped only when the live status proves the target.
func TestLoadSkipsOnlyWhenTheLiveStatusProvesTheTarget(t *testing.T) {
	t.Run("the live status proves the target", func(t *testing.T) {
		f := newLoadProgramFixture(t)
		adapter := &loadFakeProgram{program: f.program, loaded: f.tree}
		evidence, err := f.seat.LoadProgram(t.Context(), f.loadRequest(t, adapter))
		requireOK(t, err)
		if adapter.loads.Load() != 0 {
			t.Fatalf("the program was asked to load %d times, want 0", adapter.loads.Load())
		}
		if evidence.Load.Method != programLoadAlreadyOpen {
			t.Fatalf("the evidence names the method %q, want %q", evidence.Load.Method, programLoadAlreadyOpen)
		}
		if evidence.Status == nil {
			t.Fatal("the evidence carries no status")
		}
		// The credential of the skipped attempt was never redeemed.
		requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
			if _, ok := idx.ext.consumed[evidence.Load.Credential.CredentialID]; ok {
				t.Error("the credential of the skipped attempt was redeemed")
			}
			return nil
		}))
	})
	t.Run("unsaved changes are no proof", func(t *testing.T) {
		f := newLoadProgramFixture(t)
		adapter := &loadFakeProgram{program: f.program, loaded: f.tree, unsaved: true}
		evidence, err := f.seat.LoadProgram(t.Context(), f.loadRequest(t, adapter))
		requireOK(t, err)
		if adapter.loads.Load() != 1 {
			t.Fatalf("the program was asked to load %d times, want 1", adapter.loads.Load())
		}
		if evidence.Load.Method != programLoadLoaded {
			t.Fatalf("the evidence names the method %q, want %q", evidence.Load.Method, programLoadLoaded)
		}
	})
	t.Run("another content hash is no proof", func(t *testing.T) {
		f := newLoadProgramFixture(t)
		adapter := &loadFakeProgram{program: f.program, loaded: "0000000000000000000000000000000000000000000000000000000000000000"}
		evidence, err := f.seat.LoadProgram(t.Context(), f.loadRequest(t, adapter))
		requireOK(t, err)
		if adapter.loads.Load() != 1 {
			t.Fatalf("the program was asked to load %d times, want 1", adapter.loads.Load())
		}
		if evidence.Load.Method != programLoadLoaded {
			t.Fatalf("the evidence names the method %q, want %q", evidence.Load.Method, programLoadLoaded)
		}
	})
}

// TestLoadRefusesAnUnbelievableReceipt holds that a receipt of another
// attempt, a receipt of another instance and a receipt that holds another
// hash change nothing.
func TestLoadRefusesAnUnbelievableReceipt(t *testing.T) {
	cases := []struct {
		name  string
		fault string
		want  error
	}{
		{name: "another instance", fault: "instance", want: ErrProgramIdentityMismatch},
		{name: "another engineering project", fault: "project", want: ErrProgramIdentityMismatch},
		{name: "another hash", fault: "hash", want: ErrLoadUnconfirmed},
		{name: "unsaved changes", fault: "unsaved", want: ErrLoadUnconfirmed},
		{name: "a failed load", fault: "outcome", want: ErrLoadUnconfirmed},
		{name: "a lost operation", fault: "state", want: ErrLoadUnconfirmed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newLoadProgramFixture(t)
			adapter := &loadFakeProgram{program: f.program, fault: tc.fault}
			_, err := f.seat.LoadProgram(t.Context(), f.loadRequest(t, adapter))
			requireError(t, err, tc.want)
			// The binding stays at the source and the load stays pending.
			generation, node, _ := f.copyState(t)
			if generation != 1 || node != f.node {
				t.Fatalf("the copy moved to the generation %d and the node %v", generation, node)
			}
			if !slices.Contains(pendingHolderKinds(t, f.store), "load_intent") {
				t.Fatal("the load is not pending any more")
			}
		})
	}
}

// TestLoadSkipRefusedWhileTheInstanceHoldsDirt holds that the load is not
// skipped while the ledger holds an unresolved dirty version of the target
// instance.
//
// The dirty version is admitted while the live status is asked: the window
// between the load intent and the skip decision. The status otherwise
// proves the target, and the ledger contradicts it.
func TestLoadSkipRefusedWhileTheInstanceHoldsDirt(t *testing.T) {
	f := newLoadProgramFixture(t)
	adapter := &loadFakeProgram{program: f.program, loaded: f.tree}
	adapter.onStatus = func() {
		version, err := f.seat.MarkDirty(t.Context(), DirtyRequest{
			Obligation: f.boundary, Program: f.program, CausingOp: "op:cause", Copy: f.state,
		})
		requireOK(t, err)
		if version.Version != 2 {
			t.Errorf("the program carries the version %d, want 2", version.Version)
		}
	}
	evidence, err := f.seat.LoadProgram(t.Context(), f.loadRequest(t, adapter))
	if err == nil {
		t.Fatalf("the load answered %q while the ledger holds unresolved dirt", evidence.Load.Method)
	}
	requireError(t, err, ErrLoadUnconfirmed)
	if adapter.loads.Load() != 0 {
		t.Fatalf("the program was asked to load %d times, want 0", adapter.loads.Load())
	}
	// The dirt of the instance survived the refusal.
	dirty := f.programDirty(t)
	if dirty.High != 2 || len(dirty.Outstanding) != 1 {
		t.Fatalf("the dirty state of the program is %d with %d outstanding versions, want 2 with one",
			dirty.High, len(dirty.Outstanding))
	}
	// The load stays pending and the binding stays at the source.
	f.assertLoadPending(t)
}

// TestNoMixedForkOrLoad holds that a load moves nothing: the after-image,
// the duty, the dirt and the usable credentials are all where they were.
func TestNoMixedForkOrLoad(t *testing.T) {
	f := newLoadProgramFixture(t)
	adapter := &loadFakeProgram{program: f.program}
	generation, node, expectation := f.copyState(t)
	before := f.programDirty(t)
	issued := f.issuedCredentials(t)

	_, err := f.seat.LoadProgram(t.Context(), f.loadRequest(t, adapter))
	requireOK(t, err)

	after, moved, afterExpectation := f.copyState(t)
	if after != generation || moved != node {
		t.Fatalf("the copy moved to the generation %d and the node %v, want %d and %v",
			after, moved, generation, node)
	}
	if afterExpectation != expectation {
		t.Fatalf("the thread expectation moved to %v, want %v", afterExpectation, expectation)
	}
	dirty := f.programDirty(t)
	if dirty.High != before.High || dirty.SavedThrough != before.SavedThrough {
		t.Fatalf("the dirty interval of the program moved to %d to %d, want %d to %d",
			dirty.SavedThrough, dirty.High, before.SavedThrough, before.High)
	}
	if len(dirty.Outstanding) != 0 {
		t.Fatalf("the program holds %d outstanding versions, want none", len(dirty.Outstanding))
	}
	// The credentials of the source are still usable: the load issued one
	// of its own and revoked none.
	afterIssued := f.issuedCredentials(t)
	for id, attempt := range issued {
		if afterIssued[id] != attempt {
			t.Errorf("the credential %q moved from the attempt %q to %q", id, attempt, afterIssued[id])
		}
	}
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		for id := range idx.ext.retired {
			if _, ok := issued[id]; ok {
				t.Errorf("the load retired the credential %q of the source", id)
			}
		}
		return nil
	}))
	t.Run("the dirt of the source is never discarded", func(t *testing.T) {
		f := newLoadProgramFixture(t)
		version, err := f.seat.MarkDirty(t.Context(), DirtyRequest{
			Obligation: f.boundary, Program: f.program, CausingOp: "op:cause", Copy: f.state,
		})
		requireOK(t, err)
		if version.Version != 2 {
			t.Fatalf("the program carries the version %d, want 2", version.Version)
		}
		adapter := &loadFakeProgram{program: f.program}
		req := f.loadRequest(t, adapter)
		req.SourceHigh = version.Version
		_, err = f.seat.LoadProgram(t.Context(), req)
		requireError(t, err, ErrLoadUnconfirmed)
		if adapter.loads.Load() != 0 {
			t.Fatalf("the program was asked to load %d times, want 0", adapter.loads.Load())
		}
		dirty := f.programDirty(t)
		if dirty.High != version.Version || len(dirty.Outstanding) != 1 {
			t.Fatalf("the dirty state of the program is %d with %d outstanding versions, want %d with one",
				dirty.High, len(dirty.Outstanding), version.Version)
		}
	})
}

// TestLoadProducesProofWithoutCommittingBinding holds that the load hands
// the proof to the committer and commits no binding of its own.
func TestLoadProducesProofWithoutCommittingBinding(t *testing.T) {
	f := newLoadProgramFixture(t)
	adapter := &loadFakeProgram{program: f.program}
	generation, node, expectation := f.copyState(t)

	evidence, err := f.seat.LoadProgram(t.Context(), f.loadRequest(t, adapter))
	requireOK(t, err)

	if evidence.Load.Method != programLoadLoaded {
		t.Fatalf("the evidence names the method %q, want %q", evidence.Load.Method, programLoadLoaded)
	}
	if evidence.Load.InstanceStateRevision == 0 {
		t.Fatal("the evidence carries no revision of the instance state")
	}
	if evidence.Load.VerifiedTree != f.tree {
		t.Fatalf("the evidence names the tree %q, want %q", evidence.Load.VerifiedTree, f.tree)
	}
	if evidence.Load.Credential.HostRunNo == 0 {
		t.Fatal("the evidence carries no host run number")
	}
	if evidence.Load.Credential.OperationID != "op:attempt" {
		t.Fatalf("the evidence names the operation %q, want %q",
			evidence.Load.Credential.OperationID, "op:attempt")
	}
	// The binding is still the source's and the load is still pending:
	// the committer installs the evidence in its own frame.
	after, moved, afterExpectation := f.copyState(t)
	if after != generation || moved != node {
		t.Fatalf("the copy moved to the generation %d and the node %v, want %d and %v",
			after, moved, generation, node)
	}
	if afterExpectation != expectation {
		t.Fatalf("the thread expectation moved to %v, want %v", afterExpectation, expectation)
	}
	if !slices.Contains(pendingHolderKinds(t, f.store), "load_intent") {
		t.Fatal("the load is not pending any more")
	}
}

// TestLoadPendingKeepsTheSourceBinding covers the pause points of the fake
// program: a load that is in flight, a load that pauses before the
// confirmation and a lost instance. Every one of them leaves the load
// pending and the source binding where it was.
func TestLoadPendingKeepsTheSourceBinding(t *testing.T) {
	t.Run("the load is in flight", func(t *testing.T) {
		f := newLoadProgramFixture(t)
		adapter := &loadFakeProgram{
			program: f.program,
			entered: make(chan struct{}),
			pause:   make(chan struct{}),
		}
		done := make(chan error, 1)
		go func() {
			_, err := f.seat.LoadProgram(t.Context(), f.loadRequest(t, adapter))
			done <- err
		}()
		<-adapter.entered
		f.assertLoadPending(t)
		close(adapter.pause)
		requireOK(t, <-done)
	})
	t.Run("the load pauses before the confirmation", func(t *testing.T) {
		f := newLoadProgramFixture(t)
		adapter := &loadFakeProgram{
			program:    f.program,
			entered:    make(chan struct{}),
			pauseAfter: make(chan struct{}),
		}
		done := make(chan error, 1)
		go func() {
			_, err := f.seat.LoadProgram(t.Context(), f.loadRequest(t, adapter))
			done <- err
		}()
		<-adapter.entered
		f.assertLoadPending(t)
		close(adapter.pauseAfter)
		requireOK(t, <-done)
	})
	t.Run("the instance is lost", func(t *testing.T) {
		f := newLoadProgramFixture(t)
		adapter := &loadFakeProgram{program: f.program, lost: errors.New("the program was lost")}
		_, err := f.seat.LoadProgram(t.Context(), f.loadRequest(t, adapter))
		if err == nil {
			t.Fatal("the load of a lost program succeeded")
		}
		f.assertLoadPending(t)
	})
}

// assertLoadPending holds that the load is pending and that the binding
// stayed at the source, also after the repository was reopened.
func (f *loadProgramFixture) assertLoadPending(t *testing.T) {
	t.Helper()
	generation, node, _ := f.copyState(t)
	if generation != 1 || node != f.node {
		t.Fatalf("the copy moved to the generation %d and the node %v", generation, node)
	}
	reopened, err := Open(t.Context(), f.repo)
	requireOK(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	if !slices.Contains(pendingHolderKinds(t, reopened), "load_intent") {
		t.Fatal("the reopened repository does not hold the pending load")
	}
	requireOK(t, reopened.withReadIndex(t.Context(), func(idx *index) error {
		state := idx.ext.copies["copy-1"]
		if state.Generation != 1 || state.Node != f.node {
			t.Errorf("the reopened copy moved to the generation %d and the node %v",
				state.Generation, state.Node)
		}
		return nil
	}))
}

// waitForPause waits until the fake program reached its pause point.
func waitForPause(t *testing.T, adapter *loadFakeProgram) {
	t.Helper()
	<-adapter.entered
}

package fileversion

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The managed save of a resident program.
//
// The tests below cover the two save paths, the launch gate, the late
// receipt, the paired commit and the loss of the resident state.

// fakeProgram is the resident program of the tests.
//
// It writes the files it was told to write into the private directory of
// an export, or replaces the approved paths of an in-place save through
// the write service the managed path hands it.
type fakeProgram struct {
	// program is the identity of the instance.
	program Program

	// files are the files the program writes into the export directory.
	files map[string]string

	// reportedOnly are the files the program reports but does not write.
	reportedOnly map[string]string

	// reportedTree is the tree the program reports. It is empty when the
	// program reports the tree of the files it wrote.
	reportedTree string

	// writeThrough sends the export into the managed directory instead
	// of the private one.
	writeThrough bool

	// root is the managed directory, used by the write-through case.
	root string

	// beforeReplace runs before every replacement of an in-place save.
	beforeReplace func()

	// lostReplace is the error the program reports instead of replacing
	// a path: the program was lost before it replaced it.
	lostReplace error

	// newBytes are the bytes the program replaces a path with.
	newBytes map[string][]byte

	// mode are the permission bits the program installs.
	mode uint32

	// credential is the credential the program was given.
	credential ProgramCredential

	// saves counts the saves the program was asked for.
	saves int
}

// Status answers the state of the instance.
func (p *fakeProgram) Status(_ context.Context, query ProgramQuery) (ProgramStatus, error) {
	return ProgramStatus{
		InstanceID:           p.program.InstanceID,
		EngineeringProjectID: p.program.EngineeringProjectID,
		State:                ProgramStateSealedComplete,
		OperationID:          query.AttemptOp,
	}, nil
}

// Save exports the files of the program or replaces the approved paths.
func (p *fakeProgram) Save(ctx context.Context, req SaveRequest) (SaveReceipt, error) {
	p.saves++
	p.credential = req.Credential
	switch req.Mode {
	case programSaveExport:
		return p.export(req)
	default:
		return p.replace(ctx, req)
	}
}

// Load opens the target of a credential in the program.
func (p *fakeProgram) Load(_ context.Context, _ LoadRequest) (LoadReceipt, error) {
	return LoadReceipt{}, errors.New("the fake program does not load")
}

// export writes the files of the program into the private directory.
func (p *fakeProgram) export(req SaveRequest) (SaveReceipt, error) {
	dir := req.ExportDir
	if p.writeThrough {
		dir = p.root
	}
	files := make([]ProgramFile, 0, len(p.files))
	for name, content := range p.files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return SaveReceipt{}, err
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			return SaveReceipt{}, err
		}
	}
	for name, content := range p.files {
		files = append(files, ProgramFile{
			Path:      name,
			Size:      uint64(len(content)),
			Mode:      0o644,
			ContentID: ContentID([]byte(content)),
		})
	}
	for name, content := range p.reportedOnly {
		files = append(files, ProgramFile{
			Path:      name,
			Size:      uint64(len(content)),
			Mode:      0o644,
			ContentID: ContentID([]byte(content)),
		})
	}
	sortProgramFiles(files)
	tree, err := ProgramFileTree(files)
	if err != nil {
		return SaveReceipt{}, err
	}
	reported := tree
	if p.reportedTree != "" {
		reported = p.reportedTree
	}
	return SaveReceipt{
		Credential:                 req.Credential,
		Action:                     programSaveExport,
		ActualInstanceID:           p.program.InstanceID,
		ActualEngineeringProjectID: p.program.EngineeringProjectID,
		ActualDirtyVersion:         req.Credential.DirtyVersion,
		Outcome:                    "complete",
		FilesTree:                  reported,
	}, nil
}

// replace replaces the approved paths of an in-place save.
func (p *fakeProgram) replace(ctx context.Context, req SaveRequest) (SaveReceipt, error) {
	for _, path := range req.Paths {
		if p.beforeReplace != nil {
			p.beforeReplace()
		}
		if p.lostReplace != nil {
			return SaveReceipt{}, p.lostReplace
		}
		data := p.newBytes[path.Path]
		mode := p.mode
		if mode == 0 {
			mode = 0o644
		}
		if _, err := req.Replace(ctx, path.Path, data, mode); err != nil {
			return SaveReceipt{}, err
		}
	}
	return SaveReceipt{
		Credential:                 req.Credential,
		Action:                     programSaveInPlace,
		ActualInstanceID:           p.program.InstanceID,
		ActualEngineeringProjectID: p.program.EngineeringProjectID,
		ActualDirtyVersion:         req.Credential.DirtyVersion,
		Outcome:                    "complete",
		FilesTree:                  p.reportedTree,
	}, nil
}

// programSaveFixture is a managed workspace with a run duty, a boundary
// duty for a resident program and the seat of the copy.
type programSaveFixture struct {
	*workspaceFixture
	seat       *Seat
	obligation ObligationID
	boundary   ObligationID
	owner      Owner
	state      CopyState
	base       VersionRef
	runNo      uint64
	program    Program
	stage      ProgramStage
	stopProof  RecordRef
}

// newProgramSaveFixture builds the fixture.
func newProgramSaveFixture(t *testing.T) *programSaveFixture {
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
		Operation: "op:ob-save", Seat: seat, Obligation: "ob-save",
		Thread: thread, Copy: state, Version: base, Owner: owner, Mode: "managed",
		ThreadHead: base, PrepareOp: OpeningOperation("ob-save"), SaveOp: SaveOperation("ob-save"),
	})
	requireOK(t, err)
	_, err = f.workspace.RecordExecution(t.Context(), ExecutionRecord{
		Operation: "op:ob-save:established", Obligation: duty.Obligation, Kind: "established",
		Owner: owner, Start: duty.Start, Witness: "directRequest", KernelRunID: "run-1",
	})
	requireOK(t, err)
	_, err = f.workspace.RecordExecution(t.Context(), ExecutionRecord{
		Operation: "op:ob-save:exit", Obligation: duty.Obligation, Kind: "exit",
		Owner: owner, ExitClass: "completed", LastC: state,
	})
	requireOK(t, err)
	// The boundary duty of the program shares the seat of the run.
	appendRecord(t, f.store, "op:boundary", &BoundaryOpenAsk{
		Project: operationProject, Obligation: "ob-boundary", ParentO: &duty.Obligation,
		Purpose: "manualSave", Copy: state, Version: base,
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
		Project: operationProject, OwnerOp: "op:ob-save", Copy: state,
		Proof: StopProof{
			Stop: StopEvidence{
				Method: "cgroup", IssuerID: "host", InstanceID: "inst-1",
				ExecutionDomain: "domain-1", ArmID: "arm-1", OperationID: "op:ob-save",
				Copy: state,
			},
			Disposition: "joined", SealID: "seal-1", LastWriteOrdinal: 1,
		},
	}, &StoppedOut{AtUTCns: 12})
	return &programSaveFixture{
		workspaceFixture: f,
		seat:             seat,
		obligation:       duty.Obligation,
		boundary:         "ob-boundary",
		owner:            owner,
		state:            state,
		base:             base,
		runNo:            duty.HostRunNo,
		program:          program,
		stage: ProgramStage{
			StageID: "stage-1", ParentRegistration: state.RegistrationID,
			RelativeEntry: "out", FsID: "fs-1", HandleType: "dir",
		},
		stopProof: holderRef(t, f.store, "op:stopped", "stopped"),
	}
}

// bumpDirty marks one version of the program dirty.
func (f *programSaveFixture) bumpDirty(t *testing.T, version uint64) {
	t.Helper()
	appendRecord(t, f.store, "op:dirty:"+string(rune('a'+version%26))+string(rune('0'+version/26)), &DirtyBumpAsk{
		Project: operationProject, Obligation: f.obligation, CausingOp: "op:cause", Copy: f.state,
		Program:         f.program,
		PreviousVersion: version - 1, NewVersion: version,
	}, &DirtyBumpOut{AtUTCns: 13})
}

// bumpTo marks the program dirty until it carries the given version.
func (f *programSaveFixture) bumpTo(t *testing.T, version uint64) {
	t.Helper()
	state := f.programDirty(t)
	for state.High < version {
		f.bumpDirty(t, state.High+1)
		state = f.programDirty(t)
	}
}

// programDirty returns the dirty state of the program of the fixture.
func (f *programSaveFixture) programDirty(t *testing.T) ProgramDirtyState {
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

// programSummary returns the summary of the program of the fixture.
func (f *programSaveFixture) programSummary(t *testing.T) ProgramSummary {
	t.Helper()
	ledger, err := f.workspace.ReadLedger(t.Context())
	requireOK(t, err)
	for _, program := range ledger.Programs {
		if program.InstanceID == f.program.InstanceID {
			return program
		}
	}
	t.Fatal("the program of the fixture is not attached")
	return ProgramSummary{}
}

// put writes a file of the managed directory.
func (f *programSaveFixture) put(t *testing.T, name, content string) {
	t.Helper()
	path := filepath.Join(f.root, filepath.FromSlash(name))
	requireOK(t, os.MkdirAll(filepath.Dir(path), 0o755))
	requireOK(t, os.WriteFile(path, []byte(content), 0o644))
}

// read reads a file of the managed directory.
func (f *programSaveFixture) read(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, filepath.FromSlash(name)))
	requireOK(t, err)
	return string(data)
}

// exportRequest builds the request of a private export.
func (f *programSaveFixture) exportRequest(t *testing.T, adapter ProgramAdapter, dir string) ManagedSaveRequest {
	t.Helper()
	return f.exportRequestNamed(t, adapter, dir, "op:save", "op:attempt")
}

// exportRequestNamed builds the request of a private export with the
// given operations.
func (f *programSaveFixture) exportRequestNamed(t *testing.T, adapter ProgramAdapter, dir string, saveOp, attemptOp string) ManagedSaveRequest {
	t.Helper()
	return ManagedSaveRequest{
		Obligation: f.boundary,
		SaveOp:     OperationID(saveOp),
		AttemptOp:  OperationID(attemptOp),
		Owner:      f.owner,
		Program:    f.program,
		Copy:       f.state,
		Adapter:    adapter,
		Mode:       programSaveExport,
		ExportDir:  dir,
		Stage:      f.reserveStage(t, attemptOp),
		Proof:      f.stopProof,
	}
}

// reserveStage allocates the private area of one attempt.
//
// The private area of a save is a capacity reservation: it is exclusive,
// it is bounded and it names the filesystem the area lives on. Every
// attempt gets an area of its own, so two attempts never share one.
func (f *programSaveFixture) reserveStage(t *testing.T, attemptOp string) ProgramStage {
	t.Helper()
	id := "res-" + attemptOp
	if !f.hasReservation(t, id) {
		appendRecord(t, f.store, "op:reserve:"+attemptOp, &ReserveAsk{
			Project: operationProject, OwnerOp: "op:ob-save",
			Allocations: []Allocation{{
				ReservationID: id, FsID: f.stage.FsID, Class: "stage", ArenaID: "arena-1",
				AllocatedBytes: 1 << 20, AllocatedInodes: 64,
			}},
		}, &ReserveOut{AtUTCns: 9, ReservationIDs: []string{id}})
	}
	stage := f.stage
	stage.StageID = "stage-" + attemptOp
	stage.ReservationID = id
	return stage
}

// hasReservation reports whether the ledger holds a reservation.
func (f *programSaveFixture) hasReservation(t *testing.T, id string) bool {
	t.Helper()
	found := false
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		_, found = idx.ext.reservations[id]
		return nil
	}))
	return found
}

// inPlaceRequest builds the request of a qualified in-place replacement.
func (f *programSaveFixture) inPlaceRequest(t *testing.T, adapter ProgramAdapter, rows []PlanRow) ManagedSaveRequest {
	t.Helper()
	return f.inPlaceRequestNamed(t, adapter, rows, "op:save", "op:attempt")
}

// inPlaceRequestNamed builds the request of a qualified in-place
// replacement with the given operations.
func (f *programSaveFixture) inPlaceRequestNamed(t *testing.T, adapter ProgramAdapter, rows []PlanRow, saveOp, attemptOp string) ManagedSaveRequest {
	t.Helper()
	seal, err := SealPlanRows("plan-1", rows)
	requireOK(t, err)
	return ManagedSaveRequest{
		Obligation: f.boundary,
		SaveOp:     OperationID(saveOp),
		AttemptOp:  OperationID(attemptOp),
		Owner:      f.owner,
		Program:    f.program,
		Copy:       f.state,
		Adapter:    adapter,
		Mode:       programSaveInPlace,
		Stage:      f.reserveStage(t, attemptOp),
		Plan:       rows,
		PlanSeal:   &seal,
		Grant: Grant{
			GrantID: "grant-1", RegistrationID: f.state.RegistrationID,
			SourceC: f.state, SourceV: f.base,
			ExpiryUTCns: time.Now().Add(time.Hour).UnixNano(),
		},
		Limits: CaptureLimits{MaxWrites: 8, MaxFileBytes: 1 << 20},
		Proof:  f.stopProof,
	}
}

// programObjectExists reports whether the store holds a published object.
func programObjectExists(t *testing.T, s *Store, name string) bool {
	t.Helper()
	hash, err := parseHash(name)
	if err != nil {
		return false
	}
	_, err = os.Stat(s.objectPath(hash))
	return err == nil
}

// TestMarkDirtyCountsTheVersionsOfTheProgram checks the dirty bump of a
// resident program.
//
// The bump follows the version the program carries, the retry of a bump
// returns the version the first bump committed, and a bump of another
// program or another copy is refused.
func TestMarkDirtyCountsTheVersionsOfTheProgram(t *testing.T) {
	f := newProgramSaveFixture(t)
	version, err := f.seat.MarkDirty(t.Context(), DirtyRequest{
		Obligation: f.obligation, Program: f.program, CausingOp: "op:edit", Copy: f.state,
	})
	requireOK(t, err)
	if version.Version != 2 || version.Previous != 1 {
		t.Fatalf("the bump committed the version %d after %d", version.Version, version.Previous)
	}
	// The retry of the bump returns the version the first bump committed.
	again, err := f.seat.MarkDirty(t.Context(), DirtyRequest{
		Obligation: f.obligation, Program: f.program, CausingOp: "op:edit", Copy: f.state,
	})
	requireOK(t, err)
	if again.Version != version.Version {
		t.Fatalf("the retry of the bump committed the version %d, not %d", again.Version, version.Version)
	}
	state := f.programDirty(t)
	if state.High != 2 || len(state.Outstanding) != 1 || state.Outstanding[0] != 2 {
		t.Fatalf("the dirty program is %v", state)
	}
	// A bump of another program is refused.
	if _, err := f.seat.MarkDirty(t.Context(), DirtyRequest{
		Obligation: f.obligation,
		Program:    Program{InstanceID: "prog-9", EngineeringProjectID: "eng-9"},
		CausingOp:  "op:edit-9", Copy: f.state,
	}); err == nil {
		t.Fatal("a bump of a program that is not attached was accepted")
	}
}

// TestPrivateExportCompleteBytesAndNamesBeforePair checks the private
// export of a program.
//
// The bytes the program wrote are read back and turned into a tree again:
// a program that writes into the managed directory instead of the private
// one is refused, a program that reports a tree its bytes do not form is
// refused, and a file that the report and the directory disagree on is
// refused. The objects of the export are published before the verified
// save names them, and the dirty versions are cleared by the paired
// commit and by nothing else.
func TestPrivateExportCompleteBytesAndNamesBeforePair(t *testing.T) {
	f := newProgramSaveFixture(t)
	f.bumpTo(t, 2)
	dir := filepath.Join(t.TempDir(), "export")
	requireOK(t, os.Mkdir(dir, 0o755))
	program := &fakeProgram{
		program: f.program,
		files:   map[string]string{"model.bin": "payload", "notes.txt": "text"},
	}
	export, err := f.seat.SaveProgram(t.Context(), f.exportRequest(t, program, dir))
	requireOK(t, err)
	if export.Tree == "" || export.Receipt.FilesTree != export.Tree {
		t.Fatalf("the export holds %q, the receipt names %q", export.Tree, export.Receipt.FilesTree)
	}
	if len(export.Files) != 2 {
		t.Fatalf("the export holds %d files, not 2", len(export.Files))
	}
	// The objects of the export and the receipt are published.
	if !programObjectExists(t, f.store, export.Tree) {
		t.Fatal("the tree of the export is not published")
	}
	// The dirty version is still outstanding: the paired commit clears
	// it, and nothing else does.
	state := f.programDirty(t)
	if !slices.Contains(state.Outstanding, 2) {
		t.Fatalf("the export cleared the dirty version: %v", state)
	}
	// The program wrote only into the private directory.
	if _, err := os.Stat(filepath.Join(f.root, "model.bin")); err == nil {
		t.Fatal("the export wrote into the managed directory")
	}

	// A program that writes through to the original path is refused: the
	// private directory holds none of its files.
	through := &fakeProgram{program: f.program, files: map[string]string{"model.bin": "payload"}, writeThrough: true, root: f.root}
	dirThrough := filepath.Join(t.TempDir(), "export")
	requireOK(t, os.Mkdir(dirThrough, 0o755))
	if _, err := f.seat.SaveProgram(t.Context(),
		f.exportRequestNamed(t, through, dirThrough, "op:save-2", "op:attempt-2")); err == nil {
		t.Fatal("an export that wrote into the managed directory was accepted")
	}

	// A program that reports a tree its bytes do not form is refused.
	liar := &fakeProgram{
		program:      f.program,
		files:        map[string]string{"model.bin": "payload"},
		reportedTree: strings.Repeat("0", 64),
	}
	dirLiar := filepath.Join(t.TempDir(), "export")
	requireOK(t, os.Mkdir(dirLiar, 0o755))
	if _, err := f.seat.SaveProgram(t.Context(),
		f.exportRequestNamed(t, liar, dirLiar, "op:save-3", "op:attempt-3")); err == nil {
		t.Fatal("an export with a reported tree that does not match its bytes was accepted")
	}

	// A file the report and the directory disagree on is refused: the
	// export holds a file the report does not name.
	extra := &fakeProgram{program: f.program, files: map[string]string{"model.bin": "payload"}}
	dirExtra := filepath.Join(t.TempDir(), "export")
	requireOK(t, os.Mkdir(dirExtra, 0o755))
	requireOK(t, os.WriteFile(filepath.Join(dirExtra, "stowaway.bin"), []byte("x"), 0o644))
	if _, err := f.seat.SaveProgram(t.Context(),
		f.exportRequestNamed(t, extra, dirExtra, "op:save-4", "op:attempt-4")); err == nil {
		t.Fatal("an export with a file the report does not name was accepted")
	}

	// A file the report names and the directory does not hold is refused.
	missing := &fakeProgram{
		program:      f.program,
		files:        map[string]string{"model.bin": "payload"},
		reportedOnly: map[string]string{"gone.bin": "x"},
	}
	dirMissing := filepath.Join(t.TempDir(), "export")
	requireOK(t, os.Mkdir(dirMissing, 0o755))
	if _, err := f.seat.SaveProgram(t.Context(),
		f.exportRequestNamed(t, missing, dirMissing, "op:save-5", "op:attempt-5")); err == nil {
		t.Fatal("an export that misses a file of its own report was accepted")
	}
}

// TestSavePreparedRejectsJ2AndKeepsDirty checks the qualified in-place
// replacement of a program.
//
// The pre-image of the approved path is captured and pinned before the
// program is dispatched. When the path changed in the meantime, the
// replacement is refused at the mutation point: the path keeps the bytes
// it has, the pre-image and its successor are both kept, and the dirty
// duty stays.
func TestSavePreparedRejectsJ2AndKeepsDirty(t *testing.T) {
	f := newProgramSaveFixture(t)
	f.bumpTo(t, 2)
	f.put(t, "model.bin", "one")
	rows := []PlanRow{{
		Path: "model.bin", AllowedActions: []string{"replace"},
		ExpectedF:   FileState{Type: fileTypeRegular, Size: 3, Mode: 0o644},
		MaxNewBytes: 1 << 20,
	}}
	// The path changes while the program serializes its content: the
	// pinned pre-image became J2. The new bytes have the same length and
	// the same mode as the old ones, so only a byte-for-byte comparison
	// catches the change.
	program := &fakeProgram{
		program:  f.program,
		newBytes: map[string][]byte{"model.bin": []byte("new")},
		beforeReplace: func() {
			f.put(t, "model.bin", "two")
		},
	}
	if _, err := f.seat.SaveProgram(t.Context(), f.inPlaceRequest(t, program, rows)); err == nil {
		t.Fatal("the replacement of a path whose pre-image changed was accepted")
	}
	// The queued J2 was not overwritten.
	if got := f.read(t, "model.bin"); got != "two" {
		t.Fatalf("the path holds %q, want %q", got, "two")
	}
	// The dirty duty stays.
	state := f.programDirty(t)
	if !slices.Contains(state.Outstanding, 2) {
		t.Fatalf("the refused replacement cleared the dirty version: %v", state)
	}
	// The pre-image and its successor are both kept: the preparation
	// still pins the pre-image.
	var prepared int
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		for key := range idx.receipts {
			if key.step == "save_prepared" {
				prepared++
			}
		}
		return nil
	}))
	if prepared != 1 {
		t.Fatalf("the ledger holds %d preparations, not 1", prepared)
	}

	// A truncated path is refused as well: the write may not truncate
	// what it did not capture.
	f.put(t, "model.bin", "one")
	truncating := &fakeProgram{
		program:  f.program,
		newBytes: map[string][]byte{"model.bin": []byte("new")},
		beforeReplace: func() {
			f.put(t, "model.bin", "")
		},
	}
	if _, err := f.seat.SaveProgram(t.Context(),
		f.inPlaceRequestNamed(t, truncating, rows, "op:save-2", "op:attempt-2")); err == nil {
		t.Fatal("the replacement of a path that was truncated was accepted")
	}
	if got := f.read(t, "model.bin"); got != "" {
		t.Fatalf("the path holds %q, want an empty file", got)
	}
	state = f.programDirty(t)
	if !slices.Contains(state.Outstanding, 2) {
		t.Fatalf("the refused replacement cleared the dirty version: %v", state)
	}
}

// TestProgramAttemptSealedAgainstDelayedStart checks the launch gate of an
// attempt.
//
// The credential of an attempt is redeemed once: a second redemption is
// refused, a result that is unknown keeps the attempt pending instead of
// replaying it, and a retired credential starts nothing. A redeemed
// attempt retires only with a sealed and drained proof: a transient idle
// is no proof.
func TestProgramAttemptSealedAgainstDelayedStart(t *testing.T) {
	f := newProgramSaveFixture(t)
	f.bumpTo(t, 2)
	dir := filepath.Join(t.TempDir(), "export")
	requireOK(t, os.Mkdir(dir, 0o755))
	program := &fakeProgram{program: f.program, files: map[string]string{"model.bin": "payload"}}
	request := f.exportRequest(t, program, dir)
	credential := ProgramCredential{
		CredentialID: "cred-1", Project: operationProject, Copy: f.state,
		HostRunNo: f.runNo, OperationID: request.AttemptOp, Program: f.program,
		DirtyVersion: 2, ExportDirID: request.Stage.StageID,
	}
	// The intent of the attempt is committed, and the credential is
	// redeemed at the launch gate.
	credential, err := f.workspace.beginProgramSave(t.Context(), request)
	requireOK(t, err)
	started, err := f.seat.StartProgram(t.Context(), ProgramStartRequest{
		Obligation: f.boundary,
		IntentOp:   request.SaveOp,
		Credential: credential,
		Owner:      f.owner,
		Copy:       f.state,
		Action:     programSaveExport,
		ArmID:      "arm-1",
	})
	requireOK(t, err)
	if !started.Started {
		t.Fatal("the attempt was not started")
	}
	// The second redemption of the same credential starts nothing: the
	// old receipt never authorizes a second launch.
	again, err := f.seat.StartProgram(t.Context(), ProgramStartRequest{
		Obligation: f.boundary,
		IntentOp:   request.SaveOp,
		Credential: credential,
		Owner:      f.owner,
		Copy:       f.state,
		Action:     programSaveExport,
		ArmID:      "arm-1",
	})
	requireOK(t, err)
	if again.Started {
		t.Fatal("the credential of a redeemed attempt was redeemed twice")
	}
	// The result of the attempt is unknown: the attempt is pending and
	// is not replayed.
	state, err := f.workspace.ProgramAttempt(t.Context(), f.boundary, credential.CredentialID)
	requireOK(t, err)
	if state.State != programAttemptRunning {
		t.Fatalf("the attempt is %q, want %q", state.State, programAttemptRunning)
	}
	// A redeemed attempt retires only with a sealed and drained proof.
	if err := f.seat.RetireProgram(t.Context(), ProgramRetireRequest{
		Obligation:   f.boundary,
		AttemptOp:    request.SaveOp + ":start",
		CredentialID: credential.CredentialID,
		Copy:         f.state,
		Owner:        f.owner,
		Reason:       programRetireFailedStopped,
	}); err == nil {
		t.Fatal("a redeemed attempt retired without a stop proof")
	}
	proof := f.stopProof
	if err := f.seat.RetireProgram(t.Context(), ProgramRetireRequest{
		Obligation:   f.boundary,
		AttemptOp:    request.SaveOp + ":start",
		CredentialID: credential.CredentialID,
		Copy:         f.state,
		Owner:        f.owner,
		Reason:       programRetireFailedStopped,
		Proof:        &proof,
	}); err != nil {
		t.Fatalf("the attempt did not retire with its stop proof: %v", err)
	}
	// A retired credential starts nothing.
	retired, err := f.seat.StartProgram(t.Context(), ProgramStartRequest{
		Obligation: f.boundary,
		IntentOp:   request.SaveOp,
		Credential: credential,
		Owner:      f.owner,
		Copy:       f.state,
		Action:     programSaveExport,
		ArmID:      "arm-1",
	})
	requireOK(t, err)
	if retired.Started {
		t.Fatal("a retired credential started an attempt")
	}
	// The dirty duty survives the retirement.
	if state := f.programDirty(t); !slices.Contains(state.Outstanding, 2) {
		t.Fatalf("the retirement cleared the dirty version: %v", state)
	}
}

// TestLateProgramReceiptChangesNoLedgerState checks a receipt that answers
// for another attempt.
//
// A receipt of another root, generation, duty, attempt, instance,
// engineering project or credential is refused, and the refusal changes
// nothing: no dirty version is cleared, no credential is issued, the
// binding and the seat stay where they were.
func TestLateProgramReceiptChangesNoLedgerState(t *testing.T) {
	cases := []struct {
		name    string
		receipt func(ProgramReceipt) ProgramReceipt
	}{
		{"another root", func(r ProgramReceipt) ProgramReceipt {
			r.Credential.Copy.RegistrationID = "reg-9"
			return r
		}},
		{"another generation", func(r ProgramReceipt) ProgramReceipt {
			r.Credential.Copy.Generation = 9
			return r
		}},
		{"another attempt", func(r ProgramReceipt) ProgramReceipt {
			r.Credential.OperationID = "op:other"
			return r
		}},
		{"another instance", func(r ProgramReceipt) ProgramReceipt {
			r.ActualInstanceID = "prog-9"
			return r
		}},
		{"another engineering project", func(r ProgramReceipt) ProgramReceipt {
			r.ActualEngineeringProjectID = "eng-9"
			return r
		}},
		{"another credential", func(r ProgramReceipt) ProgramReceipt {
			r.Credential.CredentialID = "cred-9"
			return r
		}},
		{"another dirty version", func(r ProgramReceipt) ProgramReceipt {
			r.ActualDirtyVersion = 9
			return r
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newProgramSaveFixture(t)
			f.bumpTo(t, 2)
			dir := filepath.Join(t.TempDir(), "export")
			requireOK(t, os.Mkdir(dir, 0o755))
			program := &lateProgram{
				fakeProgram: fakeProgram{program: f.program, files: map[string]string{"model.bin": "payload"}},
				alter:       c.receipt,
			}
			before := f.programSummary(t)
			ledgerBefore, err := f.workspace.ReadLedger(t.Context())
			requireOK(t, err)
			if _, err := f.seat.SaveProgram(t.Context(), f.exportRequest(t, program, dir)); err == nil {
				t.Fatal("a receipt of another attempt was accepted")
			}
			after := f.programSummary(t)
			if after.Dirty.High != before.Dirty.High || len(after.Dirty.Outstanding) != len(before.Dirty.Outstanding) {
				t.Fatalf("the refused receipt changed the dirty state: %v, want %v",
					after.Dirty, before.Dirty)
			}
			if after.Dirty.SavedThrough != before.Dirty.SavedThrough {
				t.Fatalf("the refused receipt moved the saved through mark: %v, want %v",
					after.Dirty, before.Dirty)
			}
			ledgerAfter, err := f.workspace.ReadLedger(t.Context())
			requireOK(t, err)
			if len(ledgerAfter.Copies) != len(ledgerBefore.Copies) {
				t.Fatal("the refused receipt changed the copies of the ledger")
			}
			for i, copy := range ledgerAfter.Copies {
				if copy.Generation != ledgerBefore.Copies[i].Generation ||
					copy.Node != ledgerBefore.Copies[i].Node {
					t.Fatalf("the refused receipt moved the copy: %v, want %v",
						copy, ledgerBefore.Copies[i])
				}
			}
		})
	}
}

// lateProgram is a program whose receipt answers for another attempt.
type lateProgram struct {
	fakeProgram
	alter func(ProgramReceipt) ProgramReceipt
}

// Save exports the files and reports a receipt of another attempt.
func (p *lateProgram) Save(ctx context.Context, req SaveRequest) (SaveReceipt, error) {
	receipt, err := p.fakeProgram.Save(ctx, req)
	if err != nil {
		return receipt, err
	}
	return p.alter(receipt), nil
}

// TestClearOnlyMatchedVersionsAtPairedCommit checks the versions a paired
// commit clears.
//
// The receipt of the version 12 covers the version 12 and nothing else:
// a commit that clears the version 13 with it is refused. The verified
// save clears nothing at all, and the commit that pairs the ordinary
// files with the program tree clears exactly the versions the receipts
// cover.
func TestClearOnlyMatchedVersionsAtPairedCommit(t *testing.T) {
	f := newProgramSaveFixture(t)
	f.bumpTo(t, 12)
	dir := filepath.Join(t.TempDir(), "export")
	requireOK(t, os.Mkdir(dir, 0o755))
	program := &fakeProgram{program: f.program, files: map[string]string{"model.bin": "payload"}}
	export, err := f.seat.SaveProgram(t.Context(), f.exportRequest(t, program, dir))
	requireOK(t, err)
	// The verified save cleared nothing.
	state := f.programDirty(t)
	if !slices.Contains(state.Outstanding, 12) {
		t.Fatalf("the verified save cleared the dirty version: %v", state)
	}
	// The version 13 becomes dirty after the export.
	f.bumpDirty(t, 13)
	receipt := export.Receipt
	// The receipt of the version 12 does not clear the version 13.
	request := f.savepointRequest()
	request.Program = []ProgramReceipt{receipt}
	request.Cleared = []uint64{13}
	if _, err := f.workspace.Savepoint(t.Context(), request); err == nil {
		t.Fatal("the commit cleared a version no receipt covers")
	}
	state = f.programDirty(t)
	if !slices.Contains(state.Outstanding, 13) {
		t.Fatalf("the refused commit cleared the dirty version: %v", state)
	}
	// The commit that pairs the ordinary files with the program tree
	// clears exactly the versions the receipts cover.
	request = f.savepointRequest()
	request.Program = []ProgramReceipt{receipt}
	request.Cleared = []uint64{12}
	outcome, err := f.workspace.Savepoint(t.Context(), request)
	requireOK(t, err)
	if !outcome.Saved {
		t.Fatal("the paired commit did not save")
	}
	state = f.programDirty(t)
	if slices.Contains(state.Outstanding, 12) {
		t.Fatalf("the paired commit left the version dirty: %v", state)
	}
	if !slices.Contains(state.Outstanding, 13) {
		t.Fatalf("the paired commit cleared the version 13: %v", state)
	}
}

// savepointRequest builds the request of the paired commit of the round.
func (f *programSaveFixture) savepointRequest() Savepoint {
	return Savepoint{
		Operation:   "op:ob-save:finish",
		Obligation:  f.obligation,
		Owner:       f.owner,
		LastC:       f.state,
		SaveOp:      SaveOperation(f.obligation),
		OpeningNode: f.base.NodeID,
		BaseNode:    f.base.NodeID,
		Node:        f.base.NodeID,
		Line:        f.base.LineID,
		Window:      ScanWindow{Attempt: 2, StartUTCns: 20, EndUTCns: 21, ElapsedNS: 1},
		Binding: &BindEffect{
			Reason:        "savepoint",
			CopyID:        f.state.CopyID,
			NewR:          f.workspace.Registration(),
			NewGeneration: f.state.Generation,
			NewV:          f.base,
			Thread:        ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
			ExpectedAfter: Expectation{
				CopyID: f.state.CopyID, ExpectedLine: f.base.LineID,
				ExpectedGeneration: f.state.Generation, AnchorNode: f.base.NodeID,
			},
		},
		Generation: f.state.Generation,
	}
}

// TestLostResidentReturnsLastPairAndPreparedJ checks the loss of a
// resident program.
//
// The disposition offers the last paired point and the pre-images that
// were pinned before the program was dispatched. The versions the program
// carried stay unsaved and are marked as abandoned by the decision, the
// resident slot is left unloaded, and no new paired point is advertised.
func TestLostResidentReturnsLastPairAndPreparedJ(t *testing.T) {
	f := newProgramSaveFixture(t)
	f.bumpTo(t, 2)
	f.put(t, "model.bin", "one")
	rows := []PlanRow{{
		Path: "model.bin", AllowedActions: []string{"replace"},
		ExpectedF:   FileState{Type: fileTypeRegular, Size: 3, Mode: 0o644},
		MaxNewBytes: 1 << 20,
	}}
	// The program is dispatched and the pre-image is pinned, but the
	// program is lost before it replaces the path.
	program := &fakeProgram{
		program:     f.program,
		newBytes:    map[string][]byte{"model.bin": []byte("new")},
		lostReplace: errors.New("the program was lost"),
	}
	if _, err := f.seat.SaveProgram(t.Context(), f.inPlaceRequest(t, program, rows)); err == nil {
		t.Fatal("the loss of the program was not reported")
	}
	proof := f.stopProof
	outcome, err := f.seat.LostResident(t.Context(), ProgramLossRequest{
		Obligation:   f.obligation,
		SaveOp:       "op:save",
		AttemptOp:    "op:save",
		CredentialID: "op:attempt:credential",
		Copy:         f.state,
		Owner:        f.owner,
		Program:      f.program,
		Reason:       "the program was lost",
		DecisionID:   "decision-1",
		Versions:     []uint64{2},
		Proof:        &proof,
	})
	requireOK(t, err)
	if outcome.LastPairedTree != f.tree {
		t.Fatalf("the loss offers the tree %q, want %q", outcome.LastPairedTree, f.tree)
	}
	if outcome.LastPairedNode != f.base.NodeID {
		t.Fatalf("the loss offers the node %v, want %v", outcome.LastPairedNode, f.base.NodeID)
	}
	if len(outcome.Retained) != 1 || outcome.Retained[0].Path != "model.bin" {
		t.Fatalf("the loss retains %v, want the pre-image of the path", outcome.Retained)
	}
	if outcome.Retained[0].J.Size != 3 {
		t.Fatalf("the retained pre-image is %v, want the three bytes of the path", outcome.Retained[0].J)
	}
	if !outcome.Unloaded {
		t.Fatal("the loss left the resident slot loaded")
	}
	// The lost version is shown as unsaved: it was never cleared.
	state := f.programDirty(t)
	if !slices.Contains(state.Outstanding, 2) {
		t.Fatalf("the loss cleared the lost version: %v", state)
	}
	if !slices.Contains(state.Abandoned, 2) {
		t.Fatalf("the loss did not mark the version as abandoned: %v", state)
	}
	if state.Clean {
		t.Fatal("the lost program was served as clean")
	}
	// No new paired point is advertised.
	ledger, err := f.workspace.ReadLedger(t.Context())
	requireOK(t, err)
	for _, copy := range ledger.Copies {
		if copy.CopyID != f.state.CopyID {
			continue
		}
		if copy.Node != f.base.NodeID {
			t.Fatalf("the loss moved the copy to the node %v, want %v", copy.Node, f.base.NodeID)
		}
	}
}

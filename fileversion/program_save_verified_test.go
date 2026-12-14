package fileversion

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The verified save of a resident program.
//
// The tests below cover the tree of a qualified in-place replacement, the
// pre-image of a path that does not exist yet, the private area of a save
// and the state of an attempt after the paired commit.

// TestInPlaceSaveRefusesAnUnpublishedTree checks the tree of a qualified
// in-place replacement.
//
// The tree of an in-place save is the tree of the bytes this side wrote,
// and the program does not name it: a program that reports a tree its
// bytes do not form is refused. A save that named a tree nobody published
// would pair a tree that is not there, and the paired commit would clear
// a dirty version for it.
func TestInPlaceSaveRefusesAnUnpublishedTree(t *testing.T) {
	f := newProgramSaveFixture(t)
	f.bumpTo(t, 2)
	f.put(t, "model.bin", "one")
	rows := []PlanRow{{
		Path: "model.bin", AllowedActions: []string{"replace"},
		ExpectedF:   FileState{Type: fileTypeRegular, Size: 3, Mode: 0o644},
		MaxNewBytes: 1 << 20,
	}}
	program := &fakeProgram{
		program:      f.program,
		newBytes:     map[string][]byte{"model.bin": []byte("new")},
		reportedTree: strings.Repeat("0", 64),
	}
	export, err := f.seat.SaveProgram(t.Context(), f.inPlaceRequest(t, program, rows))
	if err == nil {
		// The tree the receipt names must be a published object.
		if !programObjectExists(t, f.store, export.Receipt.ActualHash) {
			t.Fatalf("the in-place save named the tree %q, which is not published",
				export.Receipt.ActualHash)
		}
		// And the paired commit clears nothing for such a receipt.
		request := f.savepointRequest()
		request.Program = []ProgramReceipt{export.Receipt}
		request.Cleared = []uint64{2}
		if _, err := f.workspace.Savepoint(t.Context(), request); err == nil {
			t.Fatal("the paired commit cleared the dirty version for a tree that is not published")
		}
	}
	// The dirty version stays: the save cleared nothing.
	state := f.programDirty(t)
	if !slices.Contains(state.Outstanding, 2) {
		t.Fatalf("the in-place save cleared the dirty version: %v", state)
	}
}

// TestPairedCommitRefusesAReceiptThatClaimsAnUnpublishedTree checks the
// receipts of a paired commit.
//
// The commit clears the dirty versions the receipts cover, and a receipt
// that claims a tree nobody published covers nothing: the commit is
// refused and the dirty version stays.
func TestPairedCommitRefusesAReceiptThatClaimsAnUnpublishedTree(t *testing.T) {
	f := newProgramSaveFixture(t)
	f.bumpTo(t, 2)
	forged := ProgramReceipt{
		Credential: ProgramCredential{
			CredentialID: "cred-forged", Project: operationProject, Copy: f.state,
			HostRunNo: f.runNo, OperationID: "op:attempt",
			Program: f.program, DirtyVersion: 2, ExportDirID: f.stage.StageID,
		},
		Action:                     programSaveInPlace,
		ActualInstanceID:           f.program.InstanceID,
		ActualEngineeringProjectID: f.program.EngineeringProjectID,
		ActualDirtyVersion:         2,
		Outcome:                    "complete",
		FilesTree:                  strings.Repeat("0", 64),
		ActualHash:                 strings.Repeat("0", 64),
	}
	request := f.savepointRequest()
	request.Program = []ProgramReceipt{forged}
	request.Cleared = []uint64{2}
	if _, err := f.workspace.Savepoint(t.Context(), request); err == nil {
		t.Fatal("the paired commit accepted a receipt whose tree is not published")
	}
	state := f.programDirty(t)
	if !slices.Contains(state.Outstanding, 2) {
		t.Fatalf("the refused commit cleared the dirty version: %v", state)
	}
}

// TestInPlaceSaveWithoutAReportedTreeReachesSaveVerified checks a
// qualified in-place replacement of a program that reports no tree.
//
// The tree of the save is the tree of the bytes the write service
// installed: an adapter that reports no tree still verifies, the tree is
// a published object, and the dirty version stays until the paired
// commit.
func TestInPlaceSaveWithoutAReportedTreeReachesSaveVerified(t *testing.T) {
	f := newProgramSaveFixture(t)
	f.bumpTo(t, 2)
	f.put(t, "model.bin", "one")
	rows := []PlanRow{{
		Path: "model.bin", AllowedActions: []string{"replace"},
		ExpectedF:   FileState{Type: fileTypeRegular, Size: 3, Mode: 0o644},
		MaxNewBytes: 1 << 20,
	}}
	program := &fakeProgram{
		program:  f.program,
		newBytes: map[string][]byte{"model.bin": []byte("new")},
	}
	export, err := f.seat.SaveProgram(t.Context(), f.inPlaceRequest(t, program, rows))
	requireOK(t, err)
	if export.Tree == "" || export.Receipt.ActualHash != export.Tree ||
		export.Receipt.FilesTree != export.Tree {
		t.Fatalf("the export holds %q, the receipt names %q and %q",
			export.Tree, export.Receipt.ActualHash, export.Receipt.FilesTree)
	}
	// The tree of the save is a published object.
	if !programObjectExists(t, f.store, export.Tree) {
		t.Fatalf("the tree %q of the in-place save is not published", export.Tree)
	}
	// The writes of the save are reported.
	if len(export.Writes) != 1 || export.Writes[0].Path != "model.bin" {
		t.Fatalf("the in-place save reports the writes %v", export.Writes)
	}
	if !export.Writes[0].Verified() {
		t.Fatalf("the write of %q is %q", export.Writes[0].Path, export.Writes[0].Status)
	}
	// The path holds the new bytes.
	if got := f.read(t, "model.bin"); got != "new" {
		t.Fatalf("the path holds %q, want %q", got, "new")
	}
	// The verified save cleared nothing.
	state := f.programDirty(t)
	if !slices.Contains(state.Outstanding, 2) {
		t.Fatalf("the in-place save cleared the dirty version: %v", state)
	}
}

// TestSavePreparedAcceptsAnAbsentJ checks the preparation of an approved
// path that does not exist yet.
//
// The pre-image of a path holds its type and its existence: a path that
// was not there is prepared as an absent pre-image, and the replacement
// creates it.
func TestSavePreparedAcceptsAnAbsentJ(t *testing.T) {
	f := newProgramSaveFixture(t)
	f.bumpTo(t, 2)
	rows := []PlanRow{{
		Path: "new.bin", AllowedActions: []string{"create"},
		ExpectedF:   FileState{Type: fileTypeAbsent},
		MaxNewBytes: 1 << 20,
	}}
	program := &fakeProgram{
		program:  f.program,
		newBytes: map[string][]byte{"new.bin": []byte("fresh")},
	}
	export, err := f.seat.SaveProgram(t.Context(), f.inPlaceRequest(t, program, rows))
	requireOK(t, err)
	if len(export.Writes) != 1 {
		t.Fatalf("the in-place save reports %d writes, not 1", len(export.Writes))
	}
	// The path was created.
	if got := f.read(t, "new.bin"); got != "fresh" {
		t.Fatalf("the path holds %q, want %q", got, "fresh")
	}
	// The preparation recorded the absent pre-image.
	var prepared *SavePreparedAsk
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		for key, r := range idx.receipts {
			if key.step != "save_prepared" {
				continue
			}
			var ask SavePreparedAsk
			if err := decodeCanonicalShape(r.ask, &ask); err != nil {
				return err
			}
			prepared = &ask
		}
		return nil
	}))
	if prepared == nil {
		t.Fatal("the ledger holds no preparation")
	}
	if prepared.J.Type != fileTypeAbsent || prepared.J.Blob != nil {
		t.Fatalf("the preparation recorded the pre-image %v", prepared.J)
	}
}

// TestSaveIntentRefusesAnUnreservedStage checks the private area of a
// save.
//
// The private area of a save is a capacity reservation: a stage that no
// reservation holds is no private area, and the intent of the save is
// refused before the program is dispatched. An area that another live
// attempt holds is no exclusive area either.
func TestSaveIntentRefusesAnUnreservedStage(t *testing.T) {
	f := newProgramSaveFixture(t)
	f.bumpTo(t, 2)
	dir := filepath.Join(t.TempDir(), "export")
	requireOK(t, os.Mkdir(dir, 0o755))
	program := &fakeProgram{program: f.program, files: map[string]string{"model.bin": "payload"}}
	request := f.exportRequest(t, program, dir)
	request.Stage.ReservationID = "res-missing"
	if _, err := f.seat.SaveProgram(t.Context(), request); err == nil {
		t.Fatal("the save accepted a stage that no reservation holds")
	}
	if program.saves != 0 {
		t.Fatal("the program was dispatched without a reserved stage")
	}
	// The intent itself was refused: the ledger holds no intent.
	var intents int
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		for key := range idx.receipts {
			if key.step == "save_intent" {
				intents++
			}
		}
		return nil
	}))
	if intents != 0 {
		t.Fatalf("the ledger holds %d save intents, not 0", intents)
	}
	// The dirty version stays.
	state := f.programDirty(t)
	if !slices.Contains(state.Outstanding, 2) {
		t.Fatalf("the refused save cleared the dirty version: %v", state)
	}
	// A private area that another live attempt holds is not exclusive.
	f.put(t, "model.bin", "one")
	rows := []PlanRow{{
		Path: "model.bin", AllowedActions: []string{"replace"},
		ExpectedF:   FileState{Type: fileTypeRegular, Size: 3, Mode: 0o644},
		MaxNewBytes: 1 << 20,
	}}
	conflict := &fakeProgram{
		program:  f.program,
		newBytes: map[string][]byte{"model.bin": []byte("new")},
		beforeReplace: func() {
			f.put(t, "model.bin", "two")
		},
	}
	held := f.inPlaceRequest(t, conflict, rows)
	if _, err := f.seat.SaveProgram(t.Context(), held); err == nil {
		t.Fatal("the replacement of a path whose pre-image changed was accepted")
	}
	second := f.exportRequestNamed(t, program, dir, "op:save-2", "op:attempt-2")
	second.Stage = held.Stage
	if _, err := f.seat.SaveProgram(t.Context(), second); err == nil {
		t.Fatal("the save accepted a private area that a live attempt holds")
	}
}

// TestPairedAttemptIsReportedAfterThePairedCommit checks the state of an
// attempt after the paired commit.
//
// The verified save leaves the attempt verified, and the paired commit
// that carries its receipt pairs it: the attempt is paired and its old
// receipt is the answer.
func TestPairedAttemptIsReportedAfterThePairedCommit(t *testing.T) {
	f := newProgramSaveFixture(t)
	f.bumpTo(t, 12)
	dir := filepath.Join(t.TempDir(), "export")
	requireOK(t, os.Mkdir(dir, 0o755))
	program := &fakeProgram{program: f.program, files: map[string]string{"model.bin": "payload"}}
	export, err := f.seat.SaveProgram(t.Context(), f.exportRequest(t, program, dir))
	requireOK(t, err)
	credential := export.Receipt.Credential.CredentialID
	state, err := f.workspace.ProgramAttempt(t.Context(), f.boundary, credential)
	requireOK(t, err)
	if state.State != programAttemptVerified {
		t.Fatalf("the attempt is %q, want %q", state.State, programAttemptVerified)
	}
	// The paired commit pairs the attempt.
	request := f.savepointRequest()
	request.Program = []ProgramReceipt{export.Receipt}
	request.Cleared = []uint64{12}
	outcome, err := f.workspace.Savepoint(t.Context(), request)
	requireOK(t, err)
	if !outcome.Saved {
		t.Fatal("the paired commit did not save")
	}
	state, err = f.workspace.ProgramAttempt(t.Context(), f.boundary, credential)
	requireOK(t, err)
	if state.State != programAttemptPaired {
		t.Fatalf("the attempt is %q, want %q", state.State, programAttemptPaired)
	}
	// The old receipt is the answer of the paired attempt.
	if state.Receipt == nil || state.Receipt.Credential.CredentialID != credential {
		t.Fatalf("the paired attempt holds the receipt %v", state.Receipt)
	}
}

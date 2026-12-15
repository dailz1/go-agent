package main

// The fake program: the barriers hold the program until the adapter
// releases it, the faults make it answer wrong, and the states tell the
// attempts apart.

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dailz1/go-agent/fileversion"
)

// programFixture is a fake program with its resident and export directories.
type programFixture struct {
	program  *Program
	resident string
	export   string
}

// programHooks are the hooks the fake program calls while it works.
type programHooks struct {
	// Barrier is called when the program stops at a barrier.
	Barrier func(Barrier)

	// Attempt is called when an attempt of the program is registered.
	Attempt func(fileversion.OperationID, string)

	// Event is called when the program writes an event. The empty event
	// means that the program closed the pipe of its events.
	Event func(string)
}

// newProgramFixture starts a fake program with the given barrier and fault.
func newProgramFixture(t *testing.T, barrier Barrier, fault Fault, hook func(Barrier)) *programFixture {
	return newProgramFixtureWith(t, barrier, fault, programHooks{Barrier: hook}, 2*time.Second)
}

// newProgramFixtureWith starts a fake program with the given hooks and
// deadline.
//
// The hooks are part of the configuration, so they are installed before the
// program starts: the program reads them while it works.
func newProgramFixtureWith(t *testing.T, barrier Barrier, fault Fault, hooks programHooks,
	deadline time.Duration) *programFixture {
	t.Helper()
	root := t.TempDir()
	f := &programFixture{
		resident: filepath.Join(root, "resident"),
		export:   filepath.Join(root, "export"),
	}
	for _, dir := range []string{f.resident, f.export} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
	}
	program, err := NewProgram(ProgramConfig{
		InstanceID: "prog-1", EngineeringProjectID: "eng-1",
		Resident:  f.resident,
		Files:     programFiles(),
		Barrier:   barrier,
		Fault:     fault,
		Deadline:  deadline,
		OnBarrier: hooks.Barrier,
		OnAttempt: hooks.Attempt,
		OnEvent:   hooks.Event,
	})
	if err != nil {
		t.Fatalf("NewProgram: %v", err)
	}
	t.Cleanup(func() { _ = program.Close() })
	f.program = program
	return f
}

// programFiles is the file list of the fake program.
func programFiles() []fileversion.ProgramFile {
	return []fileversion.ProgramFile{
		{Path: "part.asm", Mode: 0o644},
		{Path: "asm/part.asm", Mode: 0o644},
	}
}

// saveCredential returns the credential of a save attempt.
func saveCredential(op fileversion.OperationID) fileversion.ProgramCredential {
	return fileversion.ProgramCredential{
		CredentialID: "cred-" + op.String(),
		Project:      "proj",
		Copy:         fileversion.CopyState{CopyID: "copy-1", RegistrationID: "reg-1", Generation: 1},
		HostRunNo:    1,
		OperationID:  op,
		Program:      fileversion.Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
		DirtyVersion: 2,
		ExportDirID:  "stage-1",
	}
}

// loadCredential returns the credential of a load attempt.
func loadCredential(op fileversion.OperationID) fileversion.ProgramCredential {
	cred := saveCredential(op)
	cred.TargetNode = nodePtr(7)
	cred.ExpectedHash = "target-hash"
	return cred
}

// nodePtr returns the address of a node.
func nodePtr(node fileversion.NodeID) *fileversion.NodeID { return &node }

// expectedManifest is the file list the program writes.
func expectedManifest() []fileversion.ProgramFile {
	out := make([]fileversion.ProgramFile, 0, len(programFiles()))
	for _, file := range programFiles() {
		content := programContent(file.Path)
		out = append(out, fileversion.ProgramFile{
			Path: file.Path, Size: uint64(len(content)), Mode: 0o644,
			ContentID: fileversion.ContentID(content),
		})
	}
	return out
}

// TestFakeProgramExportsTheFileList checks the export of the fake program.
//
// The program writes the file list it was given into the exclusive
// directory and reports the tree of that list.
func TestFakeProgramExportsTheFileList(t *testing.T) {
	f := newProgramFixture(t, "", FaultNone, nil)
	receipt, err := f.program.Save(t.Context(), fileversion.SaveRequest{
		Credential: saveCredential("op:save"),
		Mode:       "export",
		ExportDir:  f.export,
	})
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if receipt.Outcome != "complete" {
		t.Fatalf("the outcome is %q", receipt.Outcome)
	}
	want, err := fileversion.ProgramFileTree(expectedManifest())
	if err != nil {
		t.Fatalf("ProgramFileTree: %v", err)
	}
	if receipt.FilesTree != want || receipt.ActualHash != want {
		t.Fatalf("the receipt names the tree %q, not %q", receipt.FilesTree, want)
	}
	for _, file := range expectedManifest() {
		content, err := os.ReadFile(filepath.Join(f.export, filepath.FromSlash(file.Path)))
		if err != nil {
			t.Fatalf("the export holds no %s: %v", file.Path, err)
		}
		if string(content) != string(programContent(file.Path)) {
			t.Fatalf("the export holds %q for %s", content, file.Path)
		}
	}
}

// TestFakeProgramExportsTheResidentBytes checks that the export and the
// edit agree: a file the user changed in the resident directory is
// exported with the changed bytes, and the file list of the receipt
// names the size and the content ID of those bytes; a file the resident
// directory does not hold is exported with its scripted content.
func TestFakeProgramExportsTheResidentBytes(t *testing.T) {
	f := newProgramFixture(t, "", FaultNone, nil)
	changed := []byte("the user's edit\n")
	if err := os.MkdirAll(filepath.Join(f.resident, "asm"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.resident, "part.asm"), changed, 0o644); err != nil {
		t.Fatal(err)
	}
	receipt, err := f.program.Save(t.Context(), fileversion.SaveRequest{
		Credential: saveCredential("op:save"),
		Mode:       "export",
		ExportDir:  f.export,
	})
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	exported, err := os.ReadFile(filepath.Join(f.export, "part.asm"))
	if err != nil || !bytes.Equal(exported, changed) {
		t.Fatalf("the export holds %q, %v; want the changed bytes %q", exported, err, changed)
	}
	other, err := os.ReadFile(filepath.Join(f.export, "asm", "part.asm"))
	if err != nil || string(other) != string(programContent("asm/part.asm")) {
		t.Fatalf("the export of the unchanged file holds %q, %v", other, err)
	}
	want, err := fileversion.ProgramFileTree([]fileversion.ProgramFile{
		{Path: "part.asm", Size: uint64(len(changed)), Mode: 0o644, ContentID: fileversion.ContentID(changed)},
		{Path: "asm/part.asm", Size: uint64(len(programContent("asm/part.asm"))), Mode: 0o644, ContentID: fileversion.ContentID(programContent("asm/part.asm"))},
	})
	if err != nil {
		t.Fatalf("ProgramFileTree: %v", err)
	}
	if receipt.FilesTree != want {
		t.Fatalf("the receipt names the tree %q, not the tree of the changed bytes %q", receipt.FilesTree, want)
	}
}

package main

// The fake program: the barriers hold the program until the adapter
// releases it, the faults make it answer wrong, and the states tell the
// attempts apart.

import (
	"context"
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

// newProgramFixture starts a fake program with the given barrier and fault.
func newProgramFixture(t *testing.T, barrier Barrier, fault Fault, hook func(Barrier)) *programFixture {
	return newProgramFixtureWith(t, barrier, fault, hook, nil, 2*time.Second)
}

// newProgramFixtureWith starts a fake program with the given hooks and
// deadline.
//
// The hooks are part of the configuration, so they are installed before the
// program starts: the program reads them while it works.
func newProgramFixtureWith(t *testing.T, barrier Barrier, fault Fault, hook func(Barrier),
	attempt func(fileversion.OperationID, string), deadline time.Duration) *programFixture {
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
		OnBarrier: hook,
		OnAttempt: attempt,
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

// TestFakeProgramPausePoints checks that the four barriers hold the program
// until the adapter releases it.
//
// The exchange has a short deadline: a program that never stops fails the
// test instead of passing it.
func TestFakeProgramPausePoints(t *testing.T) {
	cases := []struct {
		barrier Barrier
		run     func(*Program, *programFixture) error
	}{
		{barrier: BarrierBeforeReplace, run: func(p *Program, f *programFixture) error {
			_, err := p.Save(context.Background(), fileversion.SaveRequest{
				Credential: saveCredential("op:save"), Mode: "inPlace",
			})
			return err
		}},
		{barrier: BarrierAfterExport, run: func(p *Program, f *programFixture) error {
			_, err := p.Save(context.Background(), fileversion.SaveRequest{
				Credential: saveCredential("op:save"), Mode: "export", ExportDir: f.export,
			})
			return err
		}},
		{barrier: BarrierDuringLoad, run: func(p *Program, f *programFixture) error {
			_, err := p.Load(context.Background(), fileversion.LoadRequest{
				Credential: loadCredential("op:load"),
			})
			return err
		}},
		{barrier: BarrierBeforeConfirm, run: func(p *Program, f *programFixture) error {
			_, err := p.Load(context.Background(), fileversion.LoadRequest{
				Credential: loadCredential("op:load"),
			})
			return err
		}},
	}
	for _, c := range cases {
		t.Run(string(c.barrier), func(t *testing.T) {
			release := make(chan struct{})
			seen := make(chan Barrier, 1)
			f := newProgramFixture(t, c.barrier, FaultNone, func(at Barrier) {
				seen <- at
				<-release
			})
			done := make(chan error, 1)
			go func() { done <- c.run(f.program, f) }()
			select {
			case at := <-seen:
				if at != c.barrier {
					t.Fatalf("the program stopped at %q, not %q", at, c.barrier)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("the program did not stop at %q", c.barrier)
			}
			select {
			case err := <-done:
				t.Fatalf("the operation returned before the release: %v", err)
			default:
			}
			close(release)
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("the operation failed after the release: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the operation did not finish after the release")
			}
		})
	}
}

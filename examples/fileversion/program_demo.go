package main

// The deterministic demonstration of the fake modeling program.
//
// The scenario is the walk a host takes a resident modeling program
// through. The program opens the project: a Load of the target version
// under a credential, answered with the hash the program has open. The
// user changes one file of the project: the changed bytes land in the
// resident directory the program holds. The program saves: an export
// into a private directory whose file list is the receipt, and the walk
// reads the exported bytes back and checks that they are the changed
// state. The status of the program after the save closes the scenario.
// The fake is deterministic, so the printed lines are the same on every
// run.

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/dailz1/go-agent/fileversion"
)

// demoProgramID and demoProjectID name the program of the demonstration.
const (
	demoProgramID = "demo-instance"
	demoProjectID = "demo-project"
)

// demoFile is the file of the project the demonstration changes.
const demoFile = "model/part.txt"

// programDemo walks the fake program through opening the project,
// changing one file and saving, and prints every step.
//
// The directory holds the resident directory and the export directory
// of the program; the caller owns it.
func programDemo(ctx context.Context, dir string, out io.Writer) error {
	resident := filepath.Join(dir, "resident")
	export := filepath.Join(dir, "export")
	for _, directory := range []string{resident, export} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return fmt.Errorf("create %s: %w", directory, err)
		}
	}
	program, err := NewProgram(ProgramConfig{
		InstanceID: demoProgramID, EngineeringProjectID: demoProjectID, Resident: resident,
		Files: []fileversion.ProgramFile{{Path: demoFile, Size: 4, Mode: 0o644}},
	})
	if err != nil {
		return err
	}
	defer program.Close()
	target := fileversion.NodeID(1)
	identity := fileversion.Program{InstanceID: demoProgramID, EngineeringProjectID: demoProjectID}
	load, err := program.Load(ctx, fileversion.LoadRequest{
		Credential: fileversion.ProgramCredential{
			CredentialID: "demo-load", Program: identity, TargetNode: &target, ExpectedHash: "demo-hash",
		},
	})
	if err != nil {
		return fmt.Errorf("open the project: %w", err)
	}
	fmt.Fprintf(out, "opened project: target %s at %s\n", target, load.OpenedHash)
	changed := filepath.Join(resident, filepath.FromSlash(demoFile))
	if err := os.MkdirAll(filepath.Dir(changed), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(changed, []byte("changed\n"), 0o644); err != nil {
		return fmt.Errorf("change %s: %w", demoFile, err)
	}
	fmt.Fprintf(out, "changed %s in the resident directory\n", demoFile)
	save, err := program.Save(ctx, fileversion.SaveRequest{
		Mode:      "export",
		ExportDir: export,
		Credential: fileversion.ProgramCredential{
			CredentialID: "demo-save", Program: identity, ExportDirID: "demo-export",
		},
	})
	if err != nil {
		return fmt.Errorf("save the project: %w", err)
	}
	fmt.Fprintf(out, "saved: %s %s, files tree %s\n", save.Action, save.Outcome, save.FilesTree)
	exported, err := os.ReadFile(filepath.Join(export, filepath.FromSlash(demoFile)))
	if err != nil {
		return fmt.Errorf("read the exported %s: %w", demoFile, err)
	}
	if string(exported) != "changed\n" {
		return fmt.Errorf("the export holds %q, not the changed state of %s", exported, demoFile)
	}
	fmt.Fprintf(out, "verified: the exported %s holds the changed state\n", demoFile)
	status, err := program.Status(ctx, fileversion.ProgramQuery{})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "program %s of %s is %s\n", status.InstanceID, status.EngineeringProjectID, status.State)
	return nil
}

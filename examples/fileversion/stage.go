package main

// The machine configuration of the staging area.
//
// The sandbox re-executes the host program: the launcher and the wrapper
// are the host program under its role marker, and the command of the
// capability probe is the host program under the measure argument, the
// only approved command of the runtime manifest. With the manifest and
// the probe command the probe of the version layer measures the
// confinement on this machine instead of reporting that the host
// provided nothing to measure with; a writable stage still needs the
// bounded slot the owner names.

import (
	"debug/elf"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/dailz1/go-agent/fileversion"
)

// stageMeasureArgument is the argument that selects the measure payload
// of the capability probe when the host program is run as its command.
const stageMeasureArgument = "--fileversion-stage-measure"

// stagePayloadTarget is the path of the host program inside the
// synthetic root of the stage.
const stagePayloadTarget = "/payload/fileversion"

// libraryDirectories are the directories the imported libraries of the
// host program are looked up in.
var libraryDirectories = []string{"/lib64", "/usr/lib64", "/lib", "/usr/lib", "/lib/x86_64-linux-gnu", "/usr/lib/x86_64-linux-gnu"}

// stageRuntime returns the runtime manifest of the example: the host
// program itself, as the one approved command a stage may run, with the
// loader and the libraries a dynamically linked program needs inside
// the synthetic root.
func stageRuntime(executable string) (fileversion.RuntimeManifest, error) {
	if executable == "" {
		return fileversion.RuntimeManifest{}, fmt.Errorf("the staging area names no host executable")
	}
	files := []fileversion.RuntimeFile{{Source: executable, Target: stagePayloadTarget, Mode: 0o755}}
	program, err := elf.Open(executable)
	if err != nil {
		return fileversion.RuntimeManifest{}, fmt.Errorf("the host program cannot be read: %w", err)
	}
	defer program.Close()
	for _, segment := range program.Progs {
		if segment.Type != elf.PT_INTERP {
			continue
		}
		data := make([]byte, segment.Filesz)
		if _, err := segment.ReadAt(data, 0); err != nil {
			return fileversion.RuntimeManifest{}, fmt.Errorf("the loader of the host program cannot be read: %w", err)
		}
		interpreter := strings.TrimRight(string(data), "\x00")
		loader, err := filepath.EvalSymlinks(interpreter)
		if err != nil {
			return fileversion.RuntimeManifest{}, fmt.Errorf("the loader %s cannot be resolved: %w", interpreter, err)
		}
		files = append(files, fileversion.RuntimeFile{Source: loader, Target: interpreter, Mode: 0o755})
		break
	}
	libraries, err := program.ImportedLibraries()
	if err != nil {
		return fileversion.RuntimeManifest{}, fmt.Errorf("the libraries of the host program cannot be read: %w", err)
	}
	for _, name := range libraries {
		path := libraryPath(name)
		if path == "" {
			return fileversion.RuntimeManifest{}, fmt.Errorf("the library %s of the host program cannot be found", name)
		}
		files = append(files, fileversion.RuntimeFile{Source: path, Target: path, Mode: 0o755})
	}
	runtime, err := fileversion.NewRuntimeManifest(files)
	if err != nil {
		return fileversion.RuntimeManifest{}, fmt.Errorf("the runtime manifest of the staging area: %w", err)
	}
	return runtime, nil
}

// libraryPath finds an imported library in the library directories.
func libraryPath(name string) string {
	for _, directory := range libraryDirectories {
		candidate := filepath.Join(directory, name)
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate
		}
	}
	return ""
}

// stageConfig is the machine configuration the staging service probes
// with: the host program, the service identity, the registered root and
// its visible paths, the bounded slot when the owner offers one, the
// directory of the durable records, and the probe command.
func stageConfig(executable string, settings shellSettings, root string) (fileversion.Config, error) {
	runtime, err := stageRuntime(executable)
	if err != nil {
		return fileversion.Config{}, err
	}
	return fileversion.Config{
		Executable:   executable,
		ServiceUID:   settings.ServiceUID,
		ServiceGID:   settings.ServiceGID,
		Root:         root,
		VisiblePaths: settings.VisiblePaths,
		StageSlot:    settings.StageSlot,
		ControlDir:   settings.ControlDir,
		Runtime:      runtime,
		ProbeCommand: fileversion.Command{
			Path: stagePayloadTarget,
			Args: []string{stagePayloadTarget, stageMeasureArgument},
		},
	}, nil
}

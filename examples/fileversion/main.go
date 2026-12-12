// Command fileversion is the reference wiring of the file-versioning
// satellite's confined staging area.
//
// The program dispatches the re-exec roles on its first line, before any
// ordinary host initialization: a process that was re-executed into the
// sandbox is a staging role, and it must never fall through into an
// ordinary session. The probe subcommand reports what this machine can
// confine.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/fileversion/host"
)

func main() {
	role, err := host.DispatchRole()
	if err != nil {
		fmt.Fprintln(os.Stderr, "fileversion:", err)
		os.Exit(2)
	}
	if role != "" {
		os.Exit(runRole(role, os.Args[1:]))
	}
	os.Exit(run(os.Args[1:]))
}

// runRole runs the body of a re-exec role.
//
// The launcher and the wrapper belong to the confined staging area and
// are not part of this build. A selected role therefore fails closed: it
// must not continue as an ordinary host, because the ordinary host would
// run outside the confinement the role was started for.
func runRole(role fileversion.Role, args []string) int {
	switch role {
	case fileversion.RoleLauncher, fileversion.RoleWrapper, fileversion.RolePayload:
		fmt.Fprintf(os.Stderr, "fileversion: role %q has no body in this build\n", role)
		return 2
	default:
		fmt.Fprintf(os.Stderr, "fileversion: unknown role %q\n", role)
		return 2
	}
}

// run runs the ordinary subcommands.
func run(args []string) int {
	if len(args) == 0 {
		usage(os.Stderr)
		return 2
	}
	switch args[0] {
	case "probe":
		return runProbe(args[1:])
	case "help", "-h", "--help":
		usage(os.Stdout)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "fileversion: unknown command %q\n", args[0])
		usage(os.Stderr)
		return 2
	}
}

// usage prints the subcommands.
func usage(w *os.File) {
	fmt.Fprintln(w, "usage: fileversion [probe [-writable]]")
}

// runProbe reports the capability probe's answer for this machine.
func runProbe(args []string) int {
	writable := false
	for _, arg := range args {
		switch arg {
		case "-writable":
			writable = true
		default:
			fmt.Fprintf(os.Stderr, "fileversion: unknown probe option %q\n", arg)
			return 2
		}
	}
	report, err := probeReport(writable)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fileversion:", err)
		return 1
	}
	fmt.Print(report)
	return 0
}

// probeReport builds the probe's report for this machine.
//
// The scope is a stand-in: the probe looks at the executable, the
// identity and the paths the sandbox would show, and none of those
// belong to a real operation.
func probeReport(writable bool) (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("the executable of this process cannot be named: %w", err)
	}
	root, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("the working directory cannot be read: %w", err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("the working directory cannot be resolved: %w", err)
	}
	scope := fileversion.StageScope{
		Operation: fileversion.OperationID("fileversion-probe"),
		Copy: fileversion.CopyState{
			CopyID:         "fileversion-probe-copy",
			RegistrationID: "fileversion-probe-registration",
			Generation:     1,
		},
		Root: root,
	}
	stager, err := fileversion.NewStager(scope, fileversion.Config{
		Executable:   executable,
		ServiceUID:   os.Getuid(),
		ServiceGID:   os.Getgid(),
		Root:         root,
		VisiblePaths: []string{root, os.TempDir()},
	})
	if err != nil {
		return "", err
	}
	capability := stager.Probe(context.Background(), fileversion.Requirements{
		Tool:     "probe",
		Target:   root,
		Writable: writable,
	})

	var report strings.Builder
	fmt.Fprintf(&report, "Mode: %s\n", capability.Mode)
	fmt.Fprintf(&report, "StopMethod: %s\n", measured(capability.StopMethod))
	fmt.Fprintf(&report, "StageBacking: %s\n", measured(capability.StageBacking))
	fmt.Fprintf(&report, "ProfileDigest: %s\n", measured(capability.ProfileDigest))
	report.WriteString("Reasons:\n")
	for _, reason := range capability.Reasons {
		fmt.Fprintf(&report, "  - %s (step %d, syscall %d, errno %d): %s\n",
			reason.Code, reason.Step, reason.Syscall, reason.Errno, reason.Detail)
	}
	return report.String(), nil
}

// measured names a value the probe has not measured yet.
func measured(value string) string {
	if value == "" {
		return "(not measured)"
	}
	return value
}

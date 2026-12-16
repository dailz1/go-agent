// Command fileversion is the reference wiring of the file-versioning
// satellite: the confined staging area, the managed session, the
// known-target edit tool, the confined shell, the approval flow and the
// fake modeling program.
//
// The program dispatches the re-exec roles on its first line, before any
// ordinary host initialization: a process that was re-executed into the
// sandbox is a staging role, and it must never fall through into an
// ordinary session. The probe subcommand reports what this machine can
// confine. The run subcommand opens one managed session over a managed
// directory and serves the prompts of the owner until the owner leaves.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"github.com/dailz1/go-agent/fileversion"
)

func main() {
	if handled, code := runStageArgs(os.Args[1:]); handled {
		os.Exit(code)
	}
	role, err := stageRole()
	if err != nil {
		fmt.Fprintln(os.Stderr, "fileversion:", err)
		os.Exit(2)
	}
	if role != "" {
		os.Exit(runRole(role, os.Args[1:]))
	}
	os.Exit(run(os.Args[1:]))
}

// stageRole is the role the sandbox re-executed this process as, read
// from the role marker alone.
//
// The body of each role authorizes the operation itself: it consumes the
// one-shot control record the launcher wrote for this process, so a
// process that reads the record before the body runs leaves the body
// nothing to authorize with. host.DispatchRole is for a host program
// without bodies; this program has them.
func stageRole() (fileversion.Role, error) {
	marker := os.Getenv(fileversion.EnvRoleMarker)
	if marker == "" {
		return "", nil
	}
	return fileversion.ParseRole(marker)
}

// runStageArgs runs the measure payload of the capability probe when the
// program was started as the command of the measurement: the request is
// on the standard input and the result on the standard output, so the
// dispatch comes before any ordinary initialization.
func runStageArgs(args []string) (handled bool, code int) {
	if len(args) == 0 || args[0] != stageMeasureArgument {
		return false, 0
	}
	if err := serveStageMeasure(); err != nil {
		fmt.Fprintf(os.Stderr, "fileversion: the measure payload failed: %v\n", err)
		return true, 72
	}
	return true, 0
}

// runRole runs the body of a re-exec role.
//
// The launcher and the wrapper are the host program under their role
// marker, and the library owns their bodies. The payload is the command
// itself and has no body here, so it fails closed: it must not continue
// as an ordinary host, because the ordinary host would run outside the
// confinement the role was started for.
func runRole(role fileversion.Role, args []string) int {
	serve, exit, ok := stageRoleBody(role)
	if !ok {
		fmt.Fprintf(os.Stderr, "fileversion: role %q has no body in this build\n", role)
		return 2
	}
	if err := serve(); err != nil {
		fmt.Fprintf(os.Stderr, "fileversion: the %s role failed: %v\n", role, err)
		return exit
	}
	return 0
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
	case "run":
		return runSession(args[1:])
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
	fmt.Fprintln(w, "usage: fileversion [probe [-writable] | run -workspace DIR [options]]")
	fmt.Fprintln(w, "run options: -repository DIR -registry FILE -store DIR -slot DIR -project NAME -copy ID -thread ID")
	fmt.Fprintln(w, "             -quota BYTES -max-iter N -codemode-paths a,b ; OPENAI_API_KEY, OPENAI_MODEL, OPENAI_BASE_URL")
}

// runSession opens one managed session and serves the prompts of the
// owner. An interrupt ends the serving; the savepoint of the round in
// flight is still waited for.
func runSession(args []string) int {
	settings, err := parseRunSettings(args)
	if errors.Is(err, errHelp) {
		usage(os.Stdout)
		return 0
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fileversion:", err)
		usage(os.Stderr)
		return 2
	}
	provider, err := settings.provider()
	if err != nil {
		fmt.Fprintln(os.Stderr, "fileversion:", err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return serve(ctx, settings, provider, os.Stdin, os.Stdout)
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

// probeReport builds the probe's report for this machine over the
// executable of this process.
func probeReport(writable bool) (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("the executable of this process cannot be named: %w", err)
	}
	return probeReportOf(executable, writable)
}

// probeReportOf builds the probe's report for this machine over the host
// program named.
//
// The scope is a stand-in: the probe looks at the executable, the
// identity and the paths the sandbox would show, and none of those
// belong to a real operation. The measurement is real: the host program
// is re-executed into the sandbox as the launcher, the wrapper and the
// command of the measurement.
func probeReportOf(executable string, writable bool) (string, error) {
	if executable == "" {
		return "", fmt.Errorf("the executable of this process cannot be named")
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
	cfg, err := stageConfig(executable, shellSettings{
		ServiceUID: os.Getuid(), ServiceGID: os.Getgid(), VisiblePaths: []string{root, os.TempDir()},
	}, root)
	if err != nil {
		return "", err
	}
	stager, err := fileversion.NewStager(scope, cfg)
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

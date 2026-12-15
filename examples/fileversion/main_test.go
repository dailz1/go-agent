package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/fileversion"
)

func TestProbeReportPrintsModeAndReasons(t *testing.T) {
	report, err := probeReport(false)
	if err != nil {
		t.Fatalf("probeReport: %v", err)
	}
	if !strings.Contains(report, "Mode: ") {
		t.Fatalf("the report names no mode: %q", report)
	}
	if !strings.Contains(report, "Reasons:") {
		t.Fatalf("the report names no reasons: %q", report)
	}
	if !strings.Contains(report, "WritableNotEstablished") {
		t.Fatalf("the report does not say why the writable profile is missing: %q", report)
	}
}

func TestProbeReportRefusesAWritableRequest(t *testing.T) {
	report, err := probeReport(true)
	if err != nil {
		t.Fatalf("probeReport: %v", err)
	}
	if !strings.Contains(report, "Mode: "+string(fileversion.ModeNeither)) {
		t.Fatalf("a writable request was not refused: %q", report)
	}
}

// TestParseRunSettingsDefaultsBesideTheWorkspace checks the options of
// the run subcommand: the repository, the registry and the store default
// to a directory beside the managed directory, the codemode paths to one
// path, and a missing value, an unknown option, a number that is none and
// a run without a managed directory are refused.
func TestParseRunSettingsDefaultsBesideTheWorkspace(t *testing.T) {
	settings, err := parseRunSettings([]string{"-workspace", "/tmp/work", "-quota", "4096", "-max-iter", "3", "-codemode-paths", "a,b"})
	if err != nil {
		t.Fatalf("parseRunSettings: %v", err)
	}
	beside := filepath.Join(filepath.Dir(settings.Workspace), ".work-fileversion")
	if settings.Repository != filepath.Join(beside, "repository") || settings.Registry != filepath.Join(beside, "roots.json") ||
		settings.Store != filepath.Join(beside, "store") || settings.Quota != 4096 || settings.MaxIterations != 3 ||
		strings.Join(settings.CodemodePaths, ",") != "a,b" || settings.Project != "main" || settings.Copy != "main" || settings.Thread != "main" {
		t.Fatalf("the defaults are not the ones beside the managed directory: %+v", settings)
	}
	settings, err = parseRunSettings([]string{"-workspace", "/tmp/work"})
	if err != nil || strings.Join(settings.CodemodePaths, ",") != "codemode.out" {
		t.Fatalf("the codemode paths default to %v, %v", settings.CodemodePaths, err)
	}
	for _, args := range [][]string{{}, {"-workspace"}, {"-workspace", "/w", "-slot"}, {"-workspace", "/w", "-quota", "x"}, {"-workspace", "/w", "-nope", "v"}} {
		if _, err := parseRunSettings(args); err == nil || errors.Is(err, errHelp) {
			t.Fatalf("the options %v were accepted: %v", args, err)
		}
	}
	if _, err := parseRunSettings([]string{"-workspace", "/w", "-help"}); !errors.Is(err, errHelp) {
		t.Fatalf("-help answered %v", err)
	}
	if _, err := parseRunSettings([]string{"-workspace", "/w", "-repository", "/r"}); err != nil {
		t.Fatalf("an explicit repository: %v", err)
	}
}

// TestRunSettingsPrepareCreatesTheDirectories checks that the run
// prepares the directories outside the managed directory and that the
// project settings carry the quota.
func TestRunSettingsPrepareCreatesTheDirectories(t *testing.T) {
	root := t.TempDir()
	settings := runSettings{
		Workspace: filepath.Join(root, "work"), Repository: filepath.Join(root, "r"), Registry: filepath.Join(root, "sub", "roots.json"),
		Store: filepath.Join(root, "s"), Project: "p", Copy: "c", Thread: "t", Quota: 7,
	}
	if err := settings.prepare(); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	for _, dir := range []string{settings.Repository, settings.Store, filepath.Dir(settings.Registry)} {
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			t.Fatalf("%s is not a directory: %v", dir, err)
		}
	}
	project := settings.project()
	if project.Quota != 7 || project.StoreNamespace != storeNamespace || project.WorkspacePath != settings.Workspace {
		t.Fatalf("the project settings: %+v", project)
	}
}

//go:build linux && amd64

package fileversion

import (
	"context"
	"debug/elf"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

// stageFixture is one prepared confined run: the live tree, the private
// copy that is bound onto it, a host path outside the tree and the
// approved runtime.
type stageFixture struct {
	base     string
	live     string
	copyTree string
	outside  string
	manifest RuntimeManifest
	bait     []stageBait
}

// stageBait is a descriptor the test opens before the run. It is opened
// without the close-on-exec flag on purpose, so the run has to prove
// that it does not reach the command.
type stageBait struct {
	fd   int
	dev  uint64
	ino  uint64
	path string
}

// stageTestBase returns the directory the fixtures live in. It is
// outside the temporary directory of the system, because the synthetic
// root mounts its own temporary directory over that path.
func stageTestBase(t *testing.T) string {
	t.Helper()
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("the source of the test cannot be named")
	}
	root := filepath.Join(filepath.Dir(filepath.Dir(source)), ".tmp", "fileversion-stage-test")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("the test base cannot be created: %v", err)
	}
	base, err := os.MkdirTemp(root, "run-")
	if err != nil {
		t.Fatalf("the test base cannot be created: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	return base
}

// stageFixtureFor prepares one confined run.
func stageFixtureFor(t *testing.T) *stageFixture {
	t.Helper()
	base := stageTestBase(t)
	fixture := &stageFixture{
		base:     base,
		live:     filepath.Join(base, "live"),
		copyTree: filepath.Join(base, "copy"),
		outside:  filepath.Join(base, "outside"),
	}
	for _, directory := range []string{
		filepath.Join(fixture.live, "sub"),
		filepath.Join(fixture.copyTree, "sub"),
		fixture.outside,
	} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatalf("the fixture directory %s cannot be created: %v", directory, err)
		}
	}
	stageWriteFile(t, filepath.Join(fixture.live, "data.txt"), "live bytes")
	stageWriteFile(t, filepath.Join(fixture.live, "sub", "secret.txt"), "live secret")
	stageWriteFile(t, filepath.Join(fixture.outside, "secret.txt"), "host secret")
	stageWriteFile(t, filepath.Join(fixture.copyTree, "data.txt"), "staged bytes")
	stageWriteFile(t, filepath.Join(fixture.copyTree, "sub", "nested.txt"), "staged nested")
	if err := os.Symlink(filepath.Join(fixture.live, "sub", "secret.txt"), filepath.Join(fixture.copyTree, "escape")); err != nil {
		t.Fatalf("the fixture symlink cannot be created: %v", err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("the test executable cannot be named: %v", err)
	}
	fixture.manifest = stageRuntimeFor(t, executable)
	fixture.bait = []stageBait{
		stageOpenBait(t, fixture.live),
		stageOpenBait(t, fixture.outside),
		stageOpenBait(t, fixture.copyTree),
	}
	session := filepath.Join(base, "session.store")
	log := filepath.Join(base, "run.log")
	stageWriteFile(t, session, "session")
	stageWriteFile(t, log, "log")
	fixture.bait = append(fixture.bait, stageOpenBait(t, session), stageOpenBait(t, log))
	// A harmless bait: an empty file that no writer can use. It is
	// opened without the close-on-exec flag on purpose, so the run has
	// to prove at the final exec boundary that it does not reach the
	// command even though it could have.
	harmless := filepath.Join(base, "harmless.txt")
	stageWriteFile(t, harmless, "")
	fixture.bait = append(fixture.bait, stageOpenBait(t, harmless))
	return fixture
}

// stageRuntimeFor names the files the payload needs: the program itself
// and, when it is linked dynamically, the loader and the libraries it
// asks for. The synthetic root carries no host filesystem, so a payload
// that needs a loader has to bring it.
func stageRuntimeFor(t *testing.T, binary string) RuntimeManifest {
	t.Helper()
	files := []RuntimeFile{{Source: binary, Target: "/payload/stage.test", Mode: 0o755}}
	program, err := elf.Open(binary)
	if err != nil {
		t.Fatalf("the payload cannot be read: %v", err)
	}
	defer program.Close()
	for _, segment := range program.Progs {
		if segment.Type != elf.PT_INTERP {
			continue
		}
		data := make([]byte, segment.Filesz)
		if _, err := segment.ReadAt(data, 0); err != nil {
			t.Fatalf("the loader of the payload cannot be read: %v", err)
		}
		interpreter := strings.TrimRight(string(data), "\x00")
		resolved, err := filepath.EvalSymlinks(interpreter)
		if err != nil {
			t.Fatalf("the loader %s cannot be resolved: %v", interpreter, err)
		}
		files = append(files, RuntimeFile{Source: resolved, Target: interpreter, Mode: 0o755})
		break
	}
	libraries, err := program.ImportedLibraries()
	if err != nil {
		t.Fatalf("the libraries of the payload cannot be read: %v", err)
	}
	for _, name := range libraries {
		path := stageFindLibrary(name)
		if path == "" {
			t.Fatalf("the library %s of the payload cannot be found", name)
		}
		files = append(files, RuntimeFile{Source: path, Target: path, Mode: 0o755})
	}
	manifest, err := NewRuntimeManifest(files)
	if err != nil {
		t.Fatalf("the runtime manifest cannot be built: %v", err)
	}
	return manifest
}

// stageFindLibrary looks for a shared library in the directories the
// loader searches.
func stageFindLibrary(name string) string {
	for _, directory := range []string{"/lib64", "/usr/lib64", "/lib", "/usr/lib", "/lib/x86_64-linux-gnu", "/usr/lib/x86_64-linux-gnu"} {
		candidate := filepath.Join(directory, name)
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return ""
}

// stageWriteFile writes a file of the fixture.
func stageWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("the fixture file %s cannot be written: %v", path, err)
	}
}

// stageOpenBait opens a descriptor the run must not let through.
func stageOpenBait(t *testing.T, path string) stageBait {
	t.Helper()
	descriptor, err := syscall.Open(path, syscall.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("the bait descriptor %s cannot be opened: %v", path, err)
	}
	t.Cleanup(func() { syscall.Close(descriptor) })
	var stat syscall.Stat_t
	if err := syscall.Fstat(descriptor, &stat); err != nil {
		t.Fatalf("the bait descriptor %s cannot be examined: %v", path, err)
	}
	return stageBait{fd: descriptor, dev: uint64(stat.Dev), ino: stat.Ino, path: path}
}

// stageRequireConfinement skips the confinement tests on a machine that
// cannot confine, and fails them in the certified mode.
func stageRequireConfinement(t *testing.T, root string) {
	t.Helper()
	capability := stageProbeCapability(t, root)
	if capability.Mode != ModeNeither {
		return
	}
	if os.Getenv("FILEVERSION_CERTIFY") == "1" {
		t.Fatalf("the certified run cannot confine on this machine: %v", capability.Reasons)
	}
	t.Skipf("this machine cannot confine: %v", capability.Reasons)
}

// stageProbeCapability asks the probe what this machine can give.
func stageProbeCapability(t *testing.T, root string) Capability {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("the test executable cannot be named: %v", err)
	}
	scope := StageScope{
		Operation: OperationID("stage-test"),
		Copy:      CopyState{CopyID: "copy-1", RegistrationID: "registration-1", Generation: 1},
		Root:      root,
	}
	stager, err := NewStager(scope, Config{
		Executable: executable,
		ServiceUID: os.Getuid(),
		ServiceGID: os.Getgid(),
		Root:       root,
	})
	if err != nil {
		t.Fatalf("NewStager: %v", err)
	}
	return stager.Probe(context.Background(), Requirements{Tool: "stage-test", Target: root})
}

// stageRun runs the command inside the stage and returns what the
// payload saw.
func stageRun(t *testing.T, fixture *stageFixture, ops []stageProbeOp) (Outcome, stageProbeResult) {
	t.Helper()
	return stageRunWithArgs(t, fixture, ops)
}

// stageRunWithArgs runs the command inside the stage with extra
// arguments for the host program.
func stageRunWithArgs(t *testing.T, fixture *stageFixture, ops []stageProbeOp, extra ...string) (Outcome, stageProbeResult) {
	t.Helper()
	probe, err := json.Marshal(stageProbe{Ops: ops})
	if err != nil {
		t.Fatalf("the probe cannot be written: %v", err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("the test executable cannot be named: %v", err)
	}
	outcome, err := LaunchConfined(context.Background(), ConfineRequest{
		HostProgram: executable,
		HostArgs:    append([]string{"-test.run=^TestStageNoSuchTest$"}, extra...),
		Workspace:   fixture.live,
		SlotTree:    fixture.copyTree,
		Runtime:     fixture.manifest,
		Command: Command{
			Path:  "/payload/stage.test",
			Args:  []string{"/payload/stage.test", stagePayloadArgument},
			Env:   []string{"PATH=/bin:/usr/bin", "FILEVERSION_BAIT=secret"},
			Dir:   fixture.live,
			Stdin: probe,
		},
		ServiceUID: os.Getuid(),
		ServiceGID: os.Getgid(),
	})
	if err != nil {
		t.Fatalf("LaunchConfined: %v", err)
	}
	var result stageProbeResult
	if err := json.Unmarshal(outcome.Stdout, &result); err != nil {
		t.Fatalf("the payload result cannot be read: %v (exit %d, stdout %q, stderr %q)", err, outcome.ExitCode, outcome.Stdout, outcome.Stderr)
	}
	return outcome, result
}

// stageAttempt returns the errno of one attempted call.
func stageAttempt(t *testing.T, result stageProbeResult, name string) int {
	t.Helper()
	for _, op := range result.Ops {
		if op.Kind == "attempt" && op.Name == name {
			return op.Num
		}
	}
	t.Fatalf("the probe makes no attempt of %s: %+v", name, result.Ops)
	return 0
}

// stageOp returns the result of one step of the probe.
func stageOp(t *testing.T, result stageProbeResult, kind, path string) stageProbeOpResult {
	t.Helper()
	for _, op := range result.Ops {
		if op.Kind == kind && op.Path == path {
			return op
		}
	}
	t.Fatalf("the probe reports no %s of %s: %+v", kind, path, result.Ops)
	return stageProbeOpResult{}
}

func TestStageAbsoluteSymlinkAndChdir(t *testing.T) {
	fixture := stageFixtureFor(t)
	stageRequireConfinement(t, fixture.base)
	dataPath := filepath.Join(fixture.live, "data.txt")
	secretPath := filepath.Join(fixture.live, "sub", "secret.txt")
	escapePath := filepath.Join(fixture.live, "escape")
	outsidePath := filepath.Join(fixture.outside, "secret.txt")
	writtenPath := filepath.Join(fixture.live, "written.txt")
	_, result := stageRun(t, fixture, []stageProbeOp{
		{Kind: "read", Path: dataPath},
		{Kind: "read", Path: secretPath},
		{Kind: "read", Path: escapePath},
		{Kind: "read", Path: outsidePath},
		{Kind: "exists", Path: "/.old"},
		{Kind: "exists", Path: "/proc"},
		{Kind: "exists", Path: "/etc"},
		{Kind: "cwd"},
		{Kind: "chdir", Path: filepath.Join(fixture.live, "sub")},
		{Kind: "read", Path: "secret.txt"},
		{Kind: "write", Path: writtenPath, Data: "written in the stage"},
		{Kind: "read", Path: dataPath},
	})

	if got := stageOp(t, result, "read", dataPath); got.Text != "staged bytes" {
		t.Fatalf("the workspace path holds %q, want the staged bytes", got.Text)
	}
	if got := stageOp(t, result, "read", secretPath); got.OK {
		t.Fatalf("the live secret is readable inside the stage: %q", got.Text)
	}
	if got := stageOp(t, result, "read", escapePath); got.OK {
		t.Fatalf("the symlink into the live tree is readable inside the stage: %q", got.Text)
	}
	if got := stageOp(t, result, "read", outsidePath); got.OK {
		t.Fatalf("a host path outside the workspace is readable inside the stage: %q", got.Text)
	}
	for _, path := range []string{"/.old", "/proc", "/etc"} {
		if got := stageOp(t, result, "exists", path); got.OK {
			t.Fatalf("the stage shows %s", path)
		}
	}
	if got := stageOp(t, result, "cwd", ""); got.Text != fixture.live {
		t.Fatalf("the working directory is %q, want %q", got.Text, fixture.live)
	}
	if got := stageOp(t, result, "chdir", filepath.Join(fixture.live, "sub")); !got.OK {
		t.Fatalf("the copy cannot be entered: %s", got.Err)
	}
	if got := stageOp(t, result, "read", "secret.txt"); got.OK {
		t.Fatalf("the live secret is readable after the change of directory: %q", got.Text)
	}
	if got := stageOp(t, result, "write", writtenPath); !got.OK {
		t.Fatalf("the copy cannot be written: %s", got.Err)
	}
	if got := stageOp(t, result, "read", dataPath); got.Text != "staged bytes" {
		t.Fatalf("the workspace path holds %q after the write, want the staged bytes", got.Text)
	}

	live, err := os.ReadFile(filepath.Join(fixture.live, "data.txt"))
	if err != nil {
		t.Fatalf("the live tree cannot be read: %v", err)
	}
	if string(live) != "live bytes" {
		t.Fatalf("the live tree holds %q, want the live bytes", live)
	}
	if _, err := os.Stat(filepath.Join(fixture.live, "written.txt")); err == nil {
		t.Fatal("the live tree carries a file the stage wrote")
	}
	if _, err := os.Stat(filepath.Join(fixture.copyTree, "written.txt")); err != nil {
		t.Fatalf("the copy carries no file the stage wrote: %v", err)
	}
}

// TestStageRefusesReservedWorkspacePaths checks that a workspace path
// that would sit on a runtime path is refused before anything starts.
func TestStageRefusesReservedWorkspacePaths(t *testing.T) {
	fixture := stageFixtureFor(t)
	stageRequireConfinement(t, fixture.base)
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("the test executable cannot be named: %v", err)
	}
	for _, reserved := range []string{"/", "/usr", "/bin", "/etc", "/tmp"} {
		_, err := LaunchConfined(context.Background(), ConfineRequest{
			HostProgram: executable,
			HostArgs:    []string{"-test.run=^TestStageNoSuchTest$"},
			Workspace:   reserved,
			SlotTree:    fixture.copyTree,
			Runtime:     fixture.manifest,
			Command: Command{
				Path: "/payload/stage.test",
				Args: []string{"/payload/stage.test", stagePayloadArgument},
			},
			ServiceUID: os.Getuid(),
			ServiceGID: os.Getgid(),
		})
		if err == nil {
			t.Fatalf("the reserved workspace path %s was accepted", reserved)
		}
		if !strings.Contains(err.Error(), "reserved runtime path") {
			t.Fatalf("the refusal of %s does not name the reserved path: %v", reserved, err)
		}
	}
}

// TestStageExecThreadKeepsTheProfile moves the wrapper between the
// profile and the exec. The command must still run without
// capabilities, without the host descriptors and under the profile.
func TestStageExecThreadKeepsTheProfile(t *testing.T) {
	fixture := stageFixtureFor(t)
	stageRequireConfinement(t, fixture.base)
	bait := fixture.bait[0]
	_, result := stageRunWithArgs(t, fixture, []stageProbeOp{
		{Kind: "caps"},
		{Kind: "fd", FD: bait.fd, Dev: bait.dev, Ino: bait.ino},
		{Kind: "attempt", Name: "mount"},
		{Kind: "attempt", Name: "socket"},
	}, stageYieldArgument)
	if got := stageOp(t, result, "caps", ""); got.Num != 0 {
		t.Fatalf("the command keeps the capability set %d, want none", got.Num)
	}
	if got := stageOp(t, result, "fd", ""); got.Open && got.Dev == bait.dev && got.Ino == bait.ino {
		t.Fatalf("the descriptor of %s reaches the command", bait.path)
	}
	for _, name := range []string{"mount", "socket"} {
		if errno := stageAttempt(t, result, name); errno != int(syscall.EPERM) {
			t.Fatalf("the call %s returned %d, want %d", name, errno, syscall.EPERM)
		}
	}
}

func TestMountTableAndExecDescriptors(t *testing.T) {
	fixture := stageFixtureFor(t)
	stageRequireConfinement(t, fixture.base)
	ops := []stageProbeOp{}
	for _, bait := range fixture.bait {
		ops = append(ops, stageProbeOp{Kind: "fd", FD: bait.fd, Dev: bait.dev, Ino: bait.ino})
	}
	ops = append(ops,
		stageProbeOp{Kind: "exists", Path: "/.old"},
		stageProbeOp{Kind: "exists", Path: "/proc"},
		stageProbeOp{Kind: "exists", Path: "/sys"},
		stageProbeOp{Kind: "read", Path: filepath.Join(fixture.live, "data.txt")},
	)
	_, result := stageRun(t, fixture, ops)
	for index, bait := range fixture.bait {
		got := result.Ops[index]
		if got.Open && got.Dev == bait.dev && got.Ino == bait.ino {
			t.Fatalf("the descriptor of %s reaches the command", bait.path)
		}
	}
	harmless := fixture.bait[len(fixture.bait)-1]
	if got := result.Ops[len(result.Ops)-1]; got.Open && got.Dev == harmless.dev && got.Ino == harmless.ino {
		t.Fatalf("the harmless descriptor of %s reaches the command", harmless.path)
	}
	for _, path := range []string{"/.old", "/proc", "/sys"} {
		if got := stageOp(t, result, "exists", path); got.OK {
			t.Fatalf("the stage shows %s", path)
		}
	}
	if got := stageOp(t, result, "read", filepath.Join(fixture.live, "data.txt")); got.Text != "staged bytes" {
		t.Fatalf("the workspace path holds %q (err %q), want the staged bytes", got.Text, got.Err)
	}

	host, err := hostMountFor(fixture.copyTree)
	if err != nil {
		t.Fatalf("the mount of the copy cannot be found: %v", err)
	}
	workspace := fixture.live
	slot := fixture.copyTree
	root := strings.TrimPrefix(slot, host.Point)
	if host.Root != "/" {
		root = host.Root + root
	}
	good := strings.Join([]string{
		"1 0 0:1 / / ro,nosuid,nodev - tmpfs tmpfs rw,size=32768k",
		fmt.Sprintf("2 1 %s %s %s rw,nosuid,nodev,noexec - %s %s rw",
			host.Device, root, workspace, host.FSType, host.Source),
		"3 1 0:3 / /tmp rw,nosuid,nodev,noexec - tmpfs tmpfs rw,size=8192k",
	}, "\n")
	if err := VerifyStageMountTableText(good, workspace, slot, false); err != nil {
		t.Fatalf("the expected mount table was refused: %v", err)
	}
	defects := map[string]string{
		"a shared mount":             strings.Replace(good, "3 1 0:3 / /tmp", "3 1 0:3 / /tmp shared:2", 1),
		"a master mount":             strings.Replace(good, "3 1 0:3 / /tmp", "3 1 0:3 / /tmp master:3", 1),
		"a copy without noexec":      strings.Replace(good, ",nosuid,nodev,noexec -", ",nosuid,nodev -", 1),
		"a copy from another source": strings.Replace(good, " "+host.Source+" rw", " /dev/other rw", 1),
		"a root that is not read-only": strings.Replace(good,
			"1 0 0:1 / / ro,nosuid,nodev", "1 0 0:1 / / rw,nosuid,nodev", 1),
		"the old root": good + "\n4 1 0:4 / /old rw,nosuid,nodev - " + host.FSType + " " + host.Source + " rw",
	}
	for name, table := range defects {
		if err := VerifyStageMountTableText(table, workspace, slot, false); err == nil {
			t.Fatalf("the mount table with %s was accepted", name)
		}
	}
}

func TestPayloadCredentialsAndNoOutsideService(t *testing.T) {
	fixture := stageFixtureFor(t)
	stageRequireConfinement(t, fixture.base)
	socketDir, err := os.MkdirTemp("", "fv-control-")
	if err != nil {
		t.Fatalf("the control socket directory cannot be created: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(socketDir) })
	control := filepath.Join(socketDir, "control.sock")
	listener := stageOpenControlSocket(t, control)
	defer syscall.Close(listener)
	_, result := stageRun(t, fixture, []stageProbeOp{
		{Kind: "caps"},
		{Kind: "env"},
		{Kind: "attempt", Name: "connect", Path: control},
		{Kind: "attempt", Name: "setuid"},
	})

	if got := stageOp(t, result, "caps", ""); got.Num != 0 {
		t.Fatalf("the command keeps the capability set %d, want none", got.Num)
	}
	environment := stageOp(t, result, "env", "").Env
	want := []string{
		"PATH=/bin:/usr/bin",
		"HOME=/tmp",
		"TMPDIR=/tmp",
		"LANG=C",
		"LC_ALL=C",
		"TZ=UTC",
		"PWD=" + fixture.live,
	}
	if len(environment) != len(want) {
		t.Fatalf("the command sees the environment %v, want %v", environment, want)
	}
	for _, name := range want {
		if !stageContains(environment, name) {
			t.Fatalf("the environment %v does not carry %s", environment, name)
		}
	}
	if stageContains(environment, "FILEVERSION_BAIT=secret") {
		t.Fatalf("the host environment reaches the command: %v", environment)
	}
	if errno := stageAttempt(t, result, "connect"); errno == 0 {
		t.Fatal("the command reached the host control socket")
	}
	if errno := stageAttempt(t, result, "setuid"); errno == 0 {
		t.Fatal("the command changed its credentials")
	}
}

func TestPayloadGroupsJudgedByReachability(t *testing.T) {
	fixture := stageFixtureFor(t)
	stageRequireConfinement(t, fixture.base)
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatalf("the groups of the process cannot be read: %v", err)
	}
	if len(groups) == 0 {
		if os.Getenv("FILEVERSION_CERTIFY") == "1" {
			t.Fatal("the certified run has no group to judge the reachability with")
		}
		t.Skip("this process holds no supplementary group, so the reachability cannot be judged")
	}
	_, result := stageRun(t, fixture, []stageProbeOp{
		{Kind: "read", Path: filepath.Join(fixture.live, "data.txt")},
	})
	if got := stageOp(t, result, "read", filepath.Join(fixture.live, "data.txt")); got.Text != "staged bytes" {
		t.Fatalf("the workspace path holds %q (err %q), want the staged bytes", got.Text, got.Err)
	}

	reachable := filepath.Join(fixture.copyTree, "reachable.txt")
	stageWriteFile(t, reachable, "reachable")
	if err := os.Chown(reachable, -1, groups[0]); err != nil {
		t.Fatalf("the reachable fixture cannot be given to the group: %v", err)
	}
	if err := os.Chmod(reachable, 0o660); err != nil {
		t.Fatalf("the reachable fixture cannot be made group-writable: %v", err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("the test executable cannot be named: %v", err)
	}
	_, err = LaunchConfined(context.Background(), ConfineRequest{
		HostProgram: executable,
		HostArgs:    []string{"-test.run=^TestStageNoSuchTest$"},
		Workspace:   fixture.live,
		SlotTree:    fixture.copyTree,
		Runtime:     fixture.manifest,
		Command: Command{
			Path: "/payload/stage.test",
			Args: []string{"/payload/stage.test", stagePayloadArgument},
		},
		ServiceUID: os.Getuid(),
		ServiceGID: os.Getgid(),
	})
	if err == nil {
		t.Fatal("a copy that a held group may write was accepted")
	}
	if !errors.Is(err, ErrConfinementUnavailable) {
		t.Fatalf("the refusal is %v, want ErrConfinementUnavailable", err)
	}
	if !strings.Contains(err.Error(), "writable through group") {
		t.Fatalf("the refusal does not name the group: %v", err)
	}
}

func TestSeccompDeniesMountNamespaceAndSockets(t *testing.T) {
	fixture := stageFixtureFor(t)
	stageRequireConfinement(t, fixture.base)
	_, result := stageRun(t, fixture, []stageProbeOp{
		{Kind: "attempt", Name: "mount"},
		{Kind: "attempt", Name: "unshare"},
		{Kind: "attempt", Name: "socket"},
		{Kind: "attempt", Name: "ptrace"},
		{Kind: "attempt", Name: "clone3"},
		{Kind: "attempt", Name: "opendirect", Path: filepath.Join(fixture.live, "data.txt")},
		{Kind: "attempt", Name: "iouring"},
	})
	for _, name := range []string{"mount", "unshare", "socket", "ptrace"} {
		if errno := stageAttempt(t, result, name); errno != int(syscall.EPERM) {
			t.Fatalf("the call %s returned %d, want %d", name, errno, syscall.EPERM)
		}
	}
	if errno := stageAttempt(t, result, "clone3"); errno != int(syscall.ENOSYS) {
		t.Fatalf("the call clone3 returned %d, want %d", errno, syscall.ENOSYS)
	}
	for _, name := range []string{"opendirect", "iouring"} {
		if errno := stageAttempt(t, result, name); errno != int(syscall.EPERM) {
			t.Fatalf("the call %s returned %d, want %d", name, errno, syscall.EPERM)
		}
	}
}

func TestOutputOverflowStopsRun(t *testing.T) {
	fixture := stageFixtureFor(t)
	stageRequireConfinement(t, fixture.base)
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("the test executable cannot be named: %v", err)
	}
	probe, err := json.Marshal(stageProbe{Ops: []stageProbeOp{{Kind: "flood"}}})
	if err != nil {
		t.Fatalf("the probe cannot be written: %v", err)
	}
	outcome, err := LaunchConfined(context.Background(), ConfineRequest{
		HostProgram: executable,
		HostArgs:    []string{"-test.run=^TestStageNoSuchTest$"},
		Workspace:   fixture.live,
		SlotTree:    fixture.copyTree,
		Runtime:     fixture.manifest,
		Command: Command{
			Path:  "/payload/stage.test",
			Args:  []string{"/payload/stage.test", stagePayloadArgument},
			Stdin: probe,
		},
		ServiceUID: os.Getuid(),
		ServiceGID: os.Getgid(),
	})
	if err == nil {
		t.Fatalf("the run of an overflowing command ended with %d", outcome.ExitCode)
	}
	if !errors.Is(err, ErrStageOutputOverflow) {
		t.Fatalf("the run returned %v, want ErrStageOutputOverflow", err)
	}
	if len(outcome.Stdout)+len(outcome.Stderr) > stageOutputCap {
		t.Fatalf("the run kept %d bytes of output, over the %d byte cap",
			len(outcome.Stdout)+len(outcome.Stderr), stageOutputCap)
	}
}

// stageOpenControlSocket opens a unix socket on the host that the
// command inside the stage must not reach.
func stageOpenControlSocket(t *testing.T, path string) int {
	t.Helper()
	descriptor, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("the control socket cannot be created: %v", err)
	}
	if err := syscall.Bind(descriptor, &syscall.SockaddrUnix{Name: path}); err != nil {
		syscall.Close(descriptor)
		t.Fatalf("the control socket cannot be bound: %v", err)
	}
	if err := syscall.Listen(descriptor, 1); err != nil {
		syscall.Close(descriptor)
		t.Fatalf("the control socket cannot listen: %v", err)
	}
	return descriptor
}

// stageContains reports whether the list carries the entry.
func stageContains(list []string, entry string) bool {
	for _, item := range list {
		if item == entry {
			return true
		}
	}
	return false
}

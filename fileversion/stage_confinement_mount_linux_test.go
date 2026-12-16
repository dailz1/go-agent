//go:build linux && amd64

package fileversion

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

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

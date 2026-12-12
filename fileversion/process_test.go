package fileversion

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	envScenario = "FILEVERSION_PROCESS_SCENARIO"
	envRepo     = "FILEVERSION_PROCESS_REPO"
	envWork     = "FILEVERSION_PROCESS_WORKSPACE"
	envStep     = "FILEVERSION_PROCESS_STEP"
	envTag      = "FILEVERSION_PROCESS_TAG"

	// childDeadline bounds every handshake. It exists to turn a hang into a
	// failure; nothing waits on it for correctness.
	childDeadline = 60 * time.Second
)

// TestProcessChild is the child-process entry. It does nothing unless the

// parent selected a scenario through the environment.

type childProc struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	lines chan string
	errs  chan error
}

func startChild(t *testing.T, scenario string, env ...string) *childProc {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("locate the test binary: %v", err)
	}
	cmd := exec.Command(self, "-test.run=^TestProcessChild$")
	cmd.Env = append(os.Environ(), envScenario+"="+scenario)
	cmd.Env = append(cmd.Env, env...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	c := &childProc{cmd: cmd, stdin: stdin, lines: make(chan string, 64), errs: make(chan error, 1)}
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			c.lines <- scanner.Text()
		}
		c.errs <- scanner.Err()
		close(c.lines)
	}()
	t.Cleanup(func() {
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	})
	return c
}

func (c *childProc) expect(t *testing.T, prefix string) string {
	t.Helper()
	deadline := time.After(childDeadline)
	for {
		select {
		case line, ok := <-c.lines:
			if !ok {
				t.Fatalf("child exited before printing %q", prefix)
			}
			if strings.HasPrefix(line, prefix) {
				return line
			}
			if strings.HasPrefix(line, "error:") {
				t.Fatalf("child failed: %s", line)
			}
		case <-deadline:
			t.Fatalf("no %q from the child within %s", prefix, childDeadline)
		}
	}
}

func (c *childProc) send(t *testing.T, line string) {
	t.Helper()
	if _, err := io.WriteString(c.stdin, line+"\n"); err != nil {
		t.Fatalf("write to the child: %v", err)
	}
}

func (c *childProc) wait(t *testing.T) int {
	t.Helper()
	_ = c.stdin.Close()
	err := c.cmd.Wait()
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("wait for the child: %v", err)
	}
	return exit.ExitCode()
}

func processRepo(t *testing.T) (string, string) {
	t.Helper()
	base := t.TempDir()
	repo := filepath.Join(base, "repofs", "repo")
	ws := filepath.Join(base, "wsfs", "ws")
	for _, dir := range []string{filepath.Dir(repo), filepath.Dir(ws)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("prepare %s: %v", dir, err)
		}
	}
	s, err := Create(t.Context(), repo)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.CommitNode(t.Context(), "op:process-base", NodeRequest{
		NewLine: "main", Changes: []Change{blobChange("base.txt", "base", 0o644)},
	}); err != nil {
		t.Fatalf("base commit: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return repo, ws
}

// TestProcess_DeadHolderTakenOver kills a process that holds the project lock

// and shows that another process takes the lock over and reads the same

// state. This is process-recovery evidence, not power-loss evidence.

func TestProcess_DeadHolderTakenOver(t *testing.T) {
	if !platformSupported() {
		t.Skip("repository locking unavailable")
	}
	repo, _ := processRepo(t)
	s, err := Open(t.Context(), repo)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = s.Close() }()

	child := startChild(t, "holder", envRepo+"="+repo)
	child.expect(t, "locked")
	if _, err := s.lockExclusiveNB(); err == nil {
		t.Fatal("the project lock was free while the child held it")
	}

	if err := child.cmd.Process.Kill(); err != nil {
		t.Fatalf("kill the holder: %v", err)
	}
	if code := child.wait(t); code == 0 {
		t.Fatal("the killed holder exited cleanly")
	}

	release, err := s.lockExclusiveNB()
	if err != nil {
		t.Fatalf("the dead holder still owns the project lock: %v", err)
	}
	release()
	assertInvariants(t, s)
	assertUsageMatchesTraversal(t, s)
}

// TestProcess_CrashAtStepKReopensConsistent kills a committing process after

// its k-th durable action and checks that another process reopens a

// consistent repository. The cut leaves every unpromoted byte on disk, which

// is what a killed process does; it is not a power cut.

func TestProcess_CrashAtStepKReopensConsistent(t *testing.T) {
	if !platformSupported() {
		t.Skip("repository locking unavailable")
	}
	probeRepo, probeWS := processRepo(t)
	probe := startChild(t, "crash", envRepo+"="+probeRepo, envWork+"="+probeWS, envStep+"=0")
	line := probe.expect(t, "total=")
	if code := probe.wait(t); code != 0 {
		t.Fatalf("the reference child exited with %d", code)
	}
	total, err := strconv.Atoi(strings.TrimPrefix(line, "total="))
	if err != nil || total == 0 {
		t.Fatalf("reference durable actions = %q", line)
	}

	for k := 1; k <= total; k++ {
		t.Run(fmt.Sprintf("k=%d", k), func(t *testing.T) {
			repo, ws := processRepo(t)
			child := startChild(t, "crash", envRepo+"="+repo, envWork+"="+ws, envStep+"="+strconv.Itoa(k))
			if code := child.wait(t); code != 3 {
				t.Fatalf("child exit code %d, want the cut at step %d", code, k)
			}
			s, err := Open(t.Context(), repo)
			if err != nil {
				t.Fatalf("reopen after the crash at step %d: %v", k, err)
			}
			defer func() { _ = s.Close() }()
			assertInvariants(t, s)
			assertUsageMatchesTraversal(t, s)
			assertNoStageTemps(t, s)
		})
	}
}

// TestProcess_TwoLiveProcessesInvariant runs two live processes through 50

// commits and reads each, with a sweep between every step, and checks the

// invariants on the result.

func TestProcess_TwoLiveProcessesInvariant(t *testing.T) {
	if !platformSupported() {
		t.Skip("repository locking unavailable")
	}
	repo, _ := processRepo(t)
	s, err := Open(t.Context(), repo)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = s.Close() }()

	first := startChild(t, "commit", envRepo+"="+repo, envTag+"=alpha")
	second := startChild(t, "commit", envRepo+"="+repo, envTag+"=beta")
	for round := 0; round < 50; round++ {
		for _, child := range []*childProc{first, second} {
			child.send(t, "go")
			child.expect(t, "done")
			if _, err := s.Sweep(t.Context()); err != nil {
				t.Fatalf("sweep after round %d: %v", round, err)
			}
		}
	}
	for _, child := range []*childProc{first, second} {
		if code := child.wait(t); code != 0 {
			t.Fatalf("child exit code %d", code)
		}
	}

	assertInvariants(t, s)
	assertUsageMatchesTraversal(t, s)
	lines, err := s.Lines(t.Context())
	if err != nil {
		t.Fatalf("lines: %v", err)
	}
	if len(lines) != 3 {
		t.Fatalf("lines = %+v, want main plus one line per process", lines)
	}
	for _, line := range lines {
		if line.Name == "main" {
			continue
		}
		if s.idx.nodes[line.Head] == nil {
			t.Fatalf("line %v head %v is missing", line.ID, line.Head)
		}
	}
}

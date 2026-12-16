package fileversion

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"testing"
)

// TestProcessChild is the child-process entry. It does nothing unless the
// parent selected a scenario through the environment.
func TestProcessChild(t *testing.T) {
	scenario := os.Getenv(envScenario)
	if scenario == "" {
		t.Skip("child process entry")
	}
	repo, ws := os.Getenv(envRepo), os.Getenv(envWork)
	tag := os.Getenv(envTag)
	switch scenario {
	case "holder":
		childHoldLock(t, repo)
	case "crash":
		childCrashAtStep(t, repo, ws)
	case "commit":
		childCommitLoop(t, repo, tag)
	default:
		t.Fatalf("unknown scenario %q", scenario)
	}
}

func childHoldLock(t *testing.T, repo string) {
	s, err := Open(context.Background(), repo)
	if err != nil {
		fmt.Println("error:", err)
		os.Exit(2)
	}
	if _, err := s.lockExclusive(context.Background()); err != nil {
		fmt.Println("error:", err)
		os.Exit(2)
	}
	fmt.Println("locked")
	// The parent kills this process while it holds the project lock.
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func childCrashAtStep(t *testing.T, repo, ws string) {
	step, _ := strconv.Atoi(os.Getenv(envStep))
	set := newModelFSSet(t, repo, ws)
	s, err := Open(context.Background(), repo, withFS(set))
	if err != nil {
		fmt.Println("error:", err)
		os.Exit(2)
	}
	main := childMainLine(s)
	set.events.reset()
	if step > 0 {
		set.events.arm(step, func() { os.Exit(3) })
	}
	if _, err := s.CommitNode(context.Background(), "op:process-crash", NodeRequest{
		Line: main.ID, Parent: main.Head,
		Changes: []Change{
			blobChange("crash/a.txt", "process crash payload", 0o644),
			blobChange("crash/b.txt", "second payload", 0o644),
		},
	}); err != nil {
		fmt.Println("error:", err)
		os.Exit(2)
	}
	set.events.disarm()
	fmt.Printf("total=%d\n", set.events.total())
}

func childCommitLoop(t *testing.T, repo, tag string) {
	s, err := Open(context.Background(), repo)
	if err != nil {
		fmt.Println("error:", err)
		os.Exit(2)
	}
	main := childMainLine(s)
	var line LineID
	head := main.Head
	in := bufio.NewScanner(os.Stdin)
	out := bufio.NewWriter(os.Stdout)
	for round := 0; in.Scan(); round++ {
		if in.Text() != "go" {
			continue
		}
		request := NodeRequest{
			Line: line, Parent: head,
			Changes: []Change{blobChange(fmt.Sprintf("%s-%d.txt", tag, round), fmt.Sprintf("payload %s %d", tag, round), 0o644)},
		}
		if round == 0 {
			request = NodeRequest{
				NewLine: tag, Parent: head,
				Changes: request.Changes,
			}
		}
		result, err := s.CommitNode(context.Background(), fmt.Sprintf("op:%s-%d", tag, round), request)
		if err != nil {
			fmt.Println("error:", err)
			os.Exit(2)
		}
		line, head = result.Line, result.ID
		if _, err := s.Manifest(context.Background(), head); err != nil {
			fmt.Println("error:", err)
			os.Exit(2)
		}
		fmt.Fprintln(out, "done")
		if err := out.Flush(); err != nil {
			os.Exit(2)
		}
	}
}

func childMainLine(s *Store) LineInfo {
	lines, err := s.Lines(context.Background())
	if err != nil {
		fmt.Println("error:", err)
		os.Exit(2)
	}
	for _, line := range lines {
		if line.Name == "main" {
			return line
		}
	}
	fmt.Println("error: no main line", lines)
	os.Exit(2)
	return LineInfo{}
}

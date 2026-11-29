//go:build linux

package codemode

import (
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Linux UAPI scheduling policies the backend refuses to inherit.
const (
	schedFIFO = 1
	schedRR   = 2
)

// platformCheck validates the deployment inputs without starting a
// process: the binary must be an absolute, executable regular file; the
// cgroup root must be an existing directory that accepts a probe leaf
// with every control file the backend writes. Spawn-time conditions —
// clone3 availability, the scheduling policy of the thread that creates
// the child, the installed binary's engine and protocol versions — are
// checked at Run.
func platformCheck(cfg SubprocessConfig) error {
	if !filepath.IsAbs(cfg.BinaryPath) {
		return fmt.Errorf("codemode subprocess: BinaryPath must be absolute: %q", cfg.BinaryPath)
	}
	info, err := os.Stat(cfg.BinaryPath)
	if err != nil {
		return fmt.Errorf("codemode subprocess: BinaryPath: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("codemode subprocess: BinaryPath must be an executable regular file: %q", cfg.BinaryPath)
	}
	if !filepath.IsAbs(cfg.CgroupRoot) {
		return fmt.Errorf("codemode subprocess: CgroupRoot must be absolute: %q", cfg.CgroupRoot)
	}
	root, err := os.Stat(cfg.CgroupRoot)
	if err != nil {
		return fmt.Errorf("codemode subprocess: CgroupRoot: %w", err)
	}
	if !root.IsDir() {
		return fmt.Errorf("codemode subprocess: CgroupRoot must be a directory: %q", cfg.CgroupRoot)
	}
	probe, err := os.MkdirTemp(cfg.CgroupRoot, "codemode-probe-")
	if err != nil {
		return fmt.Errorf("codemode subprocess: create probe cgroup under %s: %w", cfg.CgroupRoot, err)
	}
	defer os.Remove(probe)
	if err := writeControls(probe, DefaultGuestMemory); err != nil {
		return fmt.Errorf("codemode subprocess: probe cgroup %s: %w", probe, err)
	}
	return nil
}

func writeControls(leaf string, mem uint64) error {
	files := map[string]string{
		"memory.max":       fmt.Sprintf("%d", mem),
		"memory.swap.max":  "0",
		"memory.oom.group": "1",
		"cpu.max":          "100000 100000",
		"pids.max":         "128",
	}
	for name, value := range files {
		if err := os.WriteFile(filepath.Join(leaf, name), []byte(value), 0o644); err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}
	}
	return nil
}

// linuxGuest is one spawned child with its pipes and cgroup leaf.
type linuxGuest struct {
	leaf    string
	cgFD    *os.File
	cmd     *exec.Cmd
	stdinW  *os.File
	stdoutR *os.File
	stderrR *os.File
	exited  chan struct{}
	waitErr error
	close   sync.Once
}

// startGuest creates the leaf cgroup, configures it, opens the pipes and
// spawns the child directly into the cgroup through UseCgroupFD. A stop
// that is already known skips the spawn. Start and Wait share one locked
// OS thread so the Pdeathsig is bound to a thread that lives until the
// child is reaped, and that thread's scheduling policy is checked before
// Start. The kill supervisor waits on either the kill request or the
// child's exit, so a clean run leaks nothing.
func startGuest(cfg SubprocessConfig, mem uint64, killReq <-chan struct{}, extras spawnExtras) (guestProcess, error) {
	select {
	case <-killReq:
		return nil, errStoppedBeforeSpawn
	default:
	}
	leaf := filepath.Join(cfg.CgroupRoot, fmt.Sprintf("codemode-%d-%08x", os.Getpid(), rand.Uint32()))
	if err := os.Mkdir(leaf, 0o755); err != nil {
		return nil, fmt.Errorf("create cgroup leaf: %w", err)
	}
	if err := writeControls(leaf, mem); err != nil {
		_ = os.Remove(leaf)
		return nil, fmt.Errorf("configure cgroup leaf: %w", err)
	}
	cgFD, err := os.Open(leaf)
	if err != nil {
		_ = os.Remove(leaf)
		return nil, fmt.Errorf("open cgroup leaf: %w", err)
	}
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		cgFD.Close()
		_ = os.Remove(leaf)
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		stdinR.Close()
		stdinW.Close()
		cgFD.Close()
		_ = os.Remove(leaf)
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		stdinR.Close()
		stdinW.Close()
		stdoutR.Close()
		stdoutW.Close()
		cgFD.Close()
		_ = os.Remove(leaf)
		return nil, fmt.Errorf("stderr pipe: %w", err)
	}
	g := &linuxGuest{
		leaf:    leaf,
		cgFD:    cgFD,
		stdinW:  stdinW,
		stdoutR: stdoutR,
		stderrR: stderrR,
		exited:  make(chan struct{}),
	}
	closePipes := func() {
		stdinR.Close()
		stdinW.Close()
		stdoutR.Close()
		stdoutW.Close()
		stderrR.Close()
		stderrW.Close()
		cgFD.Close()
		_ = os.Remove(leaf)
	}
	cmd := &exec.Cmd{Path: cfg.BinaryPath}
	cmd.Dir = "/"
	cmd.Env = append([]string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/", "LANG=C.UTF-8", "GOTOOLCHAIN=local"}, extras.env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdinR, stdoutW, stderrW
	cmd.ExtraFiles = extras.files
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(cgFD.Fd()), Pdeathsig: syscall.SIGKILL}
	g.cmd = cmd
	started := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if policy, _, errno := syscall.Syscall(syscall.SYS_SCHED_GETSCHEDULER, 0, 0, 0); errno != 0 {
			g.waitErr = fmt.Errorf("sched_getscheduler: %w", errno)
			started <- g.waitErr
			close(g.exited)
			return
		} else if policy == schedFIFO || policy == schedRR {
			g.waitErr = errors.New("real-time scheduling policy is not supported")
			started <- g.waitErr
			close(g.exited)
			return
		}
		if err := cmd.Start(); err != nil {
			g.waitErr = err
			started <- err
			close(g.exited)
			return
		}
		started <- nil
		g.waitErr = cmd.Wait()
		close(g.exited)
	}()
	if err := <-started; err != nil {
		closePipes()
		return nil, fmt.Errorf("spawn guest: %w", err)
	}
	stdinR.Close()
	stdoutW.Close()
	stderrW.Close()
	go func() {
		select {
		case <-killReq:
			_ = g.Kill()
		case <-g.exited:
		}
	}()
	select {
	case <-killReq:
		_ = g.Kill()
	default:
	}
	return g, nil
}

func (g *linuxGuest) Stdin() io.WriteCloser   { return g.stdinW }
func (g *linuxGuest) Stdout() io.ReadCloser   { return g.stdoutR }
func (g *linuxGuest) Stderr() io.Reader       { return g.stderrR }
func (g *linuxGuest) Exited() <-chan struct{} { return g.exited }
func (g *linuxGuest) WaitErr() error          { return g.waitErr }
func (g *linuxGuest) PID() int                { return g.cmd.Process.Pid }
func (g *linuxGuest) Leaf() string            { return g.leaf }

// Kill writes cgroup.kill, which ends the whole tree. Every call
// retries the write: a failed write falls back to the direct child and
// reports the error, so a later call (tree cleanup, a later stop) can
// still reach the descendants once the kernel accepts it again.
func (g *linuxGuest) Kill() error {
	if err := os.WriteFile(filepath.Join(g.leaf, "cgroup.kill"), []byte("1"), 0o644); err != nil {
		if g.cmd.Process != nil {
			_ = g.cmd.Process.Kill()
		}
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return nil
}

func (g *linuxGuest) WaitTreeClean(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		ev, err := os.ReadFile(filepath.Join(g.leaf, "cgroup.events"))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if strings.Contains(string(ev), "populated 0") {
			return nil
		}
		if err := g.Kill(); err != nil {
			return fmt.Errorf("cgroup.kill: %w", err)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("cgroup %s still populated after %v", g.leaf, timeout)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Close releases every host-side descriptor once and removes the leaf;
// the removal is refused while any process remains, so the caller
// retries Close until it returns nil.
func (g *linuxGuest) Close() error {
	g.close.Do(func() {
		g.stdinW.Close()
		g.stdoutR.Close()
		g.stderrR.Close()
		g.cgFD.Close()
	})
	return os.Remove(g.leaf)
}

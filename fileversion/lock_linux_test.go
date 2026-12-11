//go:build linux

package fileversion

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
)

var testLimits = Limits{Quota: 1024, MaxBlob: 512}

func createLockTestStore(t *testing.T, opts ...Option) *Store {
	t.Helper()
	s, err := Create(t.Context(), filepath.Join(t.TempDir(), "repo"), opts...)
	requireOK(t, err)
	t.Cleanup(func() { requireOK(t, s.Close()) })
	return s
}

func openLockTestStore(t *testing.T, root string) *Store {
	t.Helper()
	s, err := Open(t.Context(), root)
	requireOK(t, err)
	t.Cleanup(func() { requireOK(t, s.Close()) })
	return s
}

func requireOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func requireError(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
}

func takeProject(t *testing.T, s *Store) func() {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	release, err := s.lockExclusive(ctx)
	requireOK(t, err)
	return release
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	select {
	case got := <-ch:
		return got
	case <-ctx.Done():
		t.Fatalf("waiting for test event: %v", ctx.Err())
		var zero T
		return zero
	}
}

func TestLock_SecondHandleWaits(t *testing.T) {
	a := createLockTestStore(t)
	b := openLockTestStore(t, a.root)
	held := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		<-held
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		finished <- b.SetLimits(ctx, testLimits)
	}()
	func() {
		release := takeProject(t, a)
		defer release()
		close(held)
		requireError(t, receive(t, finished), context.DeadlineExceeded)
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	requireOK(t, b.SetLimits(ctx, testLimits))
}

func TestLock_ReleasedWhenHolderProcessDies(t *testing.T) {
	const childRoot = "FILEVERSION_TEST_LOCK_CHILD_ROOT"
	if root := os.Getenv(childRoot); root != "" {
		s := openLockTestStore(t, root)
		defer takeProject(t, s)()
		fmt.Println("READY")
		_, err := io.Copy(io.Discard, os.Stdin)
		requireOK(t, err)
		t.Fatal("child input closed before SIGKILL")
	}

	s := createLockTestStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLock_ReleasedWhenHolderProcessDies$")
	cmd.Env = append(os.Environ(), childRoot+"="+s.root)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	requireOK(t, err)
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	requireOK(t, err)
	requireOK(t, cmd.Start())
	waited := false
	defer func() {
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()

	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || line != "READY\n" {
		t.Fatalf("child readiness: got %q, %v", line, err)
	}
	t.Logf("child pid %d: %s", cmd.Process.Pid, line[:len(line)-1])
	if release, err := s.lockExclusiveNB(); !errors.Is(err, ErrBusy) {
		if release != nil {
			release()
		}
		t.Fatalf("child must hold the project lock: got %v, want ErrBusy", err)
	}
	requireOK(t, cmd.Process.Kill())
	err = cmd.Wait()
	waited = true
	var exited *exec.ExitError
	if !errors.As(err, &exited) || exited.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("wait: got %v, want SIGKILL", err)
	}
	t.Logf("child wait: %v", err)
	after := openLockTestStore(t, s.root)
	requireOK(t, after.SetLimits(ctx, testLimits))
	t.Log("parent reopened and SetLimits acquired the project lock")
}

type waitObservedContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *waitObservedContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestLock_CtxCancelWhileWaiting(t *testing.T) {
	s := createLockTestStore(t)
	defer takeProject(t, s)()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	observed := &waitObservedContext{Context: ctx, waiting: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- s.SetLimits(observed, testLimits) }()
	receive(t, observed.waiting)
	cancel()
	requireError(t, receive(t, done), context.Canceled)
}

func TestLock_TwoGoroutinesOneHandle(t *testing.T) {
	s := createLockTestStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	inside, leave := make(chan struct{}), make(chan struct{})
	first, second := make(chan error, 1), make(chan error, 1)
	go func() {
		first <- s.withProject(ctx, func() error {
			close(inside)
			select {
			case <-leave:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	receive(t, inside)
	observed := &waitObservedContext{Context: ctx, waiting: make(chan struct{})}
	go func() { second <- s.SetLimits(observed, testLimits) }()
	receive(t, observed.waiting)
	close(leave)
	requireOK(t, receive(t, first))
	requireOK(t, receive(t, second))
}

func TestLock_MissingOrReplacedLockFile(t *testing.T) {
	for _, name := range []string{lockName, readersName} {
		for _, state := range []string{"missing", "replaced", "symlink"} {
			t.Run(name+"/"+state, func(t *testing.T) {
				a := createLockTestStore(t)
				b := openLockTestStore(t, a.root)
				path := filepath.Join(a.root, name)
				old := path + ".old"
				requireOK(t, os.Rename(path, old))
				switch state {
				case "replaced":
					requireOK(t, os.WriteFile(path, nil, 0o600))
				case "symlink":
					requireOK(t, os.Symlink(old, path))
				}
				if name == lockName {
					ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
					defer cancel()
					requireError(t, b.SetLimits(ctx, testLimits), ErrCorruptLog)
				} else {
					release, err := b.gateShared()
					if release != nil {
						release()
					}
					requireError(t, err, ErrCorruptLog)
				}
				if state == "missing" {
					_, err := os.Lstat(path)
					requireError(t, err, os.ErrNotExist)
				}
			})
		}
	}
}

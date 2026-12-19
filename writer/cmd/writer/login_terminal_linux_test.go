package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/muesli/cancelreader"
	"golang.org/x/sys/unix"
)

func TestLoginPipeCancellation(t *testing.T) {
	t.Parallel()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	prompt := loginPrompt{out: io.Discard}
	closeInput, err := prompt.useInput(ctx, r, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := closeInput(); err != nil {
			t.Error(err)
		}
	}()
	read := make(chan error, 1)
	go func() {
		_, err := prompt.line()
		read <- err
	}()
	cancel()
	bound, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	select {
	case err := <-read:
		if !errors.Is(err, cancelreader.ErrCanceled) {
			t.Fatalf("pipe read = %v, want canceled", err)
		}
	case <-bound.Done():
		w.Close()
		<-read
		t.Fatal("cancellation did not unblock pipe input")
	}
}

func testKeyLoginInterruptRestoresTerminal(t *testing.T, binary string) {
	f := fixtureCLI(t, binary, fileConfig{})
	master, slave := openTestPTY(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := f.command(ctx, "login", "--mode", "key", "--provider", "openai")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	startTestPTYCommand(t, cmd)
	waitPTYText(t, ctx, master, "API key（输入不回显）: ")
	checkPTYEcho(t, slave, false)
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	var exit *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 1 || ctx.Err() != nil {
		t.Fatalf("interrupted login = %v; context = %v", err, ctx.Err())
	}
	checkPTYEcho(t, slave, true)
	if _, err := os.Stat(filepath.Join(f.dir, credentialPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("credential file after cancellation: %v", err)
	}
}

func testTUIRuntimeLoginHint(t *testing.T, binary string) {
	f := codexFixture(t, binary, "")
	f.newArticle("Runtime auth fixture")
	master, slave := openTestPTY(t)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	cmd := f.command(ctx)
	cmd.Args = append(cmd.Args, "--config", f.config)
	cmd.Env = append(cmd.Environ(), "HOME="+f.dir, "TERM=xterm-256color")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	startTestPTYCommand(t, cmd)
	waitPTYText(t, ctx, master, "想写什么？直接说。")
	sendPTY(t, master, "\x1b")
	waitPTYText(t, ctx, master, "Runtime auth fixture · 资料研究")
	sendPTY(t, master, "\r")
	waitPTYText(t, ctx, master, "F5 继续")
	sendPTY(t, master, "\x1b[15~")
	transcript := waitPTYText(t, ctx, master, "请退出后运行 writer login")
	if bytes.Contains(transcript, []byte("agent runstream started")) {
		t.Errorf("kernel logs corrupted the TUI screen: %q", transcript)
	}
	sendPTY(t, master, "\x03")
	if err := cmd.Wait(); err != nil {
		t.Fatalf("quit TUI: %v", err)
	}
}

func testTUIReleasesActiveCodexLock(t *testing.T, binary string) {
	for _, tc := range []struct {
		name string
		key  string
		code int
	}{
		{name: "SIGINT", code: 1},
		{name: "Ctrl+C", key: "\x03"},
		{name: "Escape", key: "\x1b"},
		{name: "terminal_hangup", code: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const token = "tui-lock-fixture-token"
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			t.Cleanup(cancel)
			started, stopped := make(chan struct{}), make(chan struct{})
			var streamOnce sync.Once
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+token {
					t.Error("provider did not receive the fixture credential")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					t.Error(err)
					return
				}
				streamOnce.Do(func() {
					w.Header().Set("Content-Type", "text/event-stream")
					w.(http.Flusher).Flush()
					close(started)
					select {
					case <-r.Context().Done():
						close(stopped)
					case <-ctx.Done():
					}
				})
			}))
			defer server.Close()
			defer cancel() // Also release the fixture handler if an assertion fails before child exit.

			home := t.TempDir()
			path := seedCLIHome(t, home, token)
			f := codexFixture(t, binary, server.URL, path)
			master, slave := openTestPTY(t)
			cmd := f.command(ctx)
			cmd.Args = append(cmd.Args, "--config", f.config)
			cmd.Env = append(cmd.Environ(), "HOME="+f.dir, "TERM=xterm-256color")
			cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
			startTestPTYCommand(t, cmd)
			if err := slave.Close(); err != nil {
				t.Fatal(err)
			}
			waitPTYText(t, ctx, master, "想写什么？直接说。")
			sendPTY(t, master, "Credential lock fixture\r")
			waitFor(t, ctx, started, "active model stream")
			if _, err := os.Stat(path + ".lock"); err != nil {
				t.Fatalf("expected lock during model stream: %v", err)
			}
			pid := cmd.Process.Pid
			t.Logf("PID %d reached the fake model stream and holds the lock", pid)

			switch tc.name {
			case "SIGINT":
				if err := cmd.Process.Signal(os.Interrupt); err != nil {
					t.Fatal(err)
				}
			case "terminal_hangup":
				if err := master.Close(); err != nil {
					t.Fatal(err)
				}
			default:
				sendPTY(t, master, tc.key)
			}
			// While the process winds down it keeps drawing to the terminal.
			// Nobody reads the master during Wait, and a tty whose buffer fills
			// blocks the writer: on a slow machine the TUI stalls in a write
			// instead of exiting. A reader drains the master until it closes.
			var tail bytes.Buffer
			drained := make(chan struct{})
			if tc.key != "" {
				go func() {
					defer close(drained)
					_, _ = io.Copy(&tail, master)
				}()
			}
			err := cmd.Wait()
			if tc.key != "" {
				_ = master.Close()
				<-drained
			}
			if ctx.Err() != nil || cmd.ProcessState.ExitCode() != tc.code || (tc.code == 0 && err != nil) {
				t.Fatalf("PID %d exit = %v, deadline = %v; want exit code %d; terminal after the key: %q", pid, err, ctx.Err(), tc.code, tail.String())
			}
			if _, err := os.Stat(path + ".lock"); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("lock after PID %d exit = %v; want not exist", pid, err)
			}
			waitFor(t, ctx, stopped, "model stream cancellation")
			t.Logf("PID %d exited with code %d; model stream canceled; lock removed", pid, tc.code)
		})
	}
}

func openTestPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { master.Close() })
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	number, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err = os.OpenFile("/dev/pts/"+strconv.Itoa(number), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { slave.Close() })
	if err := unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: 26, Col: 180}); err != nil {
		t.Fatal(err)
	}
	return master, slave
}

func startTestPTYCommand(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
}

func checkPTYEcho(t *testing.T, slave *os.File, want bool) {
	t.Helper()
	state, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	if got := state.Lflag&unix.ECHO != 0; got != want {
		t.Fatalf("terminal echo = %v, want %v", got, want)
	}
}

func sendPTY(t *testing.T, master *os.File, text string) {
	t.Helper()
	if _, err := master.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

func waitPTYText(t *testing.T, ctx context.Context, master *os.File, want string) []byte {
	t.Helper()
	deadline, _ := ctx.Deadline()
	poll := []unix.PollFd{{Fd: int32(master.Fd()), Events: unix.POLLIN}}
	var transcript bytes.Buffer
	var chunk [4096]byte
	for !bytes.Contains(transcript.Bytes(), []byte(want)) {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("terminal did not render %q; output %q", want, transcript.String())
		}
		n, err := unix.Poll(poll, int(remaining.Milliseconds())+1)
		if errors.Is(err, unix.EINTR) || n == 0 && err == nil {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		n, err = master.Read(chunk[:])
		if err != nil {
			t.Fatal(err)
		}
		transcript.Write(chunk[:n])
	}
	return transcript.Bytes()
}

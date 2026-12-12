//go:build linux && amd64

package fileversion

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// writeRequest writes the one-shot authorization and the request the
// wrapper reads.
func (l *stageLauncher) writeRequest(controlWrite, requestWrite *os.File) error {
	record, err := RoleControlRecord(RoleWrapper)
	if err != nil {
		return err
	}
	if _, err := controlWrite.Write(record); err != nil {
		return fmt.Errorf("control record: %w", err)
	}
	controlWrite.Close()
	payload, err := json.Marshal(stageRequest{
		Workspace:     l.request.Workspace,
		SlotTree:      l.request.SlotTree,
		Mountpoint:    l.mountpoint,
		Command:       l.request.Command,
		Runtime:       l.request.Runtime,
		ReadOnly:      l.request.ReadOnly,
		ProfileDigest: SeccompProfileDigest(),
	})
	if err != nil {
		return fmt.Errorf("stage request: %w", err)
	}
	if _, err := requestWrite.Write(record); err != nil {
		return fmt.Errorf("stage request: %w", err)
	}
	if _, err := requestWrite.Write(payload); err != nil {
		return fmt.Errorf("stage request: %w", err)
	}
	return requestWrite.Close()
}

// drain reads one output stream into the capped collector.
func (l *stageLauncher) drain(reader *os.File, stdout bool) {
	defer l.drains.Done()
	defer reader.Close()
	buffer := make([]byte, 32*1024)
	for {
		count, err := reader.Read(buffer)
		if count > 0 && l.output.add(stdout, buffer[:count]) {
			l.kill()
			return
		}
		if err != nil {
			return
		}
	}
}

// kill stops the run when the output cap is broken.
func (l *stageLauncher) kill() {
	l.killOnce.Do(func() {
		if l.command != nil && l.command.Process != nil {
			l.command.Process.Kill()
		}
	})
}

// finish waits for the wrapper, checks what it built and lets the
// command start.
func (l *stageLauncher) finish(ctx context.Context) (Outcome, error) {
	if err := l.awaitReady(ctx); err != nil {
		return Outcome{}, l.failure(err)
	}
	if err := l.verifyMounts(); err != nil {
		return Outcome{}, l.failure(err)
	}
	if err := l.releaseGo(); err != nil {
		return Outcome{}, l.failure(err)
	}
	return l.awaitExit()
}

// awaitReady waits for the wrapper's report that its root is built.
func (l *stageLauncher) awaitReady(ctx context.Context) error {
	ready := make(chan error, 1)
	go func() {
		buffer := make([]byte, 1)
		_, err := io.ReadFull(l.ready, buffer)
		ready <- err
	}()
	select {
	case err := <-ready:
		l.ready.Close()
		if err != nil {
			return fmt.Errorf("the wrapper did not report a ready root: %w", err)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(stageStartWait):
		return fmt.Errorf("%w: the wrapper did not report a ready root in time", ErrConfinementUnavailable)
	}
}

// verifyMounts checks the mount table of the wrapper from the trusted
// side.
func (l *stageLauncher) verifyMounts() error {
	return verifyStageMounts(l.command.Process.Pid, stageRequest{
		Workspace: l.request.Workspace,
		SlotTree:  l.request.SlotTree,
		ReadOnly:  l.request.ReadOnly,
	})
}

// awaitExit waits for the command to end and reports what it produced.
func (l *stageLauncher) awaitExit() (Outcome, error) {
	if err := l.command.Wait(); err != nil {
		l.drains.Wait()
		if l.output.overflow {
			return Outcome{ExitCode: -1}, fmt.Errorf("%w: more than %d bytes", ErrStageOutputOverflow, stageOutputCap)
		}
		return l.outcome(), nil
	}
	l.drains.Wait()
	return l.outcome(), nil
}

// outcome returns what the run produced.
func (l *stageLauncher) outcome() Outcome {
	outcome := Outcome{Stdout: l.output.stdout.Bytes(), Stderr: l.output.stderr.Bytes()}
	if l.command.ProcessState != nil {
		outcome.ExitCode = l.command.ProcessState.ExitCode()
	} else {
		outcome.ExitCode = -1
	}
	return outcome
}

// failure stops the run and reports what the wrapper said on its way
// out.
func (l *stageLauncher) failure(err error) error {
	l.kill()
	l.command.Wait()
	l.drains.Wait()
	message := strings.TrimSpace(l.output.stderr.String())
	if message == "" {
		return err
	}
	return fmt.Errorf("%w: %s", err, message)
}

// releaseGo lets the wrapper start the command.
func (l *stageLauncher) releaseGo() error {
	if _, err := l.gate.Write([]byte{1}); err != nil {
		return fmt.Errorf("release the wrapper: %w", err)
	}
	return l.gate.Close()
}

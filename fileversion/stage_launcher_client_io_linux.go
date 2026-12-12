//go:build linux && amd64

package fileversion

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// readLine reads one line of the control endpoint.
func (l *Launcher) readLine(ctx context.Context) (string, error) {
	type result struct {
		line string
		err  error
	}
	results := make(chan result, 1)
	go func() {
		line, err := l.reader.ReadString('\n')
		results <- result{line: strings.TrimSpace(line), err: err}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(launcherDialTimeout):
		return "", fmt.Errorf("%w: the launcher did not answer in time", ErrConfinementUnavailable)
	case answer := <-results:
		if answer.err != nil {
			return "", fmt.Errorf("the launcher closed the control endpoint: %w", answer.err)
		}
		return answer.line, nil
	}
}

// writeLine writes one command to the control endpoint.
func (l *Launcher) writeLine(ctx context.Context, line string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := l.connection.Write([]byte(line + "\n")); err != nil {
		return fmt.Errorf("the command cannot be sent to the launcher: %w", err)
	}
	return nil
}

// Package tui presents the writer's terminal conversation.
package tui

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/term"

	"github.com/dailz1/go-agent/writer/internal/engine"
)

func IsTerminal(in *os.File, out io.Writer) bool {
	file, ok := out.(*os.File)
	return ok && in != nil && term.IsTerminal(in.Fd()) && term.IsTerminal(file.Fd())
}

func Run(
	ctx context.Context,
	e engine.Engine,
	in io.Reader,
	out io.Writer,
	creation ...engine.NewOption,
) error {
	workerCtx, stopWorkers := context.WithCancel(ctx)
	w := &workers{
		ctx: workerCtx, cancel: stopWorkers, engine: e, main: make(chan request, 1), steering: make(chan request, 1),
		creation: creation,
	}
	p := tea.NewProgram(
		newModel(w),
		tea.WithContext(ctx),
		tea.WithInput(in),
		tea.WithOutput(out),
		tea.WithoutSignalHandler(),
	)
	var pool sync.WaitGroup
	defer func() {
		stopWorkers()
		pool.Wait()
	}()
	pool.Go(func() { w.serve(w.main, p.Send) })
	pool.Go(func() { w.serve(w.steering, p.Send) })
	_, err := p.Run()
	if err != nil {
		return fmt.Errorf("run terminal: %w", err)
	}
	return nil
}

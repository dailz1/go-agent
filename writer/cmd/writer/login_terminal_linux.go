package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/muesli/cancelreader"
	"golang.org/x/sys/unix"
)

func (p *loginPrompt) useInput(ctx context.Context, in *os.File, tty bool) (func() error, error) {
	if !tty {
		info, err := in.Stat()
		if err != nil {
			return nil, err
		}
		// epoll doesn't support regular files or /dev/null, which don't wait for a pipe writer.
		if info.Mode()&os.ModeNamedPipe == 0 {
			return func() error { return nil }, nil
		}
	}
	reader, err := cancelreader.NewReader(in)
	if err != nil {
		return nil, err
	}
	p.input = bufio.NewScanner(reader)
	p.cancelable = true
	p.secret = func(label string) (_ string, err error) {
		fd := int(in.Fd())
		saved, err := unix.IoctlGetTermios(fd, unix.TCGETS)
		if err != nil {
			return "", err
		}
		masked := *saved
		masked.Lflag &^= unix.ECHO | unix.ECHONL
		if err := unix.IoctlSetTermios(fd, unix.TCSETS, &masked); err != nil {
			return "", err
		}
		defer func() { err = errors.Join(err, unix.IoctlSetTermios(fd, unix.TCSETS, saved)) }()
		if _, err := fmt.Fprint(p.out, label); err != nil {
			return "", err
		}
		return p.line()
	}
	canceled := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		reader.Cancel()
		close(canceled)
	})
	return func() error {
		if !stop() {
			<-canceled
		}
		return reader.Close()
	}, nil
}

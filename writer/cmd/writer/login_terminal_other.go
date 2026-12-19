//go:build !linux

package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/charmbracelet/x/term"
)

func (p *loginPrompt) useInput(_ context.Context, in *os.File, _ bool) (func() error, error) {
	p.secret = func(label string) (string, error) {
		if _, err := fmt.Fprint(p.out, label); err != nil {
			return "", err
		}
		raw, err := term.ReadPassword(in.Fd())
		defer clear(raw)
		return strings.TrimSpace(string(raw)), err
	}
	return func() error { return nil }, nil
}

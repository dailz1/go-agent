package codemode_test

import (
	"os"
	"testing"

	"github.com/dailz1/go-agent/codemode/internal/child"
)

func TestIssue38GuestHelper(t *testing.T) {
	if os.Getenv("CODEMODE_ISSUE38_GUEST") == "1" {
		os.Exit(child.Serve(os.Stdin, os.Stdout, nil))
	}
}

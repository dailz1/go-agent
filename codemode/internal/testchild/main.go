// Command testchild is the test-only guest used by the subprocess
// executor's integration tests. It runs the same Serve as the
// production child but installs barriers: at the point selected by
// CODEMODE_TESTCHILD_MODE it reports an event on fd 3 and blocks until
// the test releases it through fd 4. Production children never expose
// these hooks.
//
// Modes:
//
//	hold-before-send:<kind>  block before sending a request of <kind>
//	bad-frame-after-hold:<kind>  block, then inject an invalid frame length
//	hold-before-ack:<kind>   block after sending the request, before waiting for <kind>
//	hold-after-ack:<kind>    block after <kind> arrived, before acting on it
//	report-before-ack:<kind> report reaching the wait point for <kind> on fd 3 without blocking
//	spawn-holder             start a descendant that inherits stdout and outlives this process
//	stderr-trace            write a marker to the real stderr, then serve normally
package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/dailz1/go-agent/codemode/internal/child"
	"github.com/dailz1/go-agent/codemode/internal/wire"
)

func main() {
	os.Exit(run())
}

func run() int {
	events := os.NewFile(3, "testchild-events")
	release := os.NewFile(4, "testchild-release")
	if events == nil || release == nil {
		return child.ExitProtocol
	}
	out := bufio.NewWriter(events)
	in := bufio.NewReader(release)
	hold := func(event string) {
		fmt.Fprintln(out, event)
		out.Flush()
		if _, err := in.ReadString('\n'); err != nil {
			os.Exit(child.ExitFault)
		}
	}
	mode := os.Getenv("CODEMODE_TESTCHILD_MODE")
	if kind, ok := strings.CutPrefix(mode, "bad-frame-after-hold:"); ok {
		return child.Serve(os.Stdin, os.Stdout, &child.Hooks{BeforeSend: func(k wire.Kind) {
			if string(k) == kind {
				hold("send:" + kind)
				_, _ = os.Stdout.Write([]byte{255, 255, 255, 255})
			}
		}})
	}
	if mode == "spawn-holder" {
		holder := exec.Command("sleep", "30")
		holder.Stdout = os.Stdout
		if err := holder.Start(); err != nil {
			return child.ExitFault
		}
		_ = holder.Process.Release()
		return child.Serve(os.Stdin, os.Stdout, nil)
	}
	if mode == "stderr-trace" {
		_, _ = os.Stderr.WriteString("guest-side-trace\n")
		// Report on the test FD when the test opened one, so it can act
		// only after the stderr line exists.
		if out != nil {
			fmt.Fprintln(out, "traced")
			out.Flush()
		}
		return child.Serve(os.Stdin, os.Stdout, nil)
	}
	holdBeforeSend, holdBefore, holdAfter, reportBefore := wire.Kind(""), wire.Kind(""), wire.Kind(""), wire.Kind("")
	if v, ok := strings.CutPrefix(mode, "hold-before-send:"); ok {
		holdBeforeSend = wire.Kind(v)
	} else if v, ok := strings.CutPrefix(mode, "report-before-ack:"); ok {
		reportBefore = wire.Kind(v)
	} else if v, ok := strings.CutPrefix(mode, "hold-after-ack:"); ok {
		holdAfter = wire.Kind(v)
	} else if v, ok := strings.CutPrefix(mode, "hold-before-ack:"); ok {
		holdBefore = wire.Kind(v)
	} else if mode != "" {
		return child.ExitProtocol
	}
	hooks := &child.Hooks{}
	if holdBeforeSend != "" {
		kind := holdBeforeSend
		hooks.BeforeSend = func(k wire.Kind) {
			if k == kind {
				hold("send:" + string(k))
			}
		}
	}
	if reportBefore != "" {
		kind := reportBefore
		hooks.BeforeRecv = func(k wire.Kind) {
			if k == kind {
				fmt.Fprintln(out, "wait:"+string(k))
				out.Flush()
			}
		}
	}
	if holdBefore != "" {
		kind := holdBefore
		hooks.BeforeRecv = func(k wire.Kind) {
			if k == kind {
				hold("wait:" + string(k))
			}
		}
	}
	if holdAfter != "" {
		kind := holdAfter
		hooks.AfterRecv = func(f wire.Frame) {
			if f.Kind == kind {
				hold("after:" + string(f.Kind))
			}
		}
	}
	return child.Serve(os.Stdin, os.Stdout, hooks)
}

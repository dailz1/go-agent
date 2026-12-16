package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/fileversion/host"
	"github.com/dailz1/go-agent/tool"
)

// TestShellRefusalNamesEveryReason checks the rendering of a probe that
// offers no stage: the mode and every reason, one per line, with the
// stable code the caller classifies by.
func TestShellRefusalNamesEveryReason(t *testing.T) {
	text := shellRefusal(fileversion.Capability{Mode: fileversion.ModeNeither, Reasons: []fileversion.Reason{
		{Code: fileversion.ReasonWritableNotEstablished, Step: 2, Detail: "the writable profile was not measured"},
		{Code: fileversion.ReasonNoBoundedSlot, Step: 3, Detail: "no slot"},
	}})
	for _, want := range []string{"probe answered Neither", "\n  - WritableNotEstablished (step 2): the writable profile was not measured\n  - NoBoundedSlot (step 3): no slot"} {
		if !strings.Contains(text, want) {
			t.Fatalf("the refusal lacks %q: %s", want, text)
		}
	}
}

// TestShellToolRefusesWithoutAnOperation checks that the shell writes
// nothing and refuses before it probes when it runs without an
// operation, and that a command is required.
func TestShellToolRefusesWithoutAnOperation(t *testing.T) {
	lane := newShellLane(shellSettings{}, func(_ context.Context) (host.SessionStatus, error) {
		return host.SessionStatus{}, errors.New("no session")
	})
	for _, args := range []string{`{"command":""}`, `{"command":"ls"}`, `not json`} {
		result, err := lane.Tool.Execute(t.Context(), json.RawMessage(args))
		if err != nil || !result.IsError() {
			t.Fatalf("the shell answered %v, %+v for %s; want a refusal", err, result, args)
		}
	}
	var registered tool.Tool = lane.Tool
	if !registered.Info().RequiresApproval || registered.Info().Name != "shell" {
		t.Fatalf("the shell does not ask for an approval: %+v", registered.Info())
	}
	if err := lane.Policy.Validate(); err != nil {
		t.Fatalf("the policy of the shell is refused: %v", err)
	}
	if lane.Policy.Access != host.UnknownWrites || lane.Policy.Targets != nil || lane.Policy.Stager == nil || lane.Policy.Stopper == nil {
		t.Fatalf("the policy of the shell is not the unknown-write policy with a stager and a stopper: %+v", lane.Policy)
	}
}

// TestShellStagerProbeNeedsAScope checks that the staging capability of
// the shell reports a scope that admits nothing as a confinement that is
// unavailable, instead of answering a mode.
func TestShellStagerProbeNeedsAScope(t *testing.T) {
	stager := &shellStager{}
	capability := stager.Probe(t.Context(), fileversion.Requirements{Tool: "shell", Writable: true})
	if capability.Mode != fileversion.ModeNeither || len(capability.Reasons) != 1 || capability.Reasons[0].Code != fileversion.ReasonUnsupportedPlatform {
		t.Fatalf("a scope that admits nothing answered %+v", capability)
	}
	if _, err := stager.Create(t.Context(), fileversion.Preimage{}, fileversion.ModeWritable); !errors.Is(err, host.ErrConfinementUnavailable) {
		t.Fatalf("the staging capability created a stage without the pre-image of the run: %v", err)
	}
	proof, err := shellStopper{}.VerifyStop(t.Context(), "op-shell")
	if err != nil || proof.Disposition != fileversion.DispositionNeverStarted || proof.Stop.OperationID != "op-shell" || proof.SealID == "" {
		t.Fatalf("the shell stopper answered %+v, %v", proof, err)
	}
}

// TestShellStagerCreateRefusesWithoutThePreimage checks that the staging
// capability never stages on its own.
func TestShellStagerCreateRefusesWithoutThePreimage(t *testing.T) {
	root := t.TempDir()
	stager := &shellStager{settings: shellSettings{Executable: filepath.Join(root, "host")}}
	if err := os.WriteFile(stager.settings.Executable, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	scope := shellScope{
		Operation: "op-shell", Copy: fileversion.CopyState{CopyID: "copy", RegistrationID: "reg", Generation: 1}, Root: root,
	}
	stager.bind(scope)
	if stager.scopeNow() != scope {
		t.Fatalf("the scope of the call was not bound: %+v", stager.scopeNow())
	}
	if _, err := stager.Create(t.Context(), fileversion.Preimage{}, fileversion.ModeWritable); err == nil {
		t.Fatal("the staging capability created a stage without the pre-image of the run")
	}
}

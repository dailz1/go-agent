package host

// The tests of the frozen source registry.
//
// The mirror binds the policy of a tool to the handle it travels with,
// and it never resolves a policy from a name: a tool that replaced
// another under the same name carries no policy of its own.

import (
	"errors"
	"testing"

	"github.com/dailz1/go-agent/tool"
)

// TestMirrorFreezesHandleAndPolicy checks that the mirror keeps the
// handle, the policy and the description of every tool it freezes.
//
// The mirror binds the policy to the handle, so a tool that replaces
// another under the same name carries no policy: the policy of the tool
// it replaced never reaches it. The frozen registrations keep the handle
// and the policy they were frozen with, so a change of the source after
// the freeze never reaches the run.
func TestMirrorFreezesHandleAndPolicy(t *testing.T) {
	source := tool.NewRegistry()
	writer := &fakeTool{name: "writer", description: "writes a file"}
	reader := &fakeTool{name: "reader", description: "reads a file"}
	if err := source.Register(writer); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := source.Register(reader); err != nil {
		t.Fatalf("Register: %v", err)
	}
	policies := NewHandlePolicies([]Source{
		{Tool: writer, Policy: knownTargetsPolicy("a.txt")},
		{Tool: reader, Policy: readOnlyPolicy()},
	})
	registrations, err := Mirror(source, policies)
	if err != nil {
		t.Fatalf("Mirror: %v", err)
	}
	if len(registrations) != 2 {
		t.Fatalf("the mirror froze %d registrations, want 2", len(registrations))
	}
	frozen := map[string]Registration{}
	for _, registration := range registrations {
		if registration.ID == "" {
			t.Fatal("the registration has no identity")
		}
		frozen[registration.Tool.Info().Name] = registration
	}
	writerRegistration, ok := frozen["writer"]
	if !ok {
		t.Fatal("the writer is not frozen")
	}
	if writerRegistration.Tool != tool.Tool(writer) {
		t.Fatal("the registration does not hold the live handle")
	}
	if writerRegistration.Policy.Access != KnownTargets {
		t.Fatalf("the writer runs under the access %s, want KnownTargets", writerRegistration.Policy.Access)
	}
	if writerRegistration.Description != "writes a file" {
		t.Fatalf("the writer describes %q, want %q", writerRegistration.Description, "writes a file")
	}
	readerRegistration, ok := frozen["reader"]
	if !ok {
		t.Fatal("the reader is not frozen")
	}
	if readerRegistration.Policy.Access != ReadOnly {
		t.Fatalf("the reader runs under the access %s, want ReadOnly", readerRegistration.Policy.Access)
	}
	// The frozen registrations feed the registrations of the run.
	registry, err := freezeRegistrations(registrations)
	if err != nil {
		t.Fatalf("freezeRegistrations: %v", err)
	}
	if len(registry.Registrations()) != 2 {
		t.Fatalf("the frozen set holds %d registrations, want 2", len(registry.Registrations()))
	}

	// The tool that replaced the writer under its name is a different
	// handle, and the policy of the replaced tool is not applied to it.
	replacement := &fakeTool{name: "writer", description: "writes another file"}
	if err := source.Replace(replacement); err != nil {
		t.Fatalf("Replace: %v", err)
	}
	if _, err := Mirror(source, policies); !errors.Is(err, ErrUnknownPolicy) {
		t.Fatalf("the mirror of the changed source returned %v, want ErrUnknownPolicy", err)
	}
	if writerRegistration.Tool != tool.Tool(writer) {
		t.Fatal("the frozen registration lost the handle it was frozen with")
	}
	if writerRegistration.Policy.Access != KnownTargets {
		t.Fatalf("the frozen registration runs under the access %s, want KnownTargets",
			writerRegistration.Policy.Access)
	}
}

// TestMirrorRefusesASourceThatChangedUnderTheFreeze checks that a
// source that changed while it was frozen is refused.
//
// A set of handles that never existed as a whole describes no run, so the
// mirror refuses the freeze instead of handing a mixed set to the run.
func TestMirrorRefusesASourceThatChangedUnderTheFreeze(t *testing.T) {
	source := tool.NewRegistry()
	writer := &fakeTool{name: "writer", description: "writes a file"}
	if err := source.Register(writer); err != nil {
		t.Fatalf("Register: %v", err)
	}
	policies := NewHandlePolicies([]Source{{Tool: writer, Policy: knownTargetsPolicy("a.txt")}})
	restore := mirrorStep
	mirrorStep = func(step string) {
		if step != "frozen" {
			return
		}
		if err := source.Replace(&fakeTool{name: "writer", description: "writes another file"}); err != nil {
			t.Errorf("Replace: %v", err)
		}
	}
	t.Cleanup(func() { mirrorStep = restore })
	if _, err := Mirror(source, policies); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("the mirror of the changed source returned %v, want ErrInvalidConfig", err)
	}
}

// TestMirrorRefusesAHandleWithoutAPolicy checks that a tool the host
// never discovered carries no policy.
//
// The host does not guess a policy from the name of a tool, and a
// registration without a policy is refused rather than run unconfined.
func TestMirrorRefusesAHandleWithoutAPolicy(t *testing.T) {
	source := tool.NewRegistry()
	writer := &fakeTool{name: "writer", description: "writes a file"}
	if err := source.Register(writer); err != nil {
		t.Fatalf("Register: %v", err)
	}
	policies := NewHandlePolicies([]Source{{Tool: &fakeTool{name: "writer"}, Policy: knownTargetsPolicy("a.txt")}})
	if _, err := Mirror(source, policies); !errors.Is(err, ErrUnknownPolicy) {
		t.Fatalf("the mirror returned %v, want ErrUnknownPolicy", err)
	}
}

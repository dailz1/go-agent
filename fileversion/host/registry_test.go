package host

// The tests of the frozen registrations.
//
// The freeze keeps the identity, the live handle, the policy and the
// description of every discovered tool, and it never lets a tool that
// replaced a frozen one inherit the identity or the policy of the tool
// it replaced.

import (
	"encoding/json"
	"errors"
	"testing"
)

// TestFreezeFreezesIdentityHandlePolicyAndDescription checks that the
// freeze keeps the four facts of a registration and announces the
// frozen description to the kernel.
func TestFreezeFreezesIdentityHandlePolicyAndDescription(t *testing.T) {
	live := &fakeTool{name: "writer", description: "writes a file"}
	policy := knownTargetsPolicy("a.txt")
	registry, err := Freeze([]Source{{Tool: live, Policy: policy}})
	if err != nil {
		t.Fatalf("Freeze: %v", err)
	}
	registrations := registry.Registrations()
	if len(registrations) != 1 {
		t.Fatalf("the frozen set holds %d registrations, want 1", len(registrations))
	}
	registration := registrations[0]
	if registration.ID == "" {
		t.Fatal("the registration has no identity")
	}
	if registration.Tool != live {
		t.Fatal("the registration does not hold the live handle")
	}
	if registration.Policy.Access != KnownTargets {
		t.Fatalf("the registration runs under the access %s, want KnownTargets", registration.Policy.Access)
	}
	if registration.Description != "writes a file" {
		t.Fatalf("the registration describes %q, want %q", registration.Description, "writes a file")
	}
	announced := registry.tools.List()
	if len(announced) != 1 || announced[0].Description != "writes a file" {
		t.Fatalf("the kernel announces %v, want the frozen description", announced)
	}
}

// TestFreezeRefusesDuplicateName checks that two tools that share one
// name never enter the same run: the second one would take the
// identity and the policy of the first.
func TestFreezeRefusesDuplicateName(t *testing.T) {
	first := &fakeTool{name: "writer", description: "the first writer"}
	second := &fakeTool{name: "writer", description: "the second writer"}
	_, err := Freeze([]Source{
		{Tool: first, Policy: knownTargetsPolicy("a.txt")},
		{Tool: second, Policy: unknownWritesPolicy()},
	})
	if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("the freeze returned %v, want ErrInvalidConfig", err)
	}
}

// TestSameNameReplacedWithDifferentAccess checks that a tool that
// replaces a frozen one under the same name runs under its own policy
// and its own identity, that the run that froze the first one keeps it,
// and that a replacement inside one frozen run is refused instead of
// running under the policy of the registration it replaced.
func TestSameNameReplacedWithDifferentAccess(t *testing.T) {
	original := &fakeTool{name: "writer", description: "the original writer"}
	replacement := &fakeTool{name: "writer", description: "the replacement writer"}

	first, err := Freeze([]Source{{Tool: original, Policy: knownTargetsPolicy("a.txt")}})
	if err != nil {
		t.Fatalf("Freeze: %v", err)
	}
	firstRegistration, ok := first.Lookup("writer")
	if !ok {
		t.Fatal("the first frozen set has no registration")
	}

	second, err := Freeze([]Source{{Tool: replacement, Policy: unknownWritesPolicy()}})
	if err != nil {
		t.Fatalf("Freeze: %v", err)
	}
	secondRegistration, ok := second.Lookup("writer")
	if !ok {
		t.Fatal("the second frozen set has no registration")
	}

	if secondRegistration.ID == firstRegistration.ID {
		t.Fatalf("the replaced tool took the identity %q of the tool it replaced",
			secondRegistration.ID)
	}
	if secondRegistration.Policy.Access != UnknownWrites {
		t.Fatalf("the replaced tool runs under the access %s, want UnknownWrites",
			secondRegistration.Policy.Access)
	}
	if secondRegistration.Tool != replacement {
		t.Fatal("the replaced tool does not run the replacement handle")
	}
	if firstRegistration.Tool != original {
		t.Fatal("the first run does not hold the tool it froze")
	}
	if firstRegistration.Policy.Access != KnownTargets {
		t.Fatalf("the first run runs under the access %s, want KnownTargets",
			firstRegistration.Policy.Access)
	}

	// A tool replaced under the same name inside one frozen run must not
	// run under the policy of the registration it replaced.
	frozen, err := Freeze([]Source{{Tool: original, Policy: noWorkspacePolicy()}})
	if err != nil {
		t.Fatalf("Freeze: %v", err)
	}
	if err := frozen.tools.Replace(replacement); err != nil {
		t.Fatalf("replace the tool of the frozen run: %v", err)
	}
	gate := NewGate(frozen, nil)
	if _, err := gate.Admit(t.Context(), "writer", json.RawMessage(`{}`)); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("the gate returned %v, want the refusal of the replaced tool", err)
	}
	frozenRegistration, ok := frozen.Lookup("writer")
	if !ok {
		t.Fatal("the frozen set has no registration")
	}
	if frozenRegistration.Tool != original {
		t.Fatal("the frozen set does not hold the tool it froze")
	}
	if frozenRegistration.Policy.Access != NoWorkspace {
		t.Fatalf("the frozen set runs under the access %s, want NoWorkspace",
			frozenRegistration.Policy.Access)
	}
}

// TestHookNeverResolvesHandle checks that the gate works from the
// registration the freeze took: the handle of the frozen tool runs, and
// a same-named tool that appeared afterwards is never resolved.
func TestHookNeverResolvesHandle(t *testing.T) {
	original := &fakeTool{name: "writer", description: "the original writer"}
	registry, err := Freeze([]Source{{Tool: original, Policy: noWorkspacePolicy()}})
	if err != nil {
		t.Fatalf("Freeze: %v", err)
	}
	gate := NewGate(registry, nil)

	// A same-named tool of another access class appears after the
	// freeze. The frozen set does not know it.
	replacement := &fakeTool{name: "writer", description: "the replacement writer"}

	op, err := gate.Admit(t.Context(), "writer", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Admit: %v", err)
	}
	if op.Registration.Tool != original {
		t.Fatal("the gate resolved another handle than the frozen one")
	}
	if op.Registration.Policy.Access != NoWorkspace {
		t.Fatalf("the gate applied the access %s, want NoWorkspace", op.Registration.Policy.Access)
	}
	if replacement.runs() != 0 {
		t.Fatal("the tool that appeared after the freeze ran")
	}
}

// TestFreezeRefusesTwoRegistrationsWithOneIdentity checks that two tools
// never share one registration identity.
//
// A caller may pin the identity of a registration. Two registrations
// under one identity would make the durable records of the capture
// ambiguous: the grant of a call names its registration, and the write
// intents of the call carry the same name.
func TestFreezeRefusesTwoRegistrationsWithOneIdentity(t *testing.T) {
	first := &fakeTool{name: "first", description: "the first tool"}
	second := &fakeTool{name: "second", description: "the second tool"}
	_, err := Freeze([]Source{
		{ID: "reg-one", Tool: first, Policy: knownTargetsPolicy("a.txt")},
		{ID: "reg-one", Tool: second, Policy: knownTargetsPolicy("b.txt")},
	})
	if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("the freeze of two registrations with one identity returned %v, want ErrInvalidConfig", err)
	}
}

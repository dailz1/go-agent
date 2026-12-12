package host

// The tests of the capture policy.
//
// A policy is refused when it names an impossible combination of access
// level and capabilities, and the host never guesses one: a tool that
// looks read only is not given a read-only policy.

import (
	"encoding/json"
	"errors"
	"testing"
)

// TestInvalidPolicyCombinations checks that every impossible
// combination is refused with the reason of the missing capability.
func TestInvalidPolicyCombinations(t *testing.T) {
	cases := []struct {
		name   string
		policy Policy
		want   error
	}{
		{
			name:   "a policy that declares nothing",
			policy: Policy{},
			want:   ErrUnknownPolicy,
		},
		{
			name: "known targets without an extractor",
			policy: Policy{
				Access: KnownTargets, MaxOutputBytes: 1, Writes: &fakeWriteGate{},
			},
			want: ErrInvalidPolicy,
		},
		{
			name: "known targets without the write service",
			policy: Policy{
				Access: KnownTargets, MaxOutputBytes: 1, Targets: extractor,
			},
			want: ErrInvalidPolicy,
		},
		{
			name: "known targets without a stopping capability",
			policy: Policy{
				Access: KnownTargets, MaxOutputBytes: 1, Targets: extractor, Writes: &fakeWriteGate{},
			},
			want: ErrStopUnconfirmed,
		},
		{
			name: "unknown writes without isolation",
			policy: Policy{
				Access: UnknownWrites, MaxOutputBytes: 1, Stopper: fakeStopper{}, Writes: &fakeWriteGate{},
			},
			want: ErrConfinementUnavailable,
		},
		{
			name: "unknown writes without a stopping capability",
			policy: Policy{
				Access: UnknownWrites, MaxOutputBytes: 1, Stager: fakeStager{}, Writes: &fakeWriteGate{},
			},
			want: ErrStopUnconfirmed,
		},
		{
			name:   "a policy that bounds no output",
			policy: Policy{Access: ReadOnly},
			want:   ErrInvalidPolicy,
		},
		{
			name: "a read only tool with a stager",
			policy: Policy{
				Access: ReadOnly, MaxOutputBytes: 1, Stager: fakeStager{},
			},
			want: ErrInvalidPolicy,
		},
		{
			name: "a workspace free tool with a write gate",
			policy: Policy{
				Access: NoWorkspace, MaxOutputBytes: 1, Writes: &fakeWriteGate{},
			},
			want: ErrInvalidPolicy,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.policy.Validate()
			if !errors.Is(err, tc.want) {
				t.Fatalf("the policy returned %v, want %v", err, tc.want)
			}
		})
	}
}

// TestPolicyDecisionPerAccessLevel checks the decision every access
// level makes: the capabilities it needs and whether it may continue
// after the reply switched lines.
func TestPolicyDecisionPerAccessLevel(t *testing.T) {
	cases := []struct {
		access      Access
		policy      Policy
		wantAllowed bool
	}{
		{NoWorkspace, noWorkspacePolicy(), true},
		{ReadOnly, readOnlyPolicy(), false},
		{KnownTargets, knownTargetsPolicy("a.txt"), false},
		{UnknownWrites, unknownWritesPolicy(), false},
	}
	for _, tc := range cases {
		t.Run(tc.access.String(), func(t *testing.T) {
			if err := tc.policy.Validate(); err != nil {
				t.Fatalf("the %s policy is refused: %v", tc.access, err)
			}
			if got := tc.policy.AllowsAfterSwitch(); got != tc.wantAllowed {
				t.Fatalf("the %s policy allows %v after the switch, want %v",
					tc.access, got, tc.wantAllowed)
			}
		})
	}
}

// TestPolicyNotGuessedFromAnnotations checks that a tool that looks
// read only is not given a read-only policy. The host never resolves a
// policy from a name or from an annotation.
func TestPolicyNotGuessedFromAnnotations(t *testing.T) {
	looking := &fakeTool{name: "read_file", description: "read-only: reads a file and never writes"}
	registry, err := Freeze([]Source{{Tool: looking}})
	if err != nil {
		t.Fatalf("Freeze: %v", err)
	}
	registration, ok := registry.Lookup("read_file")
	if !ok {
		t.Fatal("the frozen set has no registration of the tool")
	}
	if registration.Policy.Access == ReadOnly {
		t.Fatal("the policy of the tool was guessed to be read only")
	}
	gate := NewGate(registry, nil)
	if _, err := gate.Admit(t.Context(), "read_file", json.RawMessage(`{}`)); !errors.Is(err, ErrUnknownPolicy) {
		t.Fatalf("the gate returned %v, want ErrUnknownPolicy", err)
	}
}

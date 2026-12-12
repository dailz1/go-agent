//go:build linux && amd64

package fileversion

import (
	"context"
	"os"
	"testing"
)

// The tests of the capability probe.
//
// The probe answers the strongest mode this executable, this identity,
// this target and this tool can reach, and it says why a stronger mode
// is not offered. A cached pass grants no authority: the probe runs on
// every admission.

// TestProbeReadOnlyFallsBackPrecisely covers the fallback to the
// read-only profile.
//
// The confinement is measured and holds, so the read-only profile is
// offered. The writable profile is not established on this machine, and
// the refusal says exactly which check is missing. A writable request is
// never answered with the read-only mode.
func TestProbeReadOnlyFallsBackPrecisely(t *testing.T) {
	stager, scope := testMeasuredStaging(t)
	capability := stager.Probe(context.Background(), Requirements{Tool: "test", Target: scope.Root})
	if capability.Mode == ModeNeither {
		for _, reason := range capability.Reasons {
			switch reason.Code {
			case ReasonCoreDumpUnverified, ReasonCoreDumpWriteChannel,
				ReasonUntrustedExecutable, ReasonRootUnverified:
				t.Skipf("this machine's own policy blocks the confinement: %s", reason.Detail)
			}
		}
		t.Fatalf("the probe answered Neither: %v", capability.Reasons)
	}
	if capability.Mode != ModeReadOnly {
		t.Fatalf("the probe answered %s, want ReadOnly", capability.Mode)
	}
	if !hasReason(capability.Reasons, ReasonWritableNotEstablished) {
		t.Fatalf("the probe gave no reason for the missing writable profile: %v", capability.Reasons)
	}
	if !hasReason(capability.Reasons, ReasonNoBoundedSlot) {
		t.Fatalf("the probe gave no reason for the missing slot: %v", capability.Reasons)
	}
	writable := stager.Probe(context.Background(), Requirements{
		Tool: "test", Target: scope.Root, Writable: true,
	})
	if writable.Mode != ModeNeither {
		t.Fatalf("the probe answered %s for a writable request, want Neither", writable.Mode)
	}
	if !hasReason(writable.Reasons, ReasonWritableNotEstablished) {
		t.Fatalf("the refusal carries no reason for the missing writable profile: %v", writable.Reasons)
	}
}

// TestRealConfinedShellRefusedOffCertifiedDeployment covers the request
// for a real shell on a machine that is not a certified deployment.
//
// The request is refused with the reason that says why, and it is never
// answered with a weaker mode. On a certified deployment the same
// request has to be answered with the writable profile, so the test
// fails there.
func TestRealConfinedShellRefusedOffCertifiedDeployment(t *testing.T) {
	stager, scope := testMeasuredStaging(t)
	capability := stager.Probe(context.Background(), Requirements{
		Tool: "/bin/sh", Target: scope.Root, Writable: true,
	})
	if capability.Mode != ModeNeither {
		t.Fatalf("the probe offered %s for a writable shell, want Neither", capability.Mode)
	}
	if !hasReason(capability.Reasons, ReasonWritableNotEstablished) {
		t.Fatalf("the refusal carries no reason for the missing writable profile: %v", capability.Reasons)
	}
	if os.Getenv("FILEVERSION_CERTIFY") == "1" {
		t.Fatalf("the certified deployment offers no writable shell: %v", capability.Reasons)
	}
}

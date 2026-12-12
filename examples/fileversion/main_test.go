package main

import (
	"strings"
	"testing"

	"github.com/dailz1/go-agent/fileversion"
)

func TestProbeReportPrintsModeAndReasons(t *testing.T) {
	report, err := probeReport(false)
	if err != nil {
		t.Fatalf("probeReport: %v", err)
	}
	if !strings.Contains(report, "Mode: ") {
		t.Fatalf("the report names no mode: %q", report)
	}
	if !strings.Contains(report, "Reasons:") {
		t.Fatalf("the report names no reasons: %q", report)
	}
	if !strings.Contains(report, "WritableNotEstablished") {
		t.Fatalf("the report does not say why the writable profile is missing: %q", report)
	}
}

func TestProbeReportRefusesAWritableRequest(t *testing.T) {
	report, err := probeReport(true)
	if err != nil {
		t.Fatalf("probeReport: %v", err)
	}
	if !strings.Contains(report, "Mode: "+string(fileversion.ModeNeither)) {
		t.Fatalf("a writable request was not refused: %q", report)
	}
}

package wire

import (
	"strings"
	"testing"
)

func TestPreflightDiscoveryInit(t *testing.T) {
	for _, tc := range []struct {
		name           string
		tools, textLen int
		wantErr        string
	}{
		{"exact", 1, 2795982, ""},
		{"two bytes over", 2, 2795939, "16777218 bytes"},
		{"one corpus byte over", 1, 2795983, "16777222 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := InitBody{Discovery: true, Tools: make([]ToolDescriptor, tc.tools), SearchCorpus: make([]string, tc.tools)}
			body.SearchCorpus[0] = strings.Repeat("x", tc.textLen)
			err := PreflightInit(body)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("PreflightInit = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestDiscoveryInitSizeOverflow(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		total, overhead, length int64
	}{
		{"escape multiplication", SkeletonBound, 4, mathMaxInt64/6 + 1},
		{"record addition", mathMaxInt64 - 3, 4, 0},
		{"total after escaping", mathMaxInt64 - 9, 4, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			size := initTextSize(tc.total, tc.overhead, tc.length)
			if size != -1 || fits("init", size, MaxFrame) == nil {
				t.Fatalf("overflow must be rejected, size=%d", size)
			}
		})
	}
}

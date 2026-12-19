package manuscript

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPreflightChecksDeliveryLinksAndNumbers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("notes"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, body string
		pass       bool
	}{
		{name: "local file and anchor", body: "[file](notes.txt) and [heading](#example)"},
		{name: "valid", body: "[file](notes.txt) and [heading](#test-heading)", pass: true},
		{name: "escape delivery", body: "[file](../notes.txt)"},
		{name: "unknown file", body: "[file](missing.txt)"},
		{name: "reference link", body: "[file][notes]"},
		{name: "retained evidence", body: "[e:unknown]"},
		{name: "unknown number", body: "Claim [1]"},
		{name: "out of order", body: "Claim [2] before [1]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw := "---\ntitle: Draft\nslug: test\ndate: 2026-11-30\ntags: []\ndraft: true\n---\n" +
				"\n## Test Heading\n\n" + tc.body + "\n"
			_, err := Preflight([]byte(raw), "test", dir, nil)
			if (err == nil) != tc.pass {
				t.Fatalf("preflight = %v, want pass=%t", err, tc.pass)
			}
		})
	}
}

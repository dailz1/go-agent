package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveKey(t *testing.T) {
	for _, tc := range []struct {
		name, provider, env, stored, want, source string
	}{
		{
			name: "environment wins", provider: "openai", env: "env-key", stored: "saved-key",
			want: "env-key", source: "env:WRITER_TEST_EXPLICIT_OVERRIDE",
		},
		{
			name: "absent environment uses provider entry", provider: "openai_responses", stored: "saved-key",
			want: "saved-key", source: "credentials.json",
		},
		{name: "neither source gives login hint", provider: "glm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const env = "WRITER_TEST_EXPLICIT_OVERRIDE"
			t.Setenv(env, tc.env)
			path := filepath.Join(t.TempDir(), "credentials.json")
			if tc.stored != "" {
				if err := saveKey(path, keyCredential{Provider: tc.provider, APIKey: tc.stored}); err != nil {
					t.Fatal(err)
				}
			}
			got, source, err := (providerConfig{APIKeyEnv: env}).resolveKey(tc.provider, path)
			if tc.want == "" {
				if err == nil || !strings.Contains(err.Error(), "run writer login") {
					t.Fatalf("missing key error = %v, want login hint", err)
				}
				return
			}
			if err != nil || got != tc.want || source != tc.source {
				t.Fatalf("credential resolution source = %q, error = %v, key match = %v", source, err, got == tc.want)
			}
		})
	}
}

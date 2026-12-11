package fileversion

import (
	"bytes"
	"testing"
)

func TestSplitLines(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []string
	}{
		{"empty", "", nil},
		{"single without LF", "a", []string{"a"}},
		{"single with LF", "a\n", []string{"a\n"}},
		{"LF only", "\n", []string{"\n"}},
		{"two lines", "a\nb\n", []string{"a\n", "b\n"}},
		{"no trailing LF", "a\nb", []string{"a\n", "b"}},
		{"CRLF kept whole", "a\r\nb\r\n", []string{"a\r\n", "b\r\n"}},
		{"empty middle line", "a\n\nb\n", []string{"a\n", "\n", "b\n"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := splitLines([]byte(tt.input))
			if len(got) != len(tt.want) {
				t.Fatalf("splitLines(%q) = %d lines, want %d", tt.input, len(got), len(tt.want))
			}
			for i := range got {
				if !bytes.Equal(got[i], []byte(tt.want[i])) {
					t.Fatalf("splitLines(%q)[%d] = %q, want %q", tt.input, i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestIsBinary(t *testing.T) {
	tests := []struct {
		name string
		b    []byte
		want bool
	}{
		{"empty", nil, false},
		{"plain text", []byte("hello\nworld\n"), false},
		{"NUL first byte", append([]byte{0}, bytes.Repeat([]byte("a"), 10)...), true},
		{"NUL at 7999", append(bytes.Repeat([]byte("a"), 7999), 0), true},
		{"NUL at 8000", append(bytes.Repeat([]byte("a"), 8000), 0), false},
		{"NUL far out", append(bytes.Repeat([]byte("a"), 20000), 0), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isBinary(tt.b); got != tt.want {
				t.Fatalf("isBinary(%d bytes) = %v, want %v", len(tt.b), got, tt.want)
			}
		})
	}
}

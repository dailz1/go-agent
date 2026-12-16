package fileversion

// The tests of the short codes of the environment line.
//
// The line is what the model reads: four segments of six characters, no
// name and no path. The codes are checked, so a garbled segment is
// refused instead of naming a wrong version, and a value that does not
// fit fails the request instead of wrapping.

import (
	"errors"
	"strings"
	"testing"
)

// TestShortEnvironmentRoundTrip checks that the environment line carries
// exactly four checked segments and that it decodes to the identity it
// was built from.
func TestShortEnvironmentRoundTrip(t *testing.T) {
	identity := ShortIdentity{Copy: 1, Generation: 2, Line: 3, Node: 4096}
	line, err := EncodeShortEnvironment(identity)
	if err != nil {
		t.Fatalf("EncodeShortEnvironment: %v", err)
	}
	if len(line) != 27 {
		t.Fatalf("the environment line is %d bytes, want 27: %q", len(line), line)
	}
	segments := strings.Split(line, "/")
	if len(segments) != 4 {
		t.Fatalf("the environment line holds %d segments, want 4: %q", len(segments), line)
	}
	for i, segment := range segments {
		if len(segment) != ShortWidth {
			t.Fatalf("the segment %d is %d characters, want %d: %q", i, len(segment), ShortWidth, segment)
		}
		for _, character := range segment {
			if !strings.ContainsRune(shortAlphabet, character) {
				t.Fatalf("the segment %d holds %q, which is outside the short alphabet: %q", i, character, segment)
			}
		}
	}
	decoded, err := DecodeShortEnvironment(line)
	if err != nil {
		t.Fatalf("DecodeShortEnvironment: %v", err)
	}
	if decoded != identity {
		t.Fatalf("the line decodes to %+v, want %+v", decoded, identity)
	}
}

// TestShortSegmentChecksumRefusesAGarbledCode checks that a segment that
// was garbled is refused instead of naming a version.
func TestShortSegmentChecksumRefusesAGarbledCode(t *testing.T) {
	line, err := EncodeShortEnvironment(ShortIdentity{Copy: 1, Generation: 2, Line: 3, Node: 4})
	if err != nil {
		t.Fatalf("EncodeShortEnvironment: %v", err)
	}
	segments := strings.Split(line, "/")
	// The last character of the node segment is the check: a garbled
	// segment must not check.
	garbled := segments[3][:ShortWidth-1] + "0"
	if garbled == segments[3] {
		garbled = segments[3][:ShortWidth-1] + "1"
	}
	segments[3] = garbled
	if _, err := DecodeShortEnvironment(strings.Join(segments, "/")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("the garbled segment returned %v, want ErrInvalid", err)
	}
	// A segment of another kind does not check either.
	swapped := strings.Join([]string{segments[1], segments[0], segments[2], segments[3]}, "/")
	if _, err := DecodeShortEnvironment(swapped); !errors.Is(err, ErrInvalid) {
		t.Fatalf("the swapped segments returned %v, want ErrInvalid", err)
	}
	// A line that is not four segments is refused.
	if _, err := DecodeShortEnvironment(line + "/000000"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("the long line returned %v, want ErrInvalid", err)
	}
}

// TestShortCodeOverflowFails checks that a value that does not fit fails
// the request: the code is never wrapped and it is never truncated.
func TestShortCodeOverflowFails(t *testing.T) {
	if _, err := EncodeShortEnvironment(ShortIdentity{Copy: shortValueMax + 1}); !errors.Is(err, ErrShortIDExhausted) {
		t.Fatalf("the copy code that does not fit returned %v, want ErrShortIDExhausted", err)
	}
	if _, err := EncodeShortEnvironment(ShortIdentity{Generation: shortValueMax + 1}); !errors.Is(err, ErrShortIDExhausted) {
		t.Fatalf("the generation that does not fit returned %v, want ErrShortIDExhausted", err)
	}
	if _, err := EncodeShortEnvironment(ShortIdentity{Line: LineID(shortValueMax + 1)}); !errors.Is(err, ErrShortIDExhausted) {
		t.Fatalf("the line that does not fit returned %v, want ErrShortIDExhausted", err)
	}
	if _, err := EncodeShortEnvironment(ShortIdentity{Node: NodeID(shortValueMax + 1)}); !errors.Is(err, ErrShortIDExhausted) {
		t.Fatalf("the node that does not fit returned %v, want ErrShortIDExhausted", err)
	}
	// The largest value that fits still encodes and decodes.
	identity := ShortIdentity{Copy: shortValueMax, Generation: shortValueMax,
		Line: LineID(shortValueMax), Node: NodeID(shortValueMax)}
	line, err := EncodeShortEnvironment(identity)
	if err != nil {
		t.Fatalf("EncodeShortEnvironment: %v", err)
	}
	decoded, err := DecodeShortEnvironment(line)
	if err != nil {
		t.Fatalf("DecodeShortEnvironment: %v", err)
	}
	if decoded != identity {
		t.Fatalf("the line decodes to %+v, want %+v", decoded, identity)
	}
}

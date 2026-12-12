package fileversion

// The short codes of the environment line.
//
// One direct decision request carries a line of four short codes: the
// copy, the generation, the line and the node. Every code is six
// characters of the uppercase base 36, the four are separated by a
// slash, and the line is 27 bytes long. The line carries no name, no
// path and no notice text.
//
// The copy code is persistent: the ledger of the project allocates it
// once and never reuses it. Every segment carries a checksum of its kind
// and its value, so a segment that was garbled, that was cut short or
// that was read from another position is refused instead of naming a
// wrong version.
//
// A value that does not fit fails the request. The code is never wrapped
// and it is never truncated: a wrapped code names another copy, and a
// truncated one names another version. The environment line is transient:
// it never enters the history of the thread.

import (
	"errors"
	"fmt"
	"strings"
)

// The parameters of the short codes. The project ledger pins them when
// it opens, and a project that named other ones is refused.
const (
	// ShortRadix is the base of the short codes.
	ShortRadix = 36

	// ShortWidth is the width of one segment of the environment line.
	ShortWidth = 6

	// shortValueWidth is the number of characters the value of a segment
	// carries.
	shortValueWidth = 4

	// shortCheckWidth is the number of characters the checksum of a
	// segment carries.
	shortCheckWidth = 2
)

// The bounds of the values a segment carries.
const (
	// shortValueMax is the largest value a segment carries: four
	// characters of the short alphabet.
	shortValueMax = 36*36*36*36 - 1

	// shortCheckMax is the largest checksum a segment carries: two
	// characters of the short alphabet.
	shortCheckMax = 36*36 - 1
)

// The kinds of the segments. The checksum covers the kind, so a segment
// of one kind is never read as a segment of another.
const (
	shortKindCopy = uint64(iota + 1)
	shortKindGeneration
	shortKindLine
	shortKindNode
)

// shortSegments is the number of segments of the environment line.
const shortSegments = 4

// ErrShortIDExhausted is returned when a value does not fit a short
// code. The request that needed it fails: the code is never wrapped and
// it is never truncated.
var ErrShortIDExhausted = errors.New("fileversion: the short code space is exhausted")

// shortAlphabet is the alphabet of the short codes: the digits and the
// uppercase letters, in that order.
const shortAlphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"

// ShortIdentity is the identity an environment line names.
//
// The identity is the committed fact of one direct decision request: the
// copy the run acts on, the generation that copy is at and the version
// the copy shows.
type ShortIdentity struct {
	// Copy is the persistent short code of the copy.
	Copy uint64

	// Generation is the generation of the copy.
	Generation uint64

	// Line is the line of the version.
	Line LineID

	// Node is the node of the version.
	Node NodeID
}

// EncodeShortEnvironment encodes the environment line of one direct
// decision request.
//
// The line carries exactly four segments: the copy, the generation, the
// line and the node. Every segment is six characters of the uppercase
// base 36 with leading zeroes, and the segments are separated by a
// slash.
//
// A value that does not fit fails the request: the line is never wrapped
// and it is never truncated.
func EncodeShortEnvironment(id ShortIdentity) (string, error) {
	parts := []struct {
		kind  uint64
		value uint64
	}{
		{shortKindCopy, id.Copy},
		{shortKindGeneration, id.Generation},
		{shortKindLine, uint64(id.Line)},
		{shortKindNode, uint64(id.Node)},
	}
	segments := make([]string, 0, shortSegments)
	for _, part := range parts {
		segment, err := encodeShortSegment(part.kind, part.value)
		if err != nil {
			return "", err
		}
		segments = append(segments, segment)
	}
	return strings.Join(segments, "/"), nil
}

// DecodeShortEnvironment decodes the environment line of one direct
// decision request.
//
// A line that does not hold four segments of six characters, and a
// segment whose checksum does not hold, are refused: the model never
// reads a partial fact and it never reads a wrong version.
func DecodeShortEnvironment(line string) (ShortIdentity, error) {
	parts := strings.Split(line, "/")
	if len(parts) != shortSegments {
		return ShortIdentity{}, fmt.Errorf("fileversion: the environment line holds %d segments, want %d: %w",
			len(parts), shortSegments, ErrInvalid)
	}
	var id ShortIdentity
	targets := []struct {
		kind uint64
		into *uint64
	}{
		{shortKindCopy, &id.Copy},
		{shortKindGeneration, &id.Generation},
		{shortKindLine, (*uint64)(&id.Line)},
		{shortKindNode, (*uint64)(&id.Node)},
	}
	for i, target := range targets {
		value, err := decodeShortSegment(target.kind, parts[i])
		if err != nil {
			return ShortIdentity{}, err
		}
		*target.into = value
	}
	return id, nil
}

// encodeShortSegment encodes one value with its checksum.
//
// The segment carries the value in its first four characters and the
// checksum in its last two. The checksum covers the kind of the segment
// and its value.
func encodeShortSegment(kind uint64, value uint64) (string, error) {
	if value > shortValueMax {
		return "", fmt.Errorf("fileversion: the short code value %d does not fit %d characters: %w",
			value, shortValueWidth, ErrShortIDExhausted)
	}
	return shortRender(value, shortValueWidth) + shortRender(shortChecksum(kind, value), shortCheckWidth), nil
}

// decodeShortSegment decodes one segment and checks its checksum.
//
// A segment that does not check is refused: a garbled segment never
// names a version.
func decodeShortSegment(kind uint64, segment string) (uint64, error) {
	if len(segment) != ShortWidth {
		return 0, fmt.Errorf("fileversion: the short code segment %q is not %d characters: %w",
			segment, ShortWidth, ErrInvalid)
	}
	value, err := shortParse(segment[:shortValueWidth])
	if err != nil {
		return 0, err
	}
	check, err := shortParse(segment[shortValueWidth:])
	if err != nil {
		return 0, err
	}
	if check != shortChecksum(kind, value) {
		return 0, fmt.Errorf("fileversion: the short code segment %q does not check: %w", segment, ErrInvalid)
	}
	return value, nil
}

// shortChecksum is the checksum of one segment.
//
// The checksum covers the kind of the segment and its value, so a
// segment of one kind is never read as a segment of another and a
// garbled value is refused.
func shortChecksum(kind, value uint64) uint64 {
	const (
		offset = 14695981039346656037
		prime  = 1099511628211
	)
	hash := uint64(offset)
	for shift := uint(0); shift < 64; shift += 8 {
		hash ^= (kind >> shift) & 0xff
		hash *= prime
		hash ^= (value >> shift) & 0xff
		hash *= prime
	}
	return hash % (shortCheckMax + 1)
}

// shortRender renders a number in the short alphabet with leading
// zeroes.
func shortRender(value uint64, width int) string {
	buffer := make([]byte, width)
	for i := width - 1; i >= 0; i-- {
		buffer[i] = shortAlphabet[value%ShortRadix]
		value /= ShortRadix
	}
	return string(buffer)
}

// shortParse reads a number in the short alphabet.
//
// A character outside the alphabet is refused: the short codes are
// ASCII and a character outside it never names a value.
func shortParse(text string) (uint64, error) {
	var value uint64
	for _, character := range text {
		index := strings.IndexRune(shortAlphabet, character)
		if index < 0 {
			return 0, fmt.Errorf("fileversion: the short code %q holds a character outside the alphabet: %w",
				text, ErrInvalid)
		}
		value = value*ShortRadix + uint64(index)
	}
	return value, nil
}

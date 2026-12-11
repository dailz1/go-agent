package fileversion

import (
	"bytes"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestTree_RoundTripCodec(t *testing.T) {
	want := []treeEntry{
		{Name: "a", Entry: Entry{Hash: Hash{1}, Size: 0x0102030405060708, Mode: 0x11223344}},
		{Name: "é", Dir: true, Entry: Entry{Hash: Hash{2}}},
	}
	raw, err := encodeTree(want)
	if err != nil {
		t.Fatal(err)
	}
	golden := "4656543102000000" + "0101006101" + strings.Repeat("00", 31) +
		"080706050403020144332211" + "020200c3a902" + strings.Repeat("00", 31)
	if got := hex.EncodeToString(raw); got != golden {
		t.Fatalf("wire bytes = %s, want %s", got, golden)
	}
	got, err := decodeTree(raw)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("decode: %+v, %v", got, err)
	}
	empty, err := encodeTree(nil)
	if err != nil || !bytes.Equal(empty, []byte("FVT1\x00\x00\x00\x00")) {
		t.Fatalf("empty encoding = %x, %v", empty, err)
	}
	if hashTree(empty) != emptyTreeHash || emptyTreeHash.String() != "69c11cb69abaad547a0edf650bc8256039b8aa9929ea54fc1835eebd213b0252" {
		t.Fatal("wrong empty tree hash")
	}
}

// Encode raw records independently so encoder normalization cannot hide
// malformed inputs from the decoder.
func rawTreeFixture(entries ...treeEntry) []byte {
	wire := []byte{'F', 'V', 'T', '1', byte(len(entries)), 0, 0, 0}
	for _, e := range entries {
		kind := byte(1)
		if e.Dir {
			kind = 2
		}
		wire = append(wire, kind, byte(len(e.Name)), 0)
		wire = append(wire, e.Name...)
		wire = append(wire, e.Hash[:]...)
		if !e.Dir {
			wire = append(wire, make([]byte, 12)...)
		}
	}
	return wire
}

func TestTree_DecodeStrict(t *testing.T) {
	a, b := treeEntry{Name: "foo"}, treeEntry{Name: "foo.bar"}
	dir := treeEntry{Name: "foo", Dir: true}
	raw := rawTreeFixture(a)
	wrongKind := bytes.Clone(raw)
	wrongKind[8] = 0
	impossibleCount := bytes.Clone(raw)
	impossibleCount[7] = 255
	for _, tt := range []struct {
		name string
		data []byte
	}{
		{"bad magic", []byte("FVT2\x00\x00\x00\x00")},
		{"count exceeds bytes", impossibleCount},
		{"truncated", raw[:len(raw)-1]},
		{"trailing byte", append(bytes.Clone(raw), 0)},
		{"unknown kind", wrongKind},
		{"out of order", rawTreeFixture(dir, b)},
		{"duplicate files", rawTreeFixture(a, a)},
		{"duplicate directories", rawTreeFixture(dir, dir)},
		{"duplicate file and directory separated in Git order", rawTreeFixture(a, b, dir)},
		{"illegal depth", rawTreeFixture(treeEntry{Name: "a/b"})},
		{"empty name", rawTreeFixture(treeEntry{})},
		{"dot", rawTreeFixture(treeEntry{Name: "."})},
		{"dot dot", rawTreeFixture(treeEntry{Name: "..", Dir: true})},
		{"invalid utf8", rawTreeFixture(treeEntry{Name: "\xff"})},
		{"NUL byte", rawTreeFixture(treeEntry{Name: "a\x00b"})},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := decodeTree(tt.data); !errors.Is(err, ErrCorruptObject) {
				t.Fatalf("decode error = %v, want ErrCorruptObject", err)
			}
		})
	}
}

func TestTree_SortOrderMatchesGitRule(t *testing.T) {
	entries := []treeEntry{{Name: "foo0"}, {Name: "foo", Dir: true}, {Name: "foo.bar"}}
	raw, err := encodeTree(entries)
	if err != nil {
		t.Fatal(err)
	}
	if want := rawTreeFixture(entries[2], entries[1], entries[0]); !bytes.Equal(raw, want) {
		t.Fatalf("expected foo.bar, foo/, foo0 order; wire = %x", raw)
	}
}

package fileversion

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func frameHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestFrame_GoldenBytes(t *testing.T) {
	t.Run("objects", checkGoldenObjects)
	t.Run("object-boundaries", checkGoldenObjectBoundaries)
	for _, tc := range []struct{ name, header, body string }{
		{"minimum", "46564c3101000000feffffffd9dbeb5f", "0"},
		{"maximum", "46564c3100001000ffffefff96fcb930", strings.Repeat("x", 1<<20)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := append(append(frameHex(t, tc.header), tc.body...), '\n')
			got, err := encodeFrame([]byte(tc.body))
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("encoded frame differs from golden (length %d): %v", len(got), err)
			}
			body, state, err := readFrame(bytes.NewReader(want))
			if err != nil || state != frameOK || string(body) != tc.body {
				t.Fatalf("read golden: state=%v err=%v", state, err)
			}
		})
	}
	for _, n := range []int{0, (1 << 20) + 1} {
		if _, err := encodeFrame(bytes.Repeat([]byte{'x'}, n)); err == nil {
			t.Fatalf("encoded out-of-range body length %d", n)
		}
	}
	if _, err := encodeFrame(bytes.Repeat([]byte{'x'}, (1<<20)+1)); !errors.Is(err, ErrRecordTooLarge) {
		t.Fatalf("oversized frame: %v", err)
	}
}

func checkGoldenObjects(t *testing.T) {
	s := logRepo(t, osFS{})
	for _, tc := range []struct {
		name, wire, hash, raw string
		kind                  byte
	}{
		{"raw-empty", "46564f31010000000000000000000000000000000000", "4bf5122f344554c53bde2ebb8cd2b7e3d1600ad631c385a5d7cce23c7785459a", "", 1},
		{"flate-1024", "46564f31010100040000000000000b00000000000000aba81805a360148c540000", "7030d084328cdd174ca245fbbbdacdb1fdc8e4eb35b79ad87b56724eb1be4278", strings.Repeat("x", 1024), 1},
		{"empty-directory", "46564f310200080000000000000008000000000000004656543100000000", "69c11cb69abaad547a0edf650bc8256039b8aa9929ea54fc1835eebd213b0252", "FVT1\x00\x00\x00\x00", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := frameHex(t, tc.wire)
			h := Hash(frameHex(t, tc.hash))
			path := filepath.Join(s.root, "objects", tc.hash[:2], tc.hash[2:])
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, want, 0o600); err != nil {
				t.Fatal(err)
			}
			if s.objectPath(h) != path {
				t.Fatalf("object path differs from the golden path: %s", s.objectPath(h))
			}
			fd, err := s.openObject(h, tc.kind)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(fd)
			_ = fd.Close()
			if err != nil || string(got) != tc.raw {
				t.Fatalf("decoded %d bytes, want %d: %v", len(got), len(tc.raw), err)
			}
			digest, _, _, tmp, err := s.stageObject(tc.kind, Source{Data: []byte(tc.raw)})
			if err != nil || digest != h {
				t.Fatalf("staged hash=%s, want %s: %v", digest, h, err)
			}
			// DEFLATE permits multiple wire representations; the fixed
			// compressed fixture above tests interoperability.
			if tc.name != "flate-1024" {
				staged, err := os.ReadFile(tmp)
				if err != nil || !bytes.Equal(staged, want) {
					t.Fatalf("staged bytes = %x, want %x: %v", staged, want, err)
				}
			}
		})
	}
}

const goldenSmallFrame = "46564c3107000000f8ffffffc66ca9ec7b2261223a317d0a"

func TestFrame_EveryTruncationIsTorn(t *testing.T) {
	frame := frameHex(t, goldenSmallFrame)
	for cut := 1; cut < len(frame); cut++ {
		body, state, err := readFrame(bytes.NewReader(frame[:cut]))
		if err != nil || state != frameTorn || body != nil {
			t.Fatalf("cut %d: body=%q state=%v err=%v", cut, body, state, err)
		}
	}
	t.Logf("all %d nonempty proper prefixes classified torn", len(frame)-1)
}

func TestFrame_AnySingleBitFlipIsDetected(t *testing.T) {
	frame := frameHex(t, goldenSmallFrame)
	for i := range frame {
		for bit := range 8 {
			flipped := bytes.Clone(frame)
			flipped[i] ^= 1 << bit
			if _, state, err := readFrame(bytes.NewReader(flipped)); err != nil || state != frameCorrupt {
				t.Fatalf("byte %d bit %d: state=%v err=%v", i, bit, state, err)
			}
		}
	}
}

func TestFrame_HeaderCoverageFixture(t *testing.T) {
	frame := frameHex(t, goldenSmallFrame)
	bodyOnly := crc32.Checksum([]byte(`{"a":1}`), crc32.MakeTable(crc32.Castagnoli))
	binary.LittleEndian.PutUint32(frame[12:16], bodyOnly)
	if _, state, err := readFrame(bytes.NewReader(frame)); err != nil || state != frameCorrupt {
		t.Fatalf("body-only CRC accepted: state=%v err=%v", state, err)
	}
}

func TestCanonical_RoundTripAndStrictReject(t *testing.T) {
	type payload struct {
		Z []uint64 `json:"z"`
		N uint64   `json:"n"`
		A *string  `json:"a"`
	}
	const canonical = `{"a":null,"n":18446744073709551615,"z":[]}`
	got, err := encodeCanonical(payload{N: ^uint64(0)})
	if err != nil || string(got) != canonical {
		t.Fatalf("encode = %s, %v", got, err)
	}
	var p payload
	if err := decodeCanonical(got, &p); err != nil || p.N != ^uint64(0) || p.A != nil || p.Z == nil {
		t.Fatalf("decode = %+v, %v", p, err)
	}
	for _, bad := range []string{
		`{"a":null,"n":1,"x":0,"z":[]}`, `{"a":null,"n":1,"n":1,"z":[]}`,
		`{"a":null,"n":1.0,"z":[]}`, `{"a":null,"n":1e0,"z":[]}`,
		`{"n":1,"a":null,"z":[]}`, `{"A":null,"n":1,"z":[]}`,
		`{"a":"\ud800","n":1,"z":[]}`, "{\"a\":\"\xff\",\"n\":1,\"z\":[]}",
		`{"n":1,"z":[]}`, `{"a":null,"n":1,"z":null}`, canonical + " ",
	} {
		if err := decodeCanonical([]byte(bad), &p); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

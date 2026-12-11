package fileversion

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func writeGoldenObject(t *testing.T, s *Store, digest, header string, payload []byte, sparseSize int64) Hash {
	t.Helper()
	path := filepath.Join(s.root, "objects", digest[:2], digest[2:])
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	wire := append(frameHex(t, header), payload...)
	if err := os.WriteFile(path, wire, 0o600); err != nil {
		t.Fatal(err)
	}
	if sparseSize != 0 {
		if err := os.Truncate(path, int64(len(frameHex(t, header)))+sparseSize); err != nil {
			t.Fatal(err)
		}
	}
	return Hash(frameHex(t, digest))
}

func checkGoldenObjectBoundaries(t *testing.T) {
	s := logRepo(t, osFS{})
	const capBytes int64 = 4_294_967_296
	// SHA-256 of 0x01 followed by exactly 4 GiB of zeros, and by one more
	// zero, respectively (computed independently with Python hashlib).
	const zeroDigest = "15673cdc6087614d2fb92bc6b32adfd7d928aa87c9b59f9a44cdaf9d009c2883"
	const extraZeroDigest = "a0397a45c20f46bf47b5a30b784cb51f4e1753ee77ab88250992a7a6c5262723"
	// Python zlib raw DEFLATE of 32 KiB of zeros with Z_FULL_FLUSH.
	// The flush ends on a byte boundary, so literal blocks can be repeated.
	block := frameHex(t, "ecc101010000008090feafee080a00000000000000000000000000000000000000000000000000000000000000180000ffff")
	blocks := bytes.Repeat(block, 131072)
	for _, tc := range []struct {
		name, header, digest string
		payload              []byte
		sparseSize           int64
		over                 bool
	}{
		{"raw-max", "46564f31010000000000010000000000000001000000", zeroDigest, nil, capBytes, false},
		{"raw-over-one", "46564f31010001000000010000000100000001000000", extraZeroDigest, nil, capBytes + 1, true},
		{"flate-max", "46564f31010100000000010000000200640000000000", zeroDigest, append(blocks[:len(blocks):len(blocks)], 0x03, 0x00), 0, false},
		{"flate-over-one", "46564f31010101000000010000000300640000000000", extraZeroDigest, append(blocks[:len(blocks):len(blocks)], 0x63, 0x00, 0x00), 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := writeGoldenObject(t, s, tc.digest, tc.header, tc.payload, tc.sparseSize)
			r, err := s.openObject(h, 1)
			if tc.over {
				if r != nil {
					_ = r.Close()
				}
				if !errors.Is(err, ErrCorruptObject) {
					t.Fatalf("one-past-cap object opened: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			// Reading to EOF checks the decoded length and the fixed digest
			// without retaining gigabytes in memory.
			if n, err := io.Copy(io.Discard, r); err != nil || n != capBytes {
				t.Fatalf("decoded %d bytes, want %d with matching digest: %v", n, capBytes, err)
			}
		})
	}
	t.Run("directory", func(t *testing.T) {
		checkGoldenDirectoryBoundaries(t, s)
	})
}

func checkGoldenDirectoryBoundaries(t *testing.T, s *Store) {
	checkGoldenLargeDirectories(t, s)
	for _, tc := range []struct {
		name, header, digest, nameLen string
		n                             int
	}{
		{"name-max", "46564f3102002a000100000000002a00010000000000", "86240f6cba61d95bf4f727adccb0619545761623d292b8a1e581db0f2995b252", "ffff", 65_535},
		{"name-over-one", "46564f3102002b000100000000002b00010000000000", "5a509b73016a68fc0adf4c63c6c5e8483dca8af7a0111b382930c3c9a3851f0e", "0000", 65_536},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// One subdirectory, with literal FVT1 bytes and a zero child
			// hash. A 65,536-byte name cannot fit into its u16 length.
			name := bytes.Repeat([]byte{'a'}, tc.n)
			wire := append(append(frameHex(t, "465654310100000002"+tc.nameLen), name...), make([]byte, 32)...)
			h := writeGoldenObject(t, s, tc.digest, tc.header, wire, 0)
			r, err := s.openObject(h, 2)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			raw, err := io.ReadAll(r)
			if err != nil || !bytes.Equal(raw, wire) {
				t.Fatalf("directory object wire mismatch: %v", err)
			}
			entries, err := decodeTree(raw)
			if tc.n == 65_536 {
				if !errors.Is(err, ErrCorruptObject) {
					t.Fatalf("overlong name decoded: %v", err)
				}
			} else if err != nil || len(entries) != 1 || entries[0].Name != string(name) || !entries[0].Dir || entries[0].Hash != (Hash{}) {
				t.Fatalf("max-length name did not round-trip: %v", err)
			}
		})
	}
}

func checkGoldenLargeDirectories(t *testing.T, s *Store) {
	t.Helper()
	// Domain-prefixed SHA-256 values computed by a separate Python struct
	// and hashlib generator, independently of both Go object codecs.
	for _, tc := range []struct {
		name, header, digest string
		size                 int64
		lastNameLen          int
	}{
		{"envelope-max", "46564f3102010000000001000000", "3fe607eacbbdffa810e43c673382b8041c8458eaa03634770dd4d2a6e9e875f9", 4_294_967_296, 65_493},
		{"envelope-over-one", "46564f3102010100000001000000", "cc076cd5b05c2e0a7261431a67c3d77120a057f26b3cd75120704177a8f91336", 4_294_967_297, 65_494},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := goldenLargeDirectoryDeflate(t, tc.lastNameLen)
			// The decoded bytes are fixed; DEFLATE permits multiple
			// representations, so only the stored length is measured.
			header := binary.LittleEndian.AppendUint64(frameHex(t, tc.header), uint64(len(payload)))
			h := writeGoldenObject(t, s, tc.digest, hex.EncodeToString(header), payload, 0)
			r, err := s.openObject(h, 2)
			if tc.lastNameLen == 65_494 {
				if r != nil {
					_ = r.Close()
				}
				if !errors.Is(err, ErrCorruptObject) {
					t.Fatalf("one-past-cap directory opened: %v", err)
				}
				t.Logf("rejected directory declaring %d decoded bytes at open", tc.size)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			// A clean EOF verifies the domain-prefixed digest against h
			// as well as the decoded size and consumption of every byte.
			if n, err := io.Copy(io.Discard, r); err != nil || n != tc.size {
				t.Fatalf("decoded %d of %d bytes to EOF: %v", n, tc.size, err)
			}
			t.Logf("decoded %d bytes to EOF with SHA-256 %s", tc.size, h)
		})
	}
}

func goldenLargeDirectoryDeflate(t *testing.T, lastNameLen int) []byte {
	t.Helper()
	const count, nameLen = 65_536, 65_501
	child := frameHex(t, "69c11cb69abaad547a0edf650bc8256039b8aa9929ea54fc1835eebd213b0252")
	var payload bytes.Buffer
	z, err := flate.NewWriter(&payload, flate.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := z.Write(frameHex(t, "4656543100000100")); err != nil {
		t.Fatal(err)
	}
	// 65,536 sorted, unique subdirectory names. Each entry takes 64 KiB,
	// except the last, shortened to account for the 8-byte header.
	entry := make([]byte, 3+nameLen+32)
	entry[0] = 2
	binary.LittleEndian.PutUint16(entry[1:3], nameLen)
	copy(entry[3:], bytes.Repeat([]byte{'a'}, nameLen))
	copy(entry[3+nameLen:], child)
	for i := range count {
		hex.Encode(entry[3:11], []byte{0, 0, byte(i >> 8), byte(i)})
		if i == count-1 {
			binary.LittleEndian.PutUint16(entry[1:3], uint16(lastNameLen))
			copy(entry[3+lastNameLen:], child)
			entry = entry[:3+lastNameLen+32]
		}
		if _, err := z.Write(entry); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return payload.Bytes()
}

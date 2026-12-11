//go:build linux

package fileversion

import (
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"
)

func stampTestFrame(body string) []byte {
	var header [16]byte
	copy(header[:], "FVL1")
	binary.LittleEndian.PutUint32(header[4:], uint32(len(body)))
	binary.LittleEndian.PutUint32(header[8:], ^uint32(len(body)))
	table := crc32.MakeTable(crc32.Castagnoli)
	crc := crc32.Update(crc32.Checksum(header[:12], table), table, []byte(body))
	binary.LittleEndian.PutUint32(header[12:], crc)
	return append(append(header[:], body...), '\n')
}

func TestStamp_FastPathOnlyForOwnTokenAndSameEnd(t *testing.T) {
	for _, mode := range []string{"own", "foreign token", "different end", "different CRC", "damaged body"} {
		t.Run(mode, func(t *testing.T) {
			s := createLockTestStore(t)
			other := openLockTestStore(t, s.root)
			path := filepath.Join(s.root, logName)
			frame := stampTestFrame(`{"seq":1}`)
			requireOK(t, os.WriteFile(path, frame, 0o600))
			defer takeProject(t, s)()
			requireOK(t, s.stampTail(int64(len(frame))))
			switch mode {
			case "foreign token":
				requireOK(t, other.stampTail(int64(len(frame))))
			case "different end":
				requireOK(t, os.WriteFile(path, append(frame, '\n'), 0o600))
			case "different CRC":
				requireOK(t, os.WriteFile(path, stampTestFrame(`{"seq":2}`), 0o600))
			case "damaged body":
				frame[16] = '!'
				requireOK(t, os.WriteFile(path, frame, 0o600))
			}
			if got, want := s.confirmTail(), mode == "own"; got != want {
				t.Fatalf("confirmTail = %v, want %v (%s)", got, want, mode)
			}
		})
	}
}

func TestStamp_InvalidatedOnWriteFailure(t *testing.T) {
	f := &faultFS{target: kindStamp}
	s := createLockTestStore(t, withFS(f))
	requireOK(t, s.withProject(t.Context(), func() error {
		if err := s.stampTail(0); err != nil {
			return err
		}
		if !s.confirmTail() {
			t.Fatal("empty-log stamp should match")
		}
		return nil
	}))
	f.armed = true
	requireError(t, s.withProject(t.Context(), func() error { return s.stampTail(0) }), errInjectedIO)
	f.armed = false
	requireOK(t, s.underProject(t.Context(), func() error {
		if s.confirmTail() {
			t.Fatal("next acquisition accepted the old on-disk stamp after a write failure")
		}
		return nil
	}))
}

func TestHolder_LivenessProof(t *testing.T) {
	a := createLockTestStore(t)
	b := openLockTestStore(t, a.root)
	id := b.holderID()
	if a.holderExited(id) {
		t.Fatal("live holder considered exited")
	}
	requireOK(t, b.Close())
	if !a.holderExited(id) {
		t.Fatal("closed holder still considered live")
	}
	if a.holderExited(a.holderID()) {
		t.Fatal("closing one handle released another handle's liveness lock")
	}
	requireOK(t, os.Remove(filepath.Join(a.root, holdersName, id)))
	if a.holderExited(id) {
		t.Fatal("missing file cannot prove exit")
	}
}

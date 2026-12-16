package fileversion

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
)

func TestOpen_TruncatesTornTailAndSyncs(t *testing.T) {
	s, m := modelLogRepo(t)
	first := frames(t, firstNode(t, s))
	second := logFrame(t, logBody(2, "line_name", 1))
	data := append(bytes.Clone(first), second[:len(second)/2]...)
	injectLog(t, s, data)
	_ = s.Close()
	m.crash()
	if !bytes.Equal(logBytes(t, s), data) {
		t.Fatal("first power cut did not retain the persisted torn tail")
	}
	r, err := reopenLog(t, s)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	m.crash()
	if got := logBytes(t, s); !bytes.Equal(got, first) {
		t.Fatalf("second power cut restored torn suffix: %d bytes, want %d", len(got), len(first))
	}
	t.Logf("first cut retained %d bytes; Open repaired to %d bytes and the repair survived the second cut", len(data), len(first))
}

func TestOpen_MissingSealIsTorn(t *testing.T) {
	s := logRepo(t, osFS{})
	b := logFrame(t, logBody(1, "line_name", 1))
	injectLog(t, s, b[:len(b)-1])
	if _, err := reopenLog(t, s); err != nil {
		t.Fatal(err)
	}
	if got := logBytes(t, s); len(got) != 0 {
		t.Fatalf("retained unsealed frame: %x", got)
	}
}

func assertOpenStops(t *testing.T, tail []byte, want error) {
	t.Helper()
	s := logRepo(t, osFS{})
	data := append(logFrame(t, logBody(1, "line_name", 1)), tail...)
	injectLog(t, s, data)
	if err := s.SetLimits(context.Background(), Limits{Quota: 100, MaxBlob: 100}); !errors.Is(err, want) {
		t.Fatalf("live handle allowed project write: %v; want %v", err, want)
	}
	if r, err := reopenLog(t, s); r != nil || !errors.Is(err, want) {
		t.Fatalf("Open got handle=%t err=%v; want %v", r != nil, err, want)
	}
	if !bytes.Equal(logBytes(t, s), data) {
		t.Fatal("Open modified a rejected log")
	}
}

func TestOpen_SealedBadFrameStopsWrites(t *testing.T) {
	for _, body := range []string{`{}`, strings.Replace(string(logBody(2, "line_name", 1)), `"c"`, `"commit"`, 1)} {
		want := ErrCorruptLog
		if body != `{}` {
			want = ErrUnsupportedFormat
		}
		assertOpenStops(t, logFrame(t, []byte(body)), want)
	}
	b := logFrame(t, logBody(2, "line_name", 1))
	b[len(b)-1] = '!'
	assertOpenStops(t, b, ErrCorruptLog)
}

func TestOpen_SeqGapIsCorrupt(t *testing.T) {
	assertOpenStops(t, logFrame(t, logBody(3, "line_name", 1)), ErrCorruptLog)
}

func TestOpen_UnknownKindStopsWrites(t *testing.T) {
	assertOpenStops(t, logFrame(t, logBody(2, "new_kind", 1)), ErrUnsupportedFormat)
}

func TestOpen_NewerFormatStopsWrites(t *testing.T) {
	assertOpenStops(t, logFrame(t, logBody(2, "line_name", 2)), ErrUnsupportedFormat)
}

func TestOpen_TamperedLengthIsCorrupt(t *testing.T) {
	b := logFrame(t, logBody(2, "line_name", 1))
	binary.LittleEndian.PutUint32(b[4:8], 1<<20)
	assertOpenStops(t, b[:len(b)-1], ErrCorruptLog)
}

func TestOpen_OversizedLength(t *testing.T) {
	b := logFrame(t, logBody(2, "line_name", 1))[:16]
	binary.LittleEndian.PutUint32(b[4:8], 1<<20+1)
	binary.LittleEndian.PutUint32(b[8:12], ^uint32(1<<20+1))
	assertOpenStops(t, b, ErrCorruptLog)
}

func TestOpen_ZeroTailIsCorrupt(t *testing.T) {
	assertOpenStops(t, make([]byte, 3), ErrCorruptLog)
}

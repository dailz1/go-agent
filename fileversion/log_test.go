package fileversion

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func logRepo(t *testing.T, disk fsys) *Store {
	t.Helper()
	return createLogRepoAt(t, disk, filepath.Join(t.TempDir(), "repo"))
}

func createLogRepoAt(t *testing.T, disk fsys, root string) *Store {
	t.Helper()
	if !platformSupported() {
		t.Skip("repository locking unavailable")
	}
	s, err := Create(context.Background(), root, withFS(disk))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func modelLogRepo(t *testing.T) (*Store, *modelFS) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "repo")
	m := newModelFS(t, root)
	return createLogRepoAt(t, m, root), m
}

func logBody(seq int, kind string, format int) []byte {
	return fmt.Appendf(nil, `{"ask":{"line":1,"name":"next"},"fmt":%d,"kind":%q,"op":"op-%d","out":null,"seq":%d,"step":"c"}`, format, kind, seq, seq)
}

func logFrame(t *testing.T, body []byte) []byte {
	t.Helper()
	frame, err := encodeFrame(body)
	if err != nil {
		t.Fatal(err)
	}
	return frame
}

func injectLog(t *testing.T, s *Store, data []byte) {
	t.Helper()
	fd, err := s.fs.OpenFile(filepath.Join(s.root, logName), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()
	if n, err := fd.WriteAt(data, 0); n != len(data) || err != nil {
		t.Fatalf("inject: n=%d err=%v", n, err)
	}
	if err := fd.Sync(); err != nil {
		t.Fatal(err)
	}
}

func logBytes(t *testing.T, s *Store) []byte {
	t.Helper()
	fd, err := s.fs.OpenFile(filepath.Join(s.root, logName), os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()
	b, err := io.ReadAll(fd)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func reopenLog(t *testing.T, s *Store) (*Store, error) {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := Open(context.Background(), s.root, withFS(s.fs))
	if r != nil {
		t.Cleanup(func() { _ = r.Close() })
	}
	return r, err
}

func TestAppend_ReopenReadsAll(t *testing.T) {
	s := logRepo(t, osFS{})
	for i := 1; i <= 3; i++ {
		body := logBody(i, "line_name", 1)
		if i == 1 {
			body = indexJSON(t, firstNode(t, s))
		}
		if _, err := s.appendFrame(logFrame(t, body)); err != nil {
			t.Fatal(err)
		}
	}
	r, err := reopenLog(t, s)
	if err != nil {
		t.Fatal(err)
	}
	scan, err := scanLog(r.logFile)
	if err != nil || scan.torn || len(scan.records) != 3 || scan.records[2].Seq != 3 {
		t.Fatalf("scan = %+v, %v", scan, err)
	}
}

func TestAppend_SyncsBeforeReturn(t *testing.T) {
	s, m := modelLogRepo(t)
	body := logBody(1, "line_name", 1)
	end, err := s.appendFrame(logFrame(t, body))
	if err != nil || end != int64(len(body)+17) {
		t.Fatalf("append = %d, %v", end, err)
	}
	_ = s.Close()
	m.crash()
	if got := logBytes(t, s); !bytes.Equal(got, logFrame(t, body)) {
		t.Fatalf("acknowledged frame lost after crash: %x", got)
	}
}

type logFaultFile struct {
	file
	syncErr error
	cut     int
}

func (f *logFaultFile) Sync() error {
	if err := f.syncErr; err != nil {
		f.syncErr = nil
		return err
	}
	return f.file.Sync()
}

func (f *logFaultFile) WriteAt(p []byte, off int64) (int, error) {
	if f.cut > 0 {
		p = p[:f.cut]
	}
	return f.file.WriteAt(p, off)
}

func TestAppend_SyncFailureReconciles(t *testing.T) {
	s, m := modelLogRepo(t)
	errSync := errors.New("injected sync error")
	s.logFile = &logFaultFile{file: s.logFile, syncErr: errSync}
	body := indexJSON(t, firstNode(t, s))
	if end, err := s.appendFrame(logFrame(t, body)); end != 0 || !errors.Is(err, errSync) {
		t.Fatalf("append = %d, %v", end, err)
	}
	_ = s.Close()
	m.crash()
	if got := logBytes(t, s); !bytes.Equal(got, logFrame(t, body)) {
		t.Fatalf("complete frame not reconciled durably: %x", got)
	}
}

func TestAppend_ShortWriteReconciles(t *testing.T) {
	s, _ := modelLogRepo(t)
	s.logFile = &logFaultFile{file: s.logFile, cut: 21}
	if _, err := s.appendFrame(logFrame(t, logBody(1, "line_name", 1))); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("append error: %v", err)
	}
	if got := logBytes(t, s); len(got) != 0 {
		t.Fatalf("short append not repaired: %x", got)
	}
}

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

package fileversion

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func twoLogFrames(t *testing.T) []byte {
	t.Helper()
	return append(logFrame(t, logBody(1, "line_name", 1)), logFrame(t, logBody(2, "line_name", 1))...)
}

func TestOpen_IncompletableHeaderIsCorrupt(t *testing.T) {
	s := logRepo(t, osFS{})
	data := append(twoLogFrames(t), frameHex(t, "46564c31000000")...)
	injectLog(t, s, data)
	if err := s.SetLimits(context.Background(), Limits{Quota: 100, MaxBlob: 100}); !errors.Is(err, ErrCorruptLog) {
		t.Errorf("write with incompletable header: got %v, want ErrCorruptLog", err)
	}
	if r, err := reopenLog(t, s); r != nil || !errors.Is(err, ErrCorruptLog) {
		t.Errorf("Open with incompletable header: handle=%t, error=%v; want ErrCorruptLog", r != nil, err)
	}
	if got := logBytes(t, s); !bytes.Equal(got, data) {
		t.Fatalf("corrupt log changed: got %d bytes, want %d unmodified bytes", len(got), len(data))
	}
	t.Logf("Open and project writes rejected the impossible length prefix; all %d bytes preserved", len(data))
}

func TestOpen_StaleCRCWithMissingSealIsTorn(t *testing.T) {
	for _, sealed := range []bool{false, true} {
		name := "unsealed-repairs"
		if sealed {
			name = "sealed-is-corrupt"
		}
		t.Run(name, func(t *testing.T) {
			s := logRepo(t, osFS{})
			prefix := append(frames(t, firstNode(t, s)), logFrame(t, logBody(2, "line_name", 1))...)
			body := logBody(3, "line_name", 1)
			// Retain the CRC for "next" while altering the body to "Next".
			tail := logFrame(t, body)
			tail[len(tail)-len(body)-1+bytes.Index(body, []byte("next"))] = 'N'
			if !sealed {
				tail = tail[:len(tail)-1]
			}
			data := append(bytes.Clone(prefix), tail...)
			injectLog(t, s, data)
			r, err := reopenLog(t, s)
			want := prefix
			if sealed {
				if r != nil || !errors.Is(err, ErrCorruptLog) {
					t.Fatalf("sealed frame: handle=%t, error=%v; want ErrCorruptLog", r != nil, err)
				}
				want = data
			} else if err != nil {
				t.Fatalf("unsealed frame: Open should repair the tail: %v", err)
			}
			if got := logBytes(t, s); !bytes.Equal(got, want) {
				t.Fatalf("log after Open: got %d bytes, want %d exact bytes", len(got), len(want))
			}
			t.Logf("Open left %d of %d bytes", len(want), len(data))
		})
	}
}

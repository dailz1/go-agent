//go:build linux

package fileversion

import (
	"syscall"
	"testing"
)

func TestLog_PreallocatesOnCreate(t *testing.T) {
	s := logRepo(t, osFS{})
	st, err := s.logFile.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() != 0 || st.Sys().(*syscall.Stat_t).Blocks*512 < 1<<20 {
		t.Fatalf("log size=%d, allocated blocks=%d", st.Size(), st.Sys().(*syscall.Stat_t).Blocks)
	}
}

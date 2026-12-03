//go:build linux && integration

package codemode

import "testing"

func TestSubprocessAutoRefreshTriggers(t *testing.T) {
	ex, err := NewSubprocessExecutor(SubprocessConfig{BinaryPath: childBin, CgroupRoot: cgroupRoot(t)})
	if err != nil {
		t.Fatal(err)
	}
	testAutoRefreshTriggers(t, ex)
}

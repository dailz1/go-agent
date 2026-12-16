package host

import (
	"testing"

	"github.com/dailz1/go-agent/fileversion"
)

// TestTargetModeOfACreationIsNeverZero: the expected state of a creation
// row is the absent entry, whose mode is zero, so the written file took
// mode 0 and could not be opened before its mode was changed. The mode
// comes from the wanted state when the plan names one, otherwise from the
// regular-file default for a creation and from the mode the file already
// has for a replacement.
func TestTargetModeOfACreationIsNeverZero(t *testing.T) {
	absent := fileversion.FileState{Type: "absent"}
	present := fileversion.FileState{Type: "regular", Size: 3, Mode: 0o600}
	wanted := fileversion.FileState{Type: "regular", Size: 4, Mode: 0o750}
	cases := []struct {
		name   string
		row    fileversion.PlanRow
		action string
		want   uint32
	}{
		{"create without a wanted state", fileversion.PlanRow{ExpectedF: absent}, "create", 0o644},
		{"create with a wanted state", fileversion.PlanRow{ExpectedF: absent, DesiredF: &wanted}, "create", 0o750},
		{"create with a wanted state of mode zero", fileversion.PlanRow{ExpectedF: absent, DesiredF: &fileversion.FileState{Type: "regular"}}, "create", 0o644},
		{"replace keeps the mode the file has", fileversion.PlanRow{ExpectedF: present}, "replace", 0o600},
		{"replace with a wanted state", fileversion.PlanRow{ExpectedF: present, DesiredF: &wanted}, "replace", 0o750},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := targetMode(tc.row, tc.action); got != tc.want {
				t.Errorf("targetMode = %o, want %o", got, tc.want)
			}
		})
	}
}

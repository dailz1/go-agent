package host

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/tool"
)

func TestIssue48PreparedSwitchIsNotWithdrawn(t *testing.T) {
	for _, mode := range []string{"apply", "commit"} {
		t.Run(mode, func(t *testing.T) {
			f := newControlFixture(t, switchProvider(`{"mode":"switch","node":"1"}`), nil,
				func(tool.ToolInfo, json.RawMessage) bool { return true })
			run := f.startModelRun(t, "req-issue48-"+mode)
			withdrawn := false
			t.Cleanup(swapSeam(&cancelBranch, func(context.Context, *fileversion.Workspace, fileversion.BranchCancel) (fileversion.RecordRef, error) {
				withdrawn = true
				return fileversion.RecordRef{}, fileversion.ErrRecoveryRequired
			}))
			prepared := fileversion.SwitchApplyOutcome{
				Prepared:    true,
				PreparedRef: fileversion.RecordRef{Seq: 1, Op: "op:switch:prepare", Step: "restore_prepared"},
			}
			t.Cleanup(swapSeam(&applySwitch, func(context.Context, *fileversion.Seat, fileversion.SwitchApplyRequest) (fileversion.SwitchApplyOutcome, error) {
				if mode == "apply" {
					return prepared, fileversion.ErrWriteConflict
				}
				return prepared, nil
			}))
			t.Cleanup(swapSeam(&commitSwitch, func(context.Context, *fileversion.Seat, fileversion.SwitchCommitRequest) (fileversion.SwitchCommitResult, error) {
				return fileversion.SwitchCommitResult{}, fileversion.ErrWriteConflict
			}))
			_, err := run.Run(t.Context())
			if !errors.Is(err, fileversion.ErrRecoveryRequired) {
				t.Fatalf("the run answered %v, want the pending work of the prepared switch", err)
			}
			if withdrawn {
				t.Fatal("the prepared switch was withdrawn")
			}
		})
	}
}

func TestIssue48RecoveryRefusalIsHard(t *testing.T) {
	soft := []error{fileversion.ErrInvalid, fileversion.ErrNotFound, fileversion.ErrLineAdvanced, fileversion.ErrApprovalStale, fileversion.ErrLineNameTaken}
	hard := []error{fileversion.ErrRecoveryRequired, fileversion.ErrSavePending, fileversion.ErrPendingWork, fileversion.ErrBranchCancelled, fileversion.ErrStopPending}
	for _, s := range soft {
		if !softSwitchRefusal(s) {
			t.Fatalf("%v is not a soft refusal", s)
		}
		for _, h := range hard {
			if softSwitchRefusal(h) {
				t.Fatalf("%v is a soft refusal", h)
			}
			if softSwitchRefusal(errors.Join(s, h)) {
				t.Fatalf("the joined %v and %v is a soft refusal", s, h)
			}
		}
	}
}

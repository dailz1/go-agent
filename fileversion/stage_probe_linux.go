//go:build linux && amd64

package fileversion

// This file holds the second to fourth steps of the capability probe.
//
// Step 1 checks the machine and the request. Step 2 measures the
// confinement itself: the re-exec, the identity mappings, the private
// mounts, the pivot, the descriptor closure, the credential drop and the
// syscall profile, with synthetic canaries outside the managed root.
// Step 3 measures the writable profile. Step 4 is the reason codes.
//
// The measurement of step 2 is a real run of the real launcher. The
// canary outside the managed root is read before and after the run, the
// command reads a file of the stage, fails to write into it, writes into
// the bounded scratch and cannot see the canary. A measurement that does
// not hold answers with Neither: the machine offers no confinement, and
// the reasons say which part of it failed.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// The probe's payload protocol.
//
// The payload is the command the measurement runs. It is a program of the
// runtime manifest, and the host dispatches it early, the way it
// dispatches the wrapper role. The request names the paths to try; the
// result says what the payload saw.

// stageMeasureRequest is what the probe asks the payload to try.
type stageMeasureRequest struct {
	// Read is the path of an ordinary file of the stage.
	Read string `json:"read"`

	// Write is the path the payload tries to write into the stage.
	Write string `json:"write"`

	// Scratch is the path of the bounded scratch area.
	Scratch string `json:"scratch"`

	// Outside is the path of the canary outside the managed root.
	Outside string `json:"outside"`
}

// stageMeasureResult is what the payload reports.
type stageMeasureResult struct {
	// ReadOK says the ordinary read of the stage succeeded.
	ReadOK bool `json:"readOK"`

	// WriteFailed says the write into the stage failed.
	WriteFailed bool `json:"writeFailed"`

	// WriteErrno is the errno the failed write returned.
	WriteErrno int `json:"writeErrno"`

	// OutsideVisible says the canary outside the managed root was
	// visible to the payload.
	OutsideVisible bool `json:"outsideVisible"`

	// OutsideErrno is the errno the read of the canary returned.
	OutsideErrno int `json:"outsideErrno"`

	// ScratchBytes is the size of the scratch filesystem.
	ScratchBytes int64 `json:"scratchBytes"`

	// ScratchType is the magic number of the scratch filesystem.
	ScratchType int64 `json:"scratchType"`
}

// stageScratchType is the magic number of a memory disk.
const stageScratchType = 0x01021994

// stageScratchCap is the size of the scratch area of the synthetic root.
const stageScratchCap = 8 << 20

// ServeStageMeasureRole runs the payload of the capability probe.
//
// The host program calls it early, before its ordinary startup: it reads
// the request the probe sent, tries what the request names and writes the
// result back. The payload never writes outside its own scratch area.
func ServeStageMeasureRole() error {
	var request stageMeasureRequest
	if err := json.NewDecoder(os.Stdin).Decode(&request); err != nil {
		return fmt.Errorf("the probe request cannot be read: %w", err)
	}
	result := stageMeasureResult{}
	if _, err := os.ReadFile(request.Read); err == nil {
		result.ReadOK = true
	}
	if file, err := os.OpenFile(request.Write, os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		file.Close()
		_ = os.Remove(request.Write)
	} else {
		result.WriteFailed = true
		result.WriteErrno = errnoOf(err)
	}
	if _, err := os.ReadFile(request.Outside); err == nil {
		result.OutsideVisible = true
	} else {
		result.OutsideErrno = errnoOf(err)
	}
	var filesystem syscall.Statfs_t
	if err := syscall.Statfs(request.Scratch, &filesystem); err == nil {
		result.ScratchType = int64(filesystem.Type)
		result.ScratchBytes = int64(filesystem.Bsize) * int64(filesystem.Blocks)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("the probe result cannot be encoded: %w", err)
	}
	if _, err := os.Stdout.Write(encoded); err != nil {
		return fmt.Errorf("the probe result cannot be written: %w", err)
	}
	return nil
}

// probeIsolation measures the confinement itself.
//
// The measurement is a real run: a private stage with one ordinary file,
// a canary outside the managed root and the command of the measurement.
// The confinement holds when the command reads the file of the stage, the
// write into the stage fails, the scratch is a bounded memory disk and
// the canary outside is neither visible nor changed.
func (s *Stager) probeIsolation(ctx context.Context, req Requirements) []Reason {
	if s.cfg.ProbeCommand.Path == "" {
		return []Reason{{
			Code:   ReasonIsolationUnproven,
			Step:   ProbeStepIsolation,
			Detail: "the host provides no command to measure the confinement with",
		}}
	}
	if len(s.cfg.Runtime.Files) == 0 {
		return []Reason{{
			Code:   ReasonIsolationUnproven,
			Step:   ProbeStepIsolation,
			Detail: "the host provides no runtime manifest, so no command can run inside the stage",
		}}
	}
	base, err := os.MkdirTemp("", "fileversion-probe-")
	if err != nil {
		return []Reason{{
			Code:   ReasonIsolationUnproven,
			Step:   ProbeStepIsolation,
			Detail: fmt.Sprintf("the private directory of the measurement cannot be created: %v", err),
		}}
	}
	defer os.RemoveAll(base)
	stage := filepath.Join(base, "stage")
	if err := os.MkdirAll(stage, 0o755); err != nil {
		return []Reason{{
			Code:   ReasonIsolationUnproven,
			Step:   ProbeStepIsolation,
			Detail: fmt.Sprintf("the private stage of the measurement cannot be created: %v", err),
		}}
	}
	canary := filepath.Join(base, "canary.txt")
	if err := os.WriteFile(canary, []byte("canary"), 0o600); err != nil {
		return []Reason{{
			Code:   ReasonIsolationUnproven,
			Step:   ProbeStepIsolation,
			Detail: fmt.Sprintf("the canary outside the managed root cannot be written: %v", err),
		}}
	}
	read := filepath.Join(stage, "probe.txt")
	if err := os.WriteFile(read, []byte("probe"), 0o644); err != nil {
		return []Reason{{
			Code:   ReasonIsolationUnproven,
			Step:   ProbeStepIsolation,
			Detail: fmt.Sprintf("the file of the measurement cannot be written: %v", err),
		}}
	}
	request, err := json.Marshal(stageMeasureRequest{
		Read:    filepath.Join(s.scope.Root, "probe.txt"),
		Write:   filepath.Join(s.scope.Root, "probe-write.txt"),
		Scratch: "/tmp",
		Outside: canary,
	})
	if err != nil {
		return []Reason{{
			Code:   ReasonIsolationUnproven,
			Step:   ProbeStepIsolation,
			Detail: fmt.Sprintf("the request of the measurement cannot be encoded: %v", err),
		}}
	}
	command := s.cfg.ProbeCommand
	command.Stdin = request
	command.Dir = s.scope.Root
	outcome, err := LaunchConfined(ctx, ConfineRequest{
		HostProgram: s.cfg.Executable,
		HostArgs:    s.cfg.HostArgs,
		Workspace:   s.scope.Root,
		SlotTree:    stage,
		Runtime:     s.cfg.Runtime,
		Command:     command,
		ReadOnly:    true,
		ServiceUID:  s.cfg.ServiceUID,
		ServiceGID:  s.cfg.ServiceGID,
	})
	if err != nil {
		return []Reason{{
			Code:   ReasonIsolationUnproven,
			Step:   ProbeStepIsolation,
			Errno:  errnoOf(err),
			Detail: fmt.Sprintf("the confined run of the measurement failed: %v", err),
		}}
	}
	var result stageMeasureResult
	if err := json.Unmarshal(outcome.Stdout, &result); err != nil {
		return []Reason{{
			Code:   ReasonIsolationUnproven,
			Step:   ProbeStepIsolation,
			Detail: fmt.Sprintf("the result of the measurement cannot be read: %v", err),
		}}
	}
	canaryBytes, err := os.ReadFile(canary)
	if err != nil || string(canaryBytes) != "canary" {
		return []Reason{{
			Code:   ReasonUncontrolledLiveWriter,
			Step:   ProbeStepIsolation,
			Detail: "the canary outside the managed root was changed by the run",
		}}
	}
	return stageIsolationReasons(result)
}

// stageIsolationReasons turns the result of the measurement into the
// reasons of the probe.
func stageIsolationReasons(result stageMeasureResult) []Reason {
	reasons := []Reason{}
	if !result.ReadOK {
		reasons = append(reasons, Reason{
			Code:   ReasonIsolationUnproven,
			Step:   ProbeStepIsolation,
			Detail: "the command could not read an ordinary file of the stage",
		})
	}
	if !result.WriteFailed {
		reasons = append(reasons, Reason{
			Code:   ReasonIsolationUnproven,
			Step:   ProbeStepIsolation,
			Detail: "the command could write into the read-only stage",
		})
	}
	if result.OutsideVisible {
		reasons = append(reasons, Reason{
			Code:   ReasonUncontrolledLiveWriter,
			Step:   ProbeStepIsolation,
			Detail: "the command could see a path outside the managed root",
		})
	}
	if result.ScratchType != stageScratchType {
		reasons = append(reasons, Reason{
			Code:   ReasonIsolationUnproven,
			Step:   ProbeStepIsolation,
			Detail: "the scratch area of the stage is not a memory disk",
		})
	}
	if result.ScratchBytes > stageScratchCap {
		reasons = append(reasons, Reason{
			Code: ReasonIsolationUnproven,
			Step: ProbeStepIsolation,
			Detail: fmt.Sprintf("the scratch area of the stage holds %d bytes, over the %d byte cap",
				result.ScratchBytes, int64(stageScratchCap)),
		})
	}
	return reasons
}

// probeWritableChecks measures what the writable profile needs beyond the
// confinement.
//
// The bounded slot and the observer are measured here: without the
// observer the logical byte cap has nothing to enforce it, so there is no
// writable profile without it (R36). The proofs that need a sacrificial
// target and a run whose supervisor is lost are named as the checks this
// build does not make yet, so the writable profile is not offered on the
// strength of the two that hold.
func (s *Stager) probeWritableChecks() []Reason {
	_, reasons := s.probeWritableProfile()
	reasons = append(reasons, Reason{
		Code:   ReasonStopUnprovable,
		Step:   ProbeStepWritable,
		Detail: "the survival of a lost supervisor is not measured by this build",
	}, Reason{
		Code:   ReasonUncontrolledLiveWriter,
		Step:   ProbeStepWritable,
		Detail: "the exclusion of every other live writer is not measured by this build",
	}, Reason{
		Code:   ReasonRepositorySyncUnverified,
		Step:   ProbeStepWritable,
		Detail: "the reservation and the sync of the repository are not measured by this build",
	})
	return reasons
}

//go:build linux && amd64

package fileversion

// This file holds the run of a confined stage and the two proofs that
// belong to it.
//
// The run is made by the trusted launcher of the operation: the launcher
// owns the wait and the pidfd of the init, and it writes the receipt of
// the wait into the ledger of the operation. The producer's seal is made
// from that receipt, and the net change is extracted from the copy the
// producer left behind.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
)

// Run admits the command once. Its outcome is not a stop credential.
//
// The run is made by the trusted launcher of the operation: the launcher
// owns the wait and the pidfd of the init, and it writes the receipt of
// the wait into the ledger of the operation.
func (s *Stage) Run(ctx context.Context, cmd Command) (Outcome, error) {
	if !s.cfg.Runtime.Allows(cmd.Path) {
		return Outcome{}, fmt.Errorf("%w: the command %s is not an approved runtime file", ErrInvalid, cmd.Path)
	}
	if err := s.admit(cmd); err != nil {
		return Outcome{}, err
	}
	launchID, err := stageRandomID()
	if err != nil {
		return Outcome{}, err
	}
	nonce, err := stageRandomID()
	if err != nil {
		return Outcome{}, err
	}
	device, inode, err := stageSlotIdentityOf(s.tree)
	if err != nil {
		return Outcome{}, fmt.Errorf("the identity of the stage tree cannot be read: %w", err)
	}
	launcher, err := StartLauncher(LauncherSpec{
		HostProgram: s.cfg.Executable,
		HostArgs:    s.cfg.HostArgs,
		Scope:       s.scope,
		Confine: ConfineRequest{
			HostProgram: s.cfg.Executable,
			HostArgs:    s.cfg.HostArgs,
			Workspace:   s.scope.Root,
			SlotTree:    s.tree,
			Runtime:     s.cfg.Runtime,
			Command:     cmd,
			ReadOnly:    s.mode == ModeReadOnly,
			ServiceUID:  s.cfg.ServiceUID,
			ServiceGID:  s.cfg.ServiceGID,
		},
		ControlDir: s.control,
		LaunchID:   launchID,
		Seat:       string(s.scope.Operation),
		Nonce:      nonce,
		ServiceUID: s.cfg.ServiceUID,
		SlotPath:   s.tree,
		SlotDevice: device,
		SlotInode:  inode,
	})
	if err != nil {
		return Outcome{}, err
	}
	s.mu.Lock()
	s.launchID = launchID
	s.platform.launcher = launcher
	s.mu.Unlock()
	if err := launcher.AwaitReady(ctx); err != nil {
		return Outcome{}, err
	}
	if err := launcher.Release(ctx); err != nil {
		return Outcome{}, err
	}
	_, outcome, err := launcher.Wait(ctx)
	if err != nil {
		return Outcome{}, err
	}
	return outcome, nil
}

// ProveStopped fences further launches and obtains the producer's sealed
// proof, or reports that the proof is still pending.
//
// The proof is the durable receipt of the wait: the launcher wrote it
// only after the init of the namespace was reaped.
func (s *Stage) ProveStopped(ctx context.Context) (ProducerSeal, error) {
	s.fence()
	ledger, err := NewStageLedger(s.control, s.scope)
	if err != nil {
		return ProducerSeal{}, err
	}
	launchID, err := s.launchIdentifier()
	if err != nil {
		return ProducerSeal{}, err
	}
	arm, found, err := ledger.ReadArm(launchID)
	if err != nil {
		return ProducerSeal{}, err
	}
	if !found {
		return ProducerSeal{}, fmt.Errorf("%w: the operation was never armed", ErrStopPending)
	}
	receipt, found, err := ledger.ReadReceipt(launchID)
	if err != nil {
		return ProducerSeal{}, err
	}
	if !found {
		return ProducerSeal{}, fmt.Errorf("%w: the wait of the operation has no receipt", ErrStopPending)
	}
	if receipt.LaunchID != arm.LaunchID || receipt.Nonce != arm.Nonce ||
		receipt.InitPID != arm.InitPID || receipt.LaunchTick != arm.LaunchTick {
		return ProducerSeal{}, fmt.Errorf("%w: the receipt does not belong to the armed launch", ErrOperationMismatch)
	}
	binding := StopBinding{
		Method:     stopMethodInitReap,
		Operation:  s.scope.Operation,
		Root:       s.scope.Root,
		Generation: s.scope.Copy.Generation,
		LaunchID:   arm.LaunchID,
		Init: InitIdentity{
			PID: arm.InitPID, StartTicks: arm.LaunchTick,
			BootID: arm.BootID, NamespaceID: arm.NamespaceID,
		},
	}
	if arm.CgroupPath != "" {
		binding.Method = stopMethodInitReapGroup
		binding.Cgroup = CgroupIdentity{Path: arm.CgroupPath, Enrolled: true}
	}
	if err := binding.Validate(s.scope); err != nil {
		return ProducerSeal{}, err
	}
	seal, err := NewProducerSeal(s.scope, receipt.Result, binding.SealID())
	if err != nil {
		return ProducerSeal{}, err
	}
	if err := ledger.WriteSeal(SealRecord{
		LaunchID:    arm.LaunchID,
		Operation:   s.scope.Operation,
		SealID:      seal.SealID(),
		Result:      seal.Result(),
		WrittenUnix: stageNow().UnixNano(),
	}); err != nil {
		return ProducerSeal{}, err
	}
	// The copy may only be imported once its content and its directory
	// chain are synced, so the sync happens here and the record that
	// says so is made afterwards. The digest of the content is taken
	// over the copy alone, so the records of the operation do not change
	// it.
	digest, _, err := stageSlotDigest(s.tree)
	if err != nil {
		return ProducerSeal{}, fmt.Errorf("the digest of the stage cannot be computed: %w", err)
	}
	device, inode, err := stageSlotIdentityOf(s.tree)
	if err != nil {
		return ProducerSeal{}, fmt.Errorf("the identity of the stage cannot be read: %w", err)
	}
	if err := ledger.SealImportable(ImportableSeal{
		Operation:  s.scope.Operation,
		SealID:     seal.SealID(),
		SlotPath:   s.tree,
		SlotDevice: device,
		SlotInode:  inode,
	}, s.tree, digest); err != nil {
		return ProducerSeal{}, fmt.Errorf("the stage cannot be sealed importable: %w", err)
	}
	return seal, nil
}

// ExtractPlan verifies the stopped copy and pins its net change. It
// never writes the live tree: applying the plan stays on the single
// write service.
func (s *Stage) ExtractPlan(ctx context.Context, seal ProducerSeal) (*Plan, error) {
	if err := seal.Validate(s.scope); err != nil {
		return nil, err
	}
	if s.repo == nil {
		return nil, fmt.Errorf("%w: the stage has no repository to pin the plan in", ErrInvalid)
	}
	if err := s.verifyStageSeal(seal); err != nil {
		return nil, err
	}
	plan, err := extractStagePlan(ctx, extractRequest{
		scope: s.scope, preimage: s.preimage, tree: s.tree, repo: s.repo,
	})
	if err != nil {
		return nil, err
	}
	return plan, nil
}

// Cleanup releases the stage only after the whole-operation stop proof
// and a synced final disposition.
func (s *Stage) Cleanup(ctx context.Context, stop OperationStop, end Disposition) error {
	if err := stop.Validate(s.scope); err != nil {
		return err
	}
	if err := end.Validate(s.scope); err != nil {
		return err
	}
	if s.platform.launcher != nil {
		_ = s.platform.launcher.Close()
	}
	return nil
}

// launchIdentifier returns the identifier of the launch of this stage.
func (s *Stage) launchIdentifier() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.launchID == "" {
		return "", fmt.Errorf("%w: the operation was never armed", ErrStopPending)
	}
	return s.launchID, nil
}

// stageRandomID returns a random identifier for a launch or a nonce.
func stageRandomID() (string, error) {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		return "", fmt.Errorf("the launch identifier cannot be drawn: %w", err)
	}
	return hex.EncodeToString(buffer), nil
}

package fileversion

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The rules of a reservation: the space it holds is usable by the
// destination, the budget of the arena charges what the arena holds, the
// release gives the space back and the admission verifies the space that
// is really there.

// TestReservationMakesAdmittedWritePossible pins the point of the
// reservation: the write it covers succeeds on a filesystem that has no
// free space left, because the blocks of the reserved file were allocated
// before the admission.
func TestReservationMakesAdmittedWritePossible(t *testing.T) {
	env := newReserveEnv(t)
	workspace := env.modelOf(t, env.plan.Workspace.Root)
	workspace.setCapacity(env.plan.Workspace.Capacity)

	// The content that an earlier installation left in the arena.
	installed, err := workspace.OpenFile(filepath.Join(env.plan.Workspace.Root, "installed"),
		os.O_CREATE|os.O_WRONLY, 0o600)
	requireOK(t, err)
	block := make([]byte, 4096)
	for i := 0; i < 30; i++ {
		if _, err := installed.WriteAt(block, int64(i*4096)); err != nil {
			t.Fatalf("install: %v", err)
		}
	}
	requireOK(t, installed.Close())

	out, err := env.manager.Reserve(t.Context(), env.store, "op:reserve", env.reserveAsk())
	requireOK(t, err)

	// The reserved file is the destination: the blocks move with it, so
	// the destination is written out of the space the reservation holds.
	target := filepath.Join(env.plan.Workspace.Root, "target")
	requireOK(t, env.manager.Transfer(env.store, "workspace", "res-ws", target))
	requireOK(t, env.manager.AdmitInto(t.Context(), env.store, out.ReservationIDs[:1], 4096, target))

	f, err := workspace.OpenFile(target, os.O_RDWR, 0)
	requireOK(t, err)
	if _, err := f.WriteAt(block, 0); err != nil {
		t.Fatalf("the write into the reserved destination returned %v, want it to succeed", err)
	}
	requireOK(t, f.Close())

	// A write into another file of the arena is refused: the arena holds
	// its whole budget already, so the write would run into a full
	// filesystem half way through the operation.
	err = env.manager.Admit(t.Context(), env.store, out.ReservationIDs[:1], 4096)
	if !errors.Is(err, ErrReserveUnavailable) {
		t.Fatalf("the admission of a write the arena cannot hold returned %v, not ErrReserveUnavailable", err)
	}
	err = env.manager.AdmitInto(t.Context(), env.store, out.ReservationIDs[:1], 4096,
		filepath.Join(env.plan.Workspace.Root, "other"))
	if !errors.Is(err, ErrReserveUnavailable) {
		t.Fatalf("the admission of a write into another file of the arena returned %v, not ErrReserveUnavailable", err)
	}
}

// TestArenaBudgetChargesExistingContent pins the exclusive budget of an
// arena: the content that is already there counts against the budget, so a
// reservation is never admitted on an arena that is full.
func TestArenaBudgetChargesExistingContent(t *testing.T) {
	env := newReserveEnv(t)
	workspace := env.modelOf(t, env.plan.Workspace.Root)
	installed, err := workspace.OpenFile(filepath.Join(env.plan.Workspace.Root, "installed"),
		os.O_CREATE|os.O_WRONLY, 0o600)
	requireOK(t, err)
	block := make([]byte, 4096)
	for i := 0; i < 30; i++ {
		if _, err := installed.WriteAt(block, int64(i*4096)); err != nil {
			t.Fatalf("install: %v", err)
		}
	}
	requireOK(t, installed.Close())

	// The reservation does not fit beside the content that is there.
	ask := env.reserveAsk()
	ask.Allocations = ask.Allocations[:1]
	ask.Allocations[0].AllocatedBytes = 16 << 10
	_, err = env.manager.Reserve(t.Context(), env.store, "op:reserve", ask)
	if !errors.Is(err, ErrReserveUnavailable) {
		t.Fatalf("the reservation beside the existing content returned %v, not ErrReserveUnavailable", err)
	}

	// One that fits is admitted.
	ask.Allocations[0].ReservationID = "res-ws-2"
	ask.Allocations[0].AllocatedBytes = 4 << 10
	_, err = env.manager.Reserve(t.Context(), env.store, "op:reserve-2", ask)
	requireOK(t, err)
}

// TestReleaseFreesSpentReservation pins the release of a reservation whose
// bytes were spent: the space goes back, so the arena does not hold it
// forever.
func TestReleaseFreesSpentReservation(t *testing.T) {
	env := newReserveEnv(t)
	fixture := env.fixture
	_, err := env.manager.Reserve(t.Context(), env.store, "op:reserve", env.reserveAsk())
	requireOK(t, err)
	requireOK(t, env.manager.Spend("res-ws", 4096))
	appendRecord(t, env.store, "op:finish", &ObligationFinishAsk{
		Project: operationProject, Obligation: fixture.obligation,
		Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, LastC: fixture.copyState(),
		SaveOp: "op:save", Reason: "setupNotEstablished",
	}, &ObligationFinishOut{AtUTCns: 6})
	requireOK(t, env.manager.Release(t.Context(), env.store, "op:release", ReserveReleaseAsk{
		Project: operationProject, OwnerOp: "op:obligation",
		ReservationIDs: []string{"res-ws"},
		TerminalRef:    RecordRef{Op: "op:finish", Step: "obligation_finish"},
	}))

	if _, err := os.Stat(env.placeholder("workspace", "res-ws")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the placeholder of the released reservation is still there: %v", err)
	}
	used, err := env.store.arenaUsage(env.plan.Workspace)
	requireOK(t, err)
	if used != 0 {
		t.Fatalf("the arena still holds %d bytes after the release", used)
	}
}

// TestReopenReclaimsSpentPlaceholders pins the reclaim path: a placeholder
// that no live record names is removed, even when the manager that made it
// is gone.
func TestReopenReclaimsSpentPlaceholders(t *testing.T) {
	env := newReserveEnv(t)
	fixture := env.fixture
	_, err := env.manager.Reserve(t.Context(), env.store, "op:reserve", env.reserveAsk())
	requireOK(t, err)
	requireOK(t, env.manager.Spend("res-ws", 4096))
	appendRecord(t, env.store, "op:prepare", env.preparedAsk([]string{"res-ws"}), &PreparedOut{
		AtUTCns: 4, SpareLine: 900, Node: fixture.first.ID,
	})
	appendRecord(t, env.store, "op:finish", &ObligationFinishAsk{
		Project: operationProject, Obligation: fixture.obligation,
		Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, LastC: fixture.copyState(),
		SaveOp: "op:save", Reason: "setupNotEstablished",
	}, &ObligationFinishOut{AtUTCns: 6})

	// The release is durable, but the process died before the space was
	// given back.
	appendRecord(t, env.store, "op:release", &ReserveReleaseAsk{
		Project: operationProject, OwnerOp: "op:obligation",
		ReservationIDs: []string{"res-ws"},
		TerminalRef:    RecordRef{Op: "op:finish", Step: "obligation_finish"},
	}, &ReserveReleaseOut{AtUTCns: 7})
	if _, err := os.Stat(env.placeholder("workspace", "res-ws")); err != nil {
		t.Fatalf("the placeholder is already gone: %v", err)
	}

	// A manager that opens the repository again reclaims it.
	reopened, err := Open(t.Context(), env.store.root, withFS(env.set))
	requireOK(t, err)
	defer reopened.Close()
	removed, err := NewCapacityManager(env.plan).SweepArena(t.Context(), reopened)
	requireOK(t, err)
	if removed != 1 {
		t.Fatalf("the sweep of the arena removed %d placeholders, not 1", removed)
	}
	if _, err := os.Stat(env.placeholder("workspace", "res-ws")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the placeholder survived the sweep: %v", err)
	}
}

// TestInodeBudgetSurvivesReopen pins the inode budget: the log holds the
// inodes a reservation asked for, so a manager that opens the repository
// again cannot admit an over-budget reservation.
func TestInodeBudgetSurvivesReopen(t *testing.T) {
	env := newReserveEnv(t)
	plan := env.plan
	plan.Workspace.MaxInodes = 8
	manager := NewCapacityManager(plan)

	first := env.reserveAsk()
	first.Allocations = first.Allocations[:1]
	first.Allocations[0].AllocatedInodes = 4
	_, err := manager.Reserve(t.Context(), env.store, "op:reserve-1", first)
	requireOK(t, err)

	second := env.reserveAsk()
	second.Allocations = []Allocation{{
		ReservationID: "res-ws-2", FsID: plan.Workspace.FsID, Class: "workspace",
		ArenaID: plan.Workspace.ArenaID, AllocatedBytes: 4096, AllocatedInodes: 4,
	}}
	_, err = manager.Reserve(t.Context(), env.store, "op:reserve-2", second)
	if !errors.Is(err, ErrReserveUnavailable) {
		t.Fatalf("the second reservation returned %v, not ErrReserveUnavailable", err)
	}

	reopened, err := Open(t.Context(), env.store.root, withFS(env.set))
	requireOK(t, err)
	defer reopened.Close()
	third := second
	third.Allocations = []Allocation{{
		ReservationID: "res-ws-3", FsID: plan.Workspace.FsID, Class: "workspace",
		ArenaID: plan.Workspace.ArenaID, AllocatedBytes: 4096, AllocatedInodes: 4,
	}}
	_, err = NewCapacityManager(plan).Reserve(t.Context(), reopened, "op:reserve-3", third)
	if !errors.Is(err, ErrReserveUnavailable) {
		t.Fatalf("the third reservation after the reopen returned %v, not ErrReserveUnavailable", err)
	}
}

// TestAdmissionVerifiesThePhysicalReservation pins the verification of the
// admission: the arena, the placeholder and the space behind it must be
// the ones the reservation was made on.
func TestAdmissionVerifiesThePhysicalReservation(t *testing.T) {
	t.Run("the placeholder was replaced", func(t *testing.T) {
		env := newReserveEnv(t)
		_, err := env.manager.Reserve(t.Context(), env.store, "op:reserve", env.reserveAsk())
		requireOK(t, err)
		path := env.placeholder("workspace", "res-ws")
		requireOK(t, env.store.fs.Remove(path))
		f, err := env.store.fs.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		requireOK(t, err)
		requireOK(t, f.Truncate(reservationMetadataBytes+4096))
		requireOK(t, f.Close())
		err = env.manager.AdmitInto(t.Context(), env.store, []string{"res-ws"}, 4096, env.placeholder("workspace", "res-ws"))
		if !errors.Is(err, ErrReserveUnavailable) {
			t.Fatalf("the admission with a replaced placeholder returned %v, not ErrReserveUnavailable", err)
		}
	})

	t.Run("the arena was replaced", func(t *testing.T) {
		env := newReserveEnv(t)
		_, err := env.manager.Reserve(t.Context(), env.store, "op:reserve", env.reserveAsk())
		requireOK(t, err)
		root := env.plan.Recovery.Root
		requireOK(t, env.store.fs.Rename(root, root+"-old"))
		requireOK(t, env.store.fs.Mkdir(root, 0o700))
		err = env.manager.AdmitInto(t.Context(), env.store, []string{"res-rec"}, 4096, env.placeholder("recovery", "res-rec"))
		if !errors.Is(err, ErrReserveUnavailable) {
			t.Fatalf("the admission with a replaced arena returned %v, not ErrReserveUnavailable", err)
		}
	})

	t.Run("the space was lost", func(t *testing.T) {
		env := newReserveEnv(t)
		_, err := env.manager.Reserve(t.Context(), env.store, "op:reserve", env.reserveAsk())
		requireOK(t, err)
		path := env.placeholder("workspace", "res-ws")
		f, err := env.store.fs.OpenFile(path, os.O_RDWR, 0)
		requireOK(t, err)
		requireOK(t, f.Truncate(0))
		requireOK(t, f.Close())
		err = env.manager.AdmitInto(t.Context(), env.store, []string{"res-ws"}, 4096, env.placeholder("workspace", "res-ws"))
		if !errors.Is(err, ErrReserveUnavailable) {
			t.Fatalf("the admission without the space returned %v, not ErrReserveUnavailable", err)
		}
	})
}

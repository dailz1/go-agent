package fileversion

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// The reservation tests: the capacity an operation needs is allocated
// before it writes, the budget of the project is not spent twice, and the
// space goes back only after a durable terminal state.

// TestPhysicalENOSPCPreparedAloneHoldsAdmission pins the rule that decides
// a write: the space must be reserved on the real filesystem. A filesystem
// that is full refuses the write even when the only record that exists is
// the preparation.
func TestPhysicalENOSPCPreparedAloneHoldsAdmission(t *testing.T) {
	env := newReserveEnv(t)
	workspace := env.modelOf(t, env.plan.Workspace.Root)
	workspace.setCapacity(1 << 20)
	fillModel(t, workspace, env.plan.Workspace.Root, 1<<20)

	// The filesystem is full: a small write does not fit either.
	probe, err := workspace.OpenFile(filepath.Join(env.plan.Workspace.Root, "probe"),
		os.O_CREATE|os.O_WRONLY, 0o600)
	requireOK(t, err)
	if _, err := probe.WriteAt([]byte("x"), 0); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("the write on the full filesystem returned %v, not ENOSPC", err)
	}
	_ = probe.Close()

	// The preparation exists and names a reservation that was never made.
	fixture := env.fixture
	appendRecord(t, env.store, "op:prepare", fixture.preparedAsk(), &PreparedOut{
		AtUTCns: 4, SpareLine: 900, Node: fixture.first.ID,
	})

	// The admission of the write is refused.
	err = env.manager.AdmitInto(t.Context(), env.store, []string{"res-ws"}, 4096, env.placeholder("workspace", "res-ws"))
	t.Logf("the admission of the write with only the prepared record: %v", err)
	if !errors.Is(err, ErrReserveUnavailable) {
		t.Fatalf("the admission on the full filesystem returned %v, not ErrReserveUnavailable", err)
	}

	// A reservation cannot be made either: the arena cannot hold the bytes.
	_, err = env.manager.Reserve(t.Context(), env.store, "op:reserve", env.reserveAsk())
	t.Logf("the reservation on the full workspace filesystem: %v", err)
	if !errors.Is(err, ErrReserveUnavailable) {
		t.Fatalf("the reservation on the full filesystem returned %v, not ErrReserveUnavailable", err)
	}
}

// TestReservationNoDoubleSpend pins the budget: two operations cannot spend
// the same bytes of one arena, and the repository class cannot spend the
// quota of the store twice.
func TestReservationNoDoubleSpend(t *testing.T) {
	env := newReserveEnv(t)

	// The first operation takes the whole budget of the workspace arena.
	first := env.reserveAsk()
	first.Allocations = first.Allocations[:1]
	first.Allocations[0].AllocatedBytes = 64 << 10
	_, err := env.manager.Reserve(t.Context(), env.store, "op:reserve-1", first)
	requireOK(t, err)

	// The second operation wants the same bytes of the same arena.
	second := env.reserveAsk()
	second.Allocations = second.Allocations[:1]
	second.Allocations[0].ReservationID = "res-ws-2"
	second.Allocations[0].AllocatedBytes = 64 << 10
	_, err = env.manager.Reserve(t.Context(), env.store, "op:reserve-2", second)
	if !errors.Is(err, ErrReserveUnavailable) {
		t.Fatalf("the second reservation of the arena returned %v, not ErrReserveUnavailable", err)
	}

	// The repository class shares the quota of the store.
	repo := ReserveAsk{
		Project: operationProject, OwnerOp: "op:obligation", Copy: env.fixture.copyState(),
		Allocations: []Allocation{{
			ReservationID: "res-repo", FsID: env.plan.Repository.FsID, Class: "repository",
			ArenaID: env.plan.Repository.ArenaID, AllocatedBytes: 32 << 10, AllocatedInodes: 4,
		}},
	}
	_, err = env.manager.Reserve(t.Context(), env.store, "op:reserve-3", repo)
	requireOK(t, err)
	secondRepo := repo
	secondRepo.Allocations = []Allocation{{
		ReservationID: "res-repo-2", FsID: env.plan.Repository.FsID, Class: "repository",
		ArenaID: env.plan.Repository.ArenaID, AllocatedBytes: 32 << 10, AllocatedInodes: 4,
	}}
	_, err = env.manager.Reserve(t.Context(), env.store, "op:reserve-4", secondRepo)
	if !errors.Is(err, ErrReserveUnavailable) {
		t.Fatalf("the second reservation of the quota returned %v, not ErrReserveUnavailable", err)
	}
}

// TestReservationReleasedOnlyAfterTerminal pins the release: it needs a
// durable terminal state and the exclusion of the writers.
func TestReservationReleasedOnlyAfterTerminal(t *testing.T) {
	env := newReserveEnv(t)
	fixture := env.fixture
	_, err := env.manager.Reserve(t.Context(), env.store, "op:reserve", env.reserveAsk())
	requireOK(t, err)

	// The preparation holds the reservation.
	appendRecord(t, env.store, "op:prepare", env.preparedAsk([]string{"res-ws"}), &PreparedOut{
		AtUTCns: 4, SpareLine: 900, Node: fixture.first.ID,
	})
	release := ReserveReleaseAsk{
		Project: operationProject, OwnerOp: "op:obligation",
		ReservationIDs: []string{"res-ws"},
		TerminalRef:    RecordRef{Op: "op:finish", Step: "obligation_finish"},
	}

	// The terminal state is not durable yet.
	err = env.manager.Release(t.Context(), env.store, "op:release", release)
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("the release without a terminal state returned %v, not ErrInvalid", err)
	}

	// A durable terminal state that does not end the preparation leaves the
	// writers of the reservation in place.
	fixture.switchRequest(t, "op:switch", fixture.first.ID)
	appendRecord(t, env.store, "op:cancel", &OperationCancelAsk{
		Project: operationProject, OwnerRef: holderRef(t, env.store, "op:switch", "switch_request"),
		DecisionID: "decision-1", Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1},
		Reason: "the switch is abandoned",
	}, &OperationCancelOut{AtUTCns: 5})
	release.TerminalRef = RecordRef{Op: "op:cancel", Step: "operation_cancel"}
	err = env.manager.Release(t.Context(), env.store, "op:release", release)
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("the release while the writers are not excluded returned %v, not ErrInvalid", err)
	}

	// The obligation ends: the preparation is released and the writers are
	// excluded.
	appendRecord(t, env.store, "op:finish", &ObligationFinishAsk{
		Project: operationProject, Obligation: fixture.obligation,
		Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, LastC: fixture.copyState(),
		SaveOp: "op:save", Reason: "setupNotEstablished",
	}, &ObligationFinishOut{AtUTCns: 6})
	release.TerminalRef = RecordRef{Op: "op:finish", Step: "obligation_finish"}
	requireOK(t, env.manager.Release(t.Context(), env.store, "op:release", release))

	// The space is back and the reservation is no longer live.
	if _, err := os.Stat(env.placeholder("workspace", "res-ws")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the placeholder of the released reservation is still there: %v", err)
	}
	err = env.manager.AdmitInto(t.Context(), env.store, []string{"res-ws"}, 4096, env.placeholder("workspace", "res-ws"))
	if !errors.Is(err, ErrReserveUnavailable) {
		t.Fatalf("the admission after the release returned %v, not ErrReserveUnavailable", err)
	}
}

// TestReservationPlaceholderIsRoot pins the placeholder: a live reservation
// is a retention root, so neither the sweep of the store nor the sweep of
// the arena may take it away.
func TestReservationPlaceholderIsRoot(t *testing.T) {
	env := newReserveEnv(t)
	_, err := env.manager.Reserve(t.Context(), env.store, "op:reserve", env.reserveAsk())
	requireOK(t, err)

	// The sweep of the store leaves the placeholder alone.
	_, err = env.store.Sweep(t.Context())
	requireOK(t, err)
	if _, err := os.Stat(env.placeholder("workspace", "res-ws")); err != nil {
		t.Fatalf("the sweep of the store took the placeholder: %v", err)
	}

	// The sweep of the arena keeps it too.
	removed, err := env.manager.SweepArena(t.Context(), env.store)
	requireOK(t, err)
	if removed != 0 {
		t.Fatalf("the sweep of the arena removed %d placeholders of live reservations", removed)
	}
	if _, err := os.Stat(env.placeholder("workspace", "res-ws")); err != nil {
		t.Fatalf("the sweep of the arena took the placeholder: %v", err)
	}

	// The space is still there, so the admission passes.
	requireOK(t, env.manager.AdmitInto(t.Context(), env.store, []string{"res-ws"}, 4096, env.placeholder("workspace", "res-ws")))
}

// TestRefuseWritingClassWithoutEnforcedBounds pins the refusal of a class
// the host cannot serve: the store says so instead of letting the write
// through.
func TestRefuseWritingClassWithoutEnforcedBounds(t *testing.T) {
	env := newReserveEnv(t)
	before := len(logBytes(t, env.store))

	// The host cannot enforce the bounds of the staging area.
	plan := env.plan
	plan.Stage.Enforce = false
	_, err := NewCapacityManager(plan).Reserve(t.Context(), env.store, "op:reserve", env.reserveAsk())
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("the reservation without enforced bounds returned %v, not ErrUnsupported", err)
	}

	// The host cannot protect the recovery space.
	plan = env.plan
	plan.Recovery.Protect = false
	_, err = NewCapacityManager(plan).Reserve(t.Context(), env.store, "op:reserve", env.reserveAsk())
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("the reservation without a protected recovery space returned %v, not ErrUnsupported", err)
	}

	// The host declares no arena for the workspace at all.
	plan = env.plan
	plan.Workspace = CapacityArena{}
	_, err = NewCapacityManager(plan).Reserve(t.Context(), env.store, "op:reserve", env.reserveAsk())
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("the reservation without an arena returned %v, not ErrUnsupported", err)
	}

	// None of the refusals wrote to the log.
	if after := len(logBytes(t, env.store)); after != before {
		t.Fatalf("the refused reservations wrote %d bytes to the log", after-before)
	}
}

// TestReservationSpentBytesAreNotCountedTwice pins the deduction: the bytes
// that are on their way to their target leave the outstanding amount, so the
// project is not charged for them twice.
func TestReservationSpentBytesAreNotCountedTwice(t *testing.T) {
	env := newReserveEnv(t)
	out, err := env.manager.Reserve(t.Context(), env.store, "op:reserve", env.reserveAsk())
	requireOK(t, err)

	// The workspace reservation is on its way to its target.
	requireOK(t, env.manager.Spend("res-ws", 4096))
	err = env.manager.AdmitInto(t.Context(), env.store, []string{"res-ws"}, 4096, env.placeholder("workspace", "res-ws"))
	if !errors.Is(err, ErrReserveUnavailable) {
		t.Fatalf("the admission of a spent reservation returned %v, not ErrReserveUnavailable", err)
	}

	// The other classes still cover their bytes.
	requireOK(t, env.manager.AdmitInto(t.Context(), env.store, out.ReservationIDs[1:], 4096, env.placeholder("stage", "res-stage")))
}

// TestReserveWorkspaceStageRecoveryBeforeAdmission is the happy path: a
// known target takes the workspace, the stage and the recovery space
// before it is admitted, and the space goes back when the capture ends.
func TestReserveWorkspaceStageRecoveryBeforeAdmission(t *testing.T) {
	env := newReserveEnv(t)
	fixture := env.fixture
	out, err := env.manager.Reserve(t.Context(), env.store, "op:reserve", env.reserveAsk())
	requireOK(t, err)
	if len(out.ReservationIDs) != 3 {
		t.Fatalf("the reservation names %d IDs, not 3", len(out.ReservationIDs))
	}

	// The three classes hold their placeholders.
	for class, id := range map[string]string{
		"workspace": "res-ws", "stage": "res-stage", "recovery": "res-rec",
	} {
		if _, err := os.Stat(env.placeholder(class, id)); err != nil {
			t.Fatalf("the placeholder of %s is missing: %v", id, err)
		}
	}

	// A retry of the same reservation returns the original result and
	// reserves nothing a second time.
	again, err := env.manager.Reserve(t.Context(), env.store, "op:reserve", env.reserveAsk())
	requireOK(t, err)
	if len(again.ReservationIDs) != len(out.ReservationIDs) {
		t.Fatalf("the retry returned %d IDs, not %d", len(again.ReservationIDs), len(out.ReservationIDs))
	}

	// The admission of the capture passes.
	requireOK(t, env.manager.AdmitInto(t.Context(), env.store, out.ReservationIDs, 4096, env.placeholder("workspace", "res-ws")))

	// The reservation is durable: a reopened store holds it.
	reopened, err := Open(t.Context(), env.store.root, withFS(env.set))
	requireOK(t, err)
	defer reopened.Close()
	var live []string
	requireOK(t, reopened.withReadIndex(t.Context(), func(idx *index) error {
		for id, state := range idx.ext.reservations {
			if !state.Released {
				live = append(live, id)
			}
		}
		return nil
	}))
	if len(live) != 3 {
		t.Fatalf("the reopened store holds %d reservations, not 3", len(live))
	}

	// The capture ends and the space goes back.
	appendRecord(t, env.store, "op:finish", &ObligationFinishAsk{
		Project: operationProject, Obligation: fixture.obligation,
		Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, LastC: fixture.copyState(),
		SaveOp: "op:save", Reason: "setupNotEstablished",
	}, &ObligationFinishOut{AtUTCns: 6})
	requireOK(t, env.manager.Release(t.Context(), env.store, "op:release", ReserveReleaseAsk{
		Project: operationProject, OwnerOp: "op:obligation",
		ReservationIDs: out.ReservationIDs,
		TerminalRef:    RecordRef{Op: "op:finish", Step: "obligation_finish"},
	}))
	for class, id := range map[string]string{
		"workspace": "res-ws", "stage": "res-stage", "recovery": "res-rec",
	} {
		if _, err := os.Stat(env.placeholder(class, id)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the placeholder of %s survived the release: %v", id, err)
		}
	}
}

package fileversion

// The ordered startup of a workspace session.
//
// Every entry point takes the locks in the same order: the root registry
// lock, the copy locks in sorted copy order and the project lock. The
// session store's process ownership is held before any of them, so a
// second host never reaches the locks of a store this process owns.
//
// The startup itself runs under the project lock: the registered physical
// root is verified and occupied there, the storage core takes over and the
// ledger is folded in log order. The recovery of the pending file
// operations belongs to the recovery lane; this call reports the pending
// work and refuses to go on while it is outstanding, so a caller never
// builds an agent over an operation that was not recovered.

import (
	"context"
	"fmt"
	"slices"
)

// StartupReport is what the ordered startup found.
type StartupReport struct {
	// Registration is the durable identity of the physical root.
	Registration Registration

	// Copies are the copies of the registered root, in sorted order.
	Copies []string

	// Ledger is the folded state of the project ledger.
	Ledger LedgerState
}

// StartSession performs the ordered startup of one workspace session.
//
// The locks are held for the whole sequence: the root registry lock, the
// copy locks in sorted copy order and the project lock. Under the project
// lock the registered physical root is verified and occupied, the storage
// core takes over and the ledger is folded in log order.
//
// While the ledger holds pending work or an open obligation this call
// refuses with ErrRecoveryRequired. The older pending file operations are
// recovered first, and only a caller that gets the report back may build
// an agent.
func (w *Workspace) StartSession(ctx context.Context) (StartupReport, error) {
	release, err := w.startupLocks(ctx)
	if err != nil {
		return StartupReport{}, err
	}
	defer release()

	releaseProject, err := w.acquireProject(ctx)
	if err != nil {
		return StartupReport{}, err
	}
	defer releaseProject()

	if err := w.occupyRoot(ctx); err != nil {
		return StartupReport{}, err
	}
	ledger, err := w.readLedgerLocked()
	if err != nil {
		return StartupReport{}, err
	}
	if len(ledger.Pending) > 0 || len(ledger.Obligations) > 0 {
		return StartupReport{}, fmt.Errorf("fileversion: the project %q holds %d pending operations and %d open obligations: %w",
			w.project, len(ledger.Pending), len(ledger.Obligations), ErrRecoveryRequired)
	}
	return StartupReport{
		Registration: w.registration,
		Copies:       slices.Clone(w.copies),
		Ledger:       ledger,
	}, nil
}

// RegisterControlProject registers the one control project of the session
// store and the thread of this workspace.
//
// A session store and a thread have exactly one control project, and a
// project controls exactly one session store and thread. The check runs
// under the registry lock, so two hosts cannot both claim the pair.
func (w *Workspace) RegisterControlProject(ctx context.Context) error {
	return w.registry.RegisterControlProject(ctx, w.thread.StoreNamespace, w.thread.ThreadID, w.project)
}

// ReadLedger reads the folded state of the project ledger.
//
// The storage core takes over and the records are folded in log order
// under the project lock.
func (w *Workspace) ReadLedger(ctx context.Context) (LedgerState, error) {
	var out LedgerState
	err := w.withProject(ctx, func(idx *index) error {
		out = ledgerStateOf(idx, w.project)
		return nil
	})
	if err != nil {
		return LedgerState{}, err
	}
	return out, nil
}

// readLedgerLocked reads the folded ledger. The caller holds the project
// lock: the storage core takes over and the records are folded in log
// order here.
func (w *Workspace) readLedgerLocked() (LedgerState, error) {
	if err := w.store.refresh(); err != nil {
		return LedgerState{}, err
	}
	return ledgerStateOf(w.store.idx, w.project), nil
}

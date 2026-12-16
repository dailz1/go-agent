package fileversion

import "context"

// The facts of a switch the host reads from this package.
//
// The consent of a switch names the digest of the selection the plan was
// made for, and the approval of the application compares the two. The
// digest is over the canonical encoding of the selection, which is the
// encoding of this package; the host that mints a consent for a model or
// for the owner reads it from here. Whether a switch commit moved the
// copy of a duty is a fact of the ledger as well: the run whose reply
// switched closes its duty with the switch frame and never with a
// savepoint, and it asks the ledger before it decides.

// SelectionDigest returns the digest of a selection: the value a consent
// carries in its SelectionDigest field for a plan made with that
// selection.
func SelectionDigest(selection Selection) (string, error) {
	return switchSelectionDigest(selection)
}

// DutySwitched reports whether a switch commit moved the copy of the
// duty. A duty that is not open reports false and no error.
func (w *Workspace) DutySwitched(ctx context.Context, obligation ObligationID) (bool, error) {
	var switched bool
	err := w.store.withReadIndex(ctx, func(idx *index) error {
		duty, ok := idx.ext.obligations[string(obligation)]
		switched = ok && duty.Switched
		return nil
	})
	return switched, err
}

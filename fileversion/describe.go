package fileversion

import (
	"context"
	"fmt"
	"unicode/utf8"
)

// maxDescriptionCodePoints caps one description revision. The cap counts
// code points, not bytes, so a multi-byte character costs one.
const maxDescriptionCodePoints = 256

// Describe records one description revision on a node.
//
// The call is one lock-held transaction of the storage core: it compares
// the receipt table, checks that the node is alive and that the text
// fits the cap, appends one describe record, syncs the log and installs
// the revision in the index.
//
// The effective description of a node is the fold's rule: the newest user
// revision wins over every automatic one, and an automatic revision only
// replaces another automatic one.
func (w *Workspace) Describe(ctx context.Context, op OperationID, node NodeID, by DescBy, text string) error {
	return w.store.Describe(ctx, string(op), node, by, text)
}

// Describe records one description revision on a node.
//
// The call is one lock-held transaction: it compares the receipt table,
// checks that the node is alive and that the text fits the cap, appends one
// describe record, syncs the log and installs the revision in the index.
//
// The effective description of a node is the fold's rule, not this call's:
// the newest user revision wins over every automatic one, and an automatic
// revision only replaces another automatic one.
//
// A retry under the same op succeeds without appending a second record:
// the receipt comparison comes before the existence check.
func (s *Store) Describe(ctx context.Context, op string, node NodeID, by DescBy, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !validOp(op) {
		return fmt.Errorf("fileversion: invalid operation ID %q: %w", op, ErrInvalid)
	}
	// The text is checked for UTF-8 before the ask is encoded, because text
	// that is not valid UTF-8 cannot be written as canonical JSON, and the
	// caller must see ErrInvalid rather than a codec error.
	if !utf8.ValidString(text) {
		return fmt.Errorf("fileversion: description is not valid UTF-8: %w", ErrInvalid)
	}
	author, err := descAuthor(by)
	if err != nil {
		return err
	}
	ask, err := encodeCanonical(describeAsk{Node: node, By: author, Text: text})
	if err != nil {
		return err
	}
	return s.withProject(ctx, func() error {
		found, err := s.idx.lookupReceipt(op, stepCommit, kindDescribe, ask)
		if err != nil {
			return err
		}
		if found.seq != 0 {
			return nil
		}
		if !s.idx.alive(node) {
			return fmt.Errorf("fileversion: node %v: %w", node, ErrNotFound)
		}
		if count := utf8.RuneCountInString(text); count > maxDescriptionCodePoints {
			return fmt.Errorf("fileversion: description of %d code points: %w", count, ErrDescriptionTooLong)
		}
		return s.appendSimple(op, kindDescribe, ask)
	})
}

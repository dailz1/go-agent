package fileversion

import (
	"context"
	"encoding/json"
	"fmt"
	"unicode/utf8"
)

// RenameLine gives one line a new name.
//
// The call is one lock-held transaction: it compares the receipt table,
// checks that the line exists and that the name is free, appends one
// line_name record, syncs the log and installs the change in the index.
//
// A retry under the same op returns without appending a second record:
// the receipt comparison comes before the existence and the name checks.
func (s *Store) RenameLine(ctx context.Context, op string, line LineID, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !validOp(op) {
		return fmt.Errorf("fileversion: invalid operation ID %q: %w", op, ErrInvalid)
	}
	// The name is checked for UTF-8 before the ask is encoded, because a
	// name that is not valid UTF-8 cannot be written as canonical JSON.
	if !utf8.ValidString(name) {
		return fmt.Errorf("fileversion: invalid line name %q: %w", name, ErrInvalid)
	}
	ask, err := encodeCanonical(lineNameAsk{Line: line, Name: name})
	if err != nil {
		return err
	}
	return s.withProject(ctx, func() error {
		found, err := s.idx.lookupReceipt(op, stepCommit, kindLineName, ask)
		if err != nil {
			return err
		}
		if found.seq != 0 {
			return nil
		}
		if _, ok := s.idx.lines[line]; !ok {
			return fmt.Errorf("fileversion: line %v: %w", line, ErrNotFound)
		}
		if !validLineName(name) {
			return fmt.Errorf("fileversion: invalid line name %q: %w", name, ErrInvalid)
		}
		// A line may keep its own name; a name another line holds is
		// refused.
		if owner := s.idx.names[name]; owner != 0 && owner != line {
			return fmt.Errorf("fileversion: line name %q belongs to line %v: %w", name, owner, ErrLineNameTaken)
		}
		return s.appendSimple(op, kindLineName, ask)
	})
}

// appendSimple appends one record that publishes no objects. It runs under
// the project lock; the caller has already compared the receipt table and
// checked the preconditions.
func (s *Store) appendSimple(op, kind string, ask json.RawMessage) error {
	candidate := record{
		Seq: s.idx.seq + 1, Fmt: logFormat, Op: op, Step: stepCommit,
		Kind: kind, Ask: ask, Out: json.RawMessage("null"),
	}
	prepared, err := prepareRecord(candidate)
	if err != nil {
		return err
	}
	_, err = s.commitRecord(prepared, nil, nil)
	return err
}

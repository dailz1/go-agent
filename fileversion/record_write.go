package fileversion

// The write of one typed record under the lock the caller already holds.
//
// The lanes that write a record while they hold the project lock use this
// helper. It shares the storage core's frame, the canonical JSON and the
// log writer with every other typed record, so a record written by a lane
// and a record written by the public entry point are the same bytes.

import "fmt"

// appendRecord appends one typed record to the log and publishes nothing.
//
// The caller holds the project lock: the record is validated against the
// refreshed projection and its frame is appended under that lock. A record
// that roots an object must publish the object before the frame is
// appended, so this helper serves the records that root no object.
//
// A retry of the same (operation, kind) with the same canonical ask
// returns the original receipt instead of appending a second frame.
func (s *Store) appendRecord(op OperationID, kind string, ask RecordAsk, out RecordOut) error {
	if err := emptyAssignmentArrays(out); err != nil {
		return err
	}
	askBytes, err := encodeCanonical(ask)
	if err != nil {
		return fmt.Errorf("fileversion: encode the %s ask: %w", kind, err)
	}
	outBytes, err := encodeCanonical(out)
	if err != nil {
		return fmt.Errorf("fileversion: encode the %s result: %w", kind, err)
	}
	rec := record{Seq: s.idx.seq + 1, Fmt: logFormat, Op: string(op), Step: kind, Kind: kind,
		Ask: askBytes, Out: outBytes}
	prepared, err := prepareRecord(rec)
	if err != nil {
		return err
	}
	_, err = s.commitRecord(prepared, nil, nil)
	return err
}

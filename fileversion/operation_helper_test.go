package fileversion

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// appendRawFrame appends a frame to the log file of a store without the
// store knowing about it. The frame is written but not synced when sync is
// false, so the tail stays unconfirmed.
func appendRawFrame(t *testing.T, s *Store, body []byte, sync bool) {
	t.Helper()
	frame, err := encodeFrame(body)
	requireOK(t, err)
	fd, err := s.fs.OpenFile(filepath.Join(s.root, logName), os.O_WRONLY, 0)
	requireOK(t, err)
	defer fd.Close()
	info, err := fd.Stat()
	requireOK(t, err)
	n, err := fd.WriteAt(frame, info.Size())
	if n != len(frame) {
		t.Fatalf("append raw frame: wrote %d of %d bytes", n, len(frame))
	}
	if sync {
		requireOK(t, fd.Sync())
	}
}

// rawRecord encodes the body of a record that a test injects.
func rawRecord(t *testing.T, seq uint64, op, step, kind string, ask, out any) []byte {
	t.Helper()
	askBytes, err := encodeCanonical(ask)
	requireOK(t, err)
	outBytes, err := encodeCanonical(out)
	requireOK(t, err)
	body, err := encodeCanonical(record{
		Seq: seq, Fmt: logFormat, Op: op, Step: step, Kind: kind,
		Ask: askBytes, Out: outBytes,
	})
	requireOK(t, err)
	return body
}

// oldReaderAccepts reports whether the reader that predates the typed
// records accepts a record with that kind and step. That reader knew the
// kinds node, line_name, describe and delete, and it read only the records
// whose step was "c".
func oldReaderAccepts(kind, step string) bool {
	switch kind {
	case kindNode, kindLineName, kindDescribe, kindDelete:
		return step == stepCommit
	}
	return false
}

// publishExtraTree publishes a tree object that no version references.
func publishExtraTree(t *testing.T, s *Store, entry string) string {
	t.Helper()
	var name string
	requireOK(t, s.withProject(t.Context(), func() error {
		blob, raw, _, tmp, err := s.stageObject(blobKind, Source{Data: []byte("extra")})
		if err != nil {
			return err
		}
		if err := s.publishObject(tmp, blob); err != nil {
			return err
		}
		s.trackObject(blob)
		root, objects, err := newTreeFromMap(map[string]Entry{
			entry: {Hash: blob, Size: uint64(raw), Mode: 0o644},
		})
		if err != nil {
			return err
		}
		for hash, payload := range objects {
			stagedHash, _, _, treeTmp, err := s.stageObject(treeKind, Source{Data: payload})
			if err != nil {
				return err
			}
			if stagedHash != hash {
				return errors.New("the staged tree object does not match its hash")
			}
			if err := s.publishObject(treeTmp, hash); err != nil {
				return err
			}
			s.trackObject(hash)
		}
		name = root.String()
		return nil
	}))
	return name
}

// trackObject records a published object in the known-object table.
func (s *Store) trackObject(h Hash) {
	info, err := s.fs.Stat(s.objectPath(h))
	if err != nil {
		return
	}
	s.total += info.Size() - s.known[h]
	s.known[h] = info.Size()
}

// objectExists reports whether a published object is on the disk.
func objectExists(t *testing.T, s *Store, name string) bool {
	t.Helper()
	hash, err := parseHash(name)
	requireOK(t, err)
	_, err = s.fs.Stat(s.objectPath(hash))
	return err == nil
}

// refPtr returns the address of a record reference.
func refPtr(ref RecordRef) *RecordRef { return &ref }

// threadPtr returns the address of a thread reference.
func threadPtr(thread ThreadRef) *ThreadRef { return &thread }

// opPtr returns the address of an operation ID.
func opPtr(op OperationID) *OperationID { return &op }

package fileversion

import (
	"os"
	"path/filepath"
	"testing"
)

// The helpers of the capture fixture.

// copyState returns the copy state of the fixture.
func (f *captureFixture) copyState() CopyState {
	return CopyState{CopyID: f.copyID, RegistrationID: f.registID, Generation: 1}
}

// request builds the Pre request of the fixture.
func (f *captureFixture) request() CaptureRequest {
	return CaptureRequest{
		Seat:       f.seat,
		Operation:  f.operation,
		Obligation: f.obligation,
		Copy:       f.copyState(),
		Call:       f.call,
		Grant:      f.grant,
		Base:       VersionRef{LineID: f.line, NodeID: f.node},
		Targets:    []string{"a.txt"},
		Rows:       f.rows,
		Plan:       f.plan,
		Limits:     CaptureLimits{MaxPaths: 8, MaxWrites: 8, MaxFileBytes: 1 << 20},
		Stop: StopEvidence{
			Method: "cgroup", IssuerID: "host", InstanceID: "inst-1",
			ExecutionDomain: "domain-1", ArmID: "arm-1",
			OperationID: f.operation, Copy: f.copyState(),
		},
		Window:        ScanWindow{Attempt: 1, StartUTCns: 10, EndUTCns: 11, ElapsedNS: 1},
		HostRunNo:     1,
		Description:   "the edit",
		DescriptionBy: "model",
	}
}

// put writes a file of the managed directory.
func (f *captureFixture) put(t *testing.T, name, content string) {
	t.Helper()
	requireOK(t, os.WriteFile(filepath.Join(f.root, filepath.FromSlash(name)), []byte(content), 0o644))
}

// read reads a file of the managed directory.
func (f *captureFixture) read(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, filepath.FromSlash(name)))
	requireOK(t, err)
	return string(data)
}

// exists reports whether a path of the managed directory is there.
func (f *captureFixture) exists(t *testing.T, name string) bool {
	t.Helper()
	_, err := os.Lstat(filepath.Join(f.root, filepath.FromSlash(name)))
	return err == nil
}

// write performs one verified write of the capture.
func (f *captureFixture) write(t *testing.T, ordinal uint64, path, content string) WriteReceipt {
	t.Helper()
	read, err := f.workspace.ReadForUpdate(t.Context(), f.seat, UpdateRequest{
		Path: path, Copy: f.copyState(),
	})
	requireOK(t, err)
	row := PlanRow{
		Path: path, AllowedActions: []string{"replace"},
		ExpectedF: read.Credential.State, MaxNewBytes: 1 << 20,
		ReadID: read.Credential.ReadID,
	}
	receipt, err := f.workspace.Replace(t.Context(), f.seat, WriteRequest{
		Operation: f.operation, Ordinal: ordinal, Row: row, Read: read.Credential,
		Grant: f.grant, Limits: CaptureLimits{MaxPaths: 8, MaxWrites: 8, MaxFileBytes: 1 << 20},
		Data: []byte(content), Mode: 0o644,
	})
	requireOK(t, err)
	if !receipt.Verified() {
		t.Fatalf("the write %d was not verified: %+v", ordinal, receipt)
	}
	return receipt
}

// proof builds the whole-operation stop proof of the capture.
func (f *captureFixture) proof(ordinal uint64, receipt WriteReceipt) StopProof {
	blob := ""
	if receipt.New != nil && receipt.New.Blob != nil {
		blob = *receipt.New.Blob
	}
	return StopProof{
		Stop: StopEvidence{
			Method: "cgroup", IssuerID: "host", InstanceID: "inst-1",
			ExecutionDomain: "domain-1", ArmID: "arm-1",
			OperationID: f.operation, Copy: f.copyState(),
		},
		Disposition:      DispositionJoined,
		SealID:           "seal-1",
		LastWriteOrdinal: ordinal,
		ReceiptBlob:      blob,
	}
}

// preparedRecord returns the preparation of the capture in the log.
func (f *captureFixture) preparedRecord(t *testing.T) *PreparedAsk {
	t.Helper()
	var ask *PreparedAsk
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		info, ok := idx.ext.records[recordKey(string(f.operation), "prepared")]
		if !ok {
			return errMissingRecord
		}
		r, ok := idx.receipts[receiptKey{string(f.operation), "prepared"}]
		if !ok {
			return errMissingRecord
		}
		decoded := &PreparedAsk{}
		if err := decodeCanonicalShape(r.ask, decoded); err != nil {
			return err
		}
		ask = decoded
		_ = info
		return nil
	}))
	return ask
}

// errMissingRecord reports a record the log does not hold.
var errMissingRecord = errCapture("the record is missing")

// errCapture is the error of a missing capture record.
type errCapture string

// Error implements error.
func (e errCapture) Error() string { return "fileversion: " + string(e) }

package fileversion

import (
	"os"
	"path/filepath"
	"testing"
)

// TestScanRecordsWindowEvenWhenReusingNode holds that a scan with no
// difference points at the old node and still writes its window.
func TestScanRecordsWindowEvenWhenReusingNode(t *testing.T) {
	f := newScanFixture(t)
	writeFile(t, f.root, "a.txt", "two")
	obligation := f.openObligation(t)
	result, err := f.workspace.FullScan(t.Context(), f.seat(t), ScanRequest{
		Occasion: ScanOpening,
		Base:     f.base(),
	})
	requireOK(t, err)
	if len(result.Added) != 0 || len(result.Modified) != 0 || len(result.Removed) != 0 {
		t.Fatalf("the scan found a difference: %v %v %v", result.Added, result.Modified, result.Removed)
	}
	if _, ok := result.Files[rootMarkerName]; ok {
		t.Fatal("the scan read the marker of the root")
	}
	out, err := f.workspace.CommitScan(t.Context(), ScanCommitRequest{
		Seat:         f.seat(t),
		Occasion:     ScanOpening,
		ScanOp:       "op:scan-window",
		Obligation:   &obligation,
		Phase:        "opening",
		Copy:         CopyState{CopyID: "copy-1", RegistrationID: f.workspace.Registration().RegistrationID, Generation: 1},
		Base:         f.base(),
		ExpectedHead: f.node,
		Generation:   1,
		Scope:        result.Scope,
		Result:       result,
	})
	requireOK(t, err)
	if out.Node != f.node {
		t.Fatalf("the scan result points at node %v, want the old node %v", out.Node, f.node)
	}
	ask, record := scanResultRecord(t, f.store, "op:scan-window")
	if ask.Observation == nil || ask.Observation.Window.ElapsedNS == 0 {
		t.Fatal("the scan result holds no window")
	}
	if len(ask.AttemptWindows) == 0 {
		t.Fatal("the scan result holds no attempt window")
	}
	if record.Window.ElapsedNS == 0 {
		t.Fatal("the scan result records no window")
	}
}

// openObligation opens the managed obligation of the fixture and
// establishes its run.
func (f *scanFixture) openObligation(t *testing.T) ObligationID {
	t.Helper()
	obligation := ObligationID("ob-scan-1")
	appendRecord(t, f.store, "op:obligation", &ObligationOpenAsk{
		Project:          operationProject,
		Obligation:       obligation,
		Thread:           ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
		Copy:             CopyState{CopyID: "copy-1", RegistrationID: f.workspace.Registration().RegistrationID, Generation: 1},
		Version:          f.base(),
		Owner:            Owner{HolderID: "holder-1", ClaimEpoch: 1},
		Mode:             "managed",
		ThreadHeadBefore: f.base(),
		PrepareOp:        "op:prepare",
		SaveOp:           "op:save",
		InputPrefix:      "hello",
	}, &ObligationOpenOut{AtUTCns: 1, NewRunNos: []uint64{1}, HostRunNo: 1, Node: f.node})
	appendRecord(t, f.store, "op:run-established", &RunEstablishedAsk{
		Project:     operationProject,
		Obligation:  obligation,
		StartRef:    holderRef(t, f.store, "op:obligation", "obligation_open"),
		Witness:     "directRequest",
		KernelRunID: "run-1",
	}, &RunEstablishedOut{AtUTCns: 2})
	return obligation
}

// countRecords counts the records of a kind in the log of a store.
func countRecords(t *testing.T, s *Store, kind string) int {
	t.Helper()
	fd, err := s.fs.OpenFile(filepath.Join(s.root, logName), os.O_RDONLY, 0)
	requireOK(t, err)
	defer fd.Close()
	scan, err := scanLog(fd)
	requireOK(t, err)
	count := 0
	for _, rec := range scan.records {
		if rec.Kind == kind {
			count++
		}
	}
	return count
}

// scanResultRecord reads the scan_result record of an operation back.
func scanResultRecord(t *testing.T, s *Store, op string) (ScanResultAsk, ScanResultOut) {
	t.Helper()
	fd, err := s.fs.OpenFile(filepath.Join(s.root, logName), os.O_RDONLY, 0)
	requireOK(t, err)
	defer fd.Close()
	scan, err := scanLog(fd)
	requireOK(t, err)
	for _, rec := range scan.records {
		if rec.Kind != "scan_result" || rec.Op != op {
			continue
		}
		var ask ScanResultAsk
		var out ScanResultOut
		requireOK(t, decodeAskInto(rec.Ask, &ask))
		requireOK(t, decodeOutInto(rec.Out, &out))
		return ask, out
	}
	t.Fatalf("the operation %q has no scan_result record", op)
	return ScanResultAsk{}, ScanResultOut{}
}

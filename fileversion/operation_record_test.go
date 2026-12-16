package fileversion

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
)

// The tests below cover the retry contract, the retention roots and the
// unconfirmed tail of the typed operation records.

func TestExtendedFrameRetryMismatchAndOldReaderStop(t *testing.T) {
	t.Run("retry and mismatch", func(t *testing.T) {
		f := newOperationFixture(t)
		s := f.store
		before := deleteRecordCount(t, s)

		// A retry of the same operation with the same ask returns the
		// original result. The obligation is open by now, so a check of the
		// mutable state before the receipt would refuse this call.
		result, executed, err := s.AppendOperation(t.Context(), "op:obligation",
			f.obligationAsk, &ObligationOpenOut{AtUTCns: 99, NewRunNos: []uint64{2}, HostRunNo: 2})
		requireOK(t, err)
		if executed {
			t.Fatal("the retry of a committed operation executed again")
		}
		prior, ok := result.(*ObligationOpenOut)
		if !ok || prior.HostRunNo != 1 {
			t.Fatalf("the retry returned %v, not the original result", result)
		}
		if after := deleteRecordCount(t, s); after != before {
			t.Fatalf("the retry wrote %d frames", after-before)
		}

		// The same operation with another ask is a mismatch.
		changed := *f.obligationAsk
		changed.InputPrefix = "another"
		_, _, err = s.AppendOperation(t.Context(), "op:obligation", &changed, &ObligationOpenOut{})
		if !errors.Is(err, ErrOperationMismatch) {
			t.Fatalf("a changed ask returned %v, not ErrOperationMismatch", err)
		}
		if after := deleteRecordCount(t, s); after != before {
			t.Fatalf("the mismatch wrote %d frames", after-before)
		}
	})

	t.Run("unknown step", func(t *testing.T) {
		f := newOperationFixture(t)
		body := rawRecord(t, uint64(f.store.idx.seq+1), "op:bad-step", stepCommit, "obligation_open",
			f.obligationAsk, &ObligationOpenOut{AtUTCns: 1, NewRunNos: []uint64{1}, HostRunNo: 1})
		appendRawFrame(t, f.store, body, true)
		_, err := Open(t.Context(), f.root)
		if !errors.Is(err, ErrUnsupportedFormat) {
			t.Fatalf("a new kind with the old step returned %v, not ErrUnsupportedFormat", err)
		}
	})

	t.Run("unknown kind", func(t *testing.T) {
		s := logRepo(t, osFS{})
		body := rawRecord(t, 1, "op:future", "future_kind", "future_kind",
			&HoldAsk{Project: operationProject}, &HoldOut{AtUTCns: 1})
		appendRawFrame(t, s, body, true)
		_, err := Open(t.Context(), s.root)
		if !errors.Is(err, ErrUnsupportedFormat) {
			t.Fatalf("an unknown kind returned %v, not ErrUnsupportedFormat", err)
		}
	})

	t.Run("old reader stops", func(t *testing.T) {
		f := newOperationFixture(t)
		body := rawRecord(t, uint64(f.store.idx.seq+1), "op:next", "prepared", "prepared",
			f.preparedAsk(), &PreparedOut{AtUTCns: 1, SpareLine: 900, Node: f.first.ID})
		var envelope struct {
			Kind string `json:"kind"`
			Step string `json:"step"`
		}
		requireOK(t, json.Unmarshal(body, &envelope))
		if oldReaderAccepts(envelope.Kind, envelope.Step) {
			t.Fatalf("a reader of the old kinds accepts the record %q step %q", envelope.Kind, envelope.Step)
		}
		appendRawFrame(t, f.store, body, true)
		reopened, err := Open(t.Context(), f.root)
		requireOK(t, err)
		defer reopened.Close()
	})

	t.Run("impossible transition", func(t *testing.T) {
		s := logRepo(t, osFS{})
		body := rawRecord(t, 1, "op:applied", "applied", "applied",
			AppliedAsk{
				Project: operationProject, Obligation: "ob-1", CaptureOp: "op:prepare",
				Copy: CopyState{CopyID: "copy-1", RegistrationID: "reg-1", Generation: 1},
				Head: 1, PreImage: 1, K: 1, Route: "normal",
			},
			AppliedOut{AtUTCns: 1, Node: 1, Line: 1, Generation: 1})
		appendRawFrame(t, s, body, true)
		before := len(logBytes(t, s))
		_, err := Open(t.Context(), s.root)
		if !errors.Is(err, ErrCorruptLog) {
			t.Fatalf("an impossible transition returned %v, not ErrCorruptLog", err)
		}
		if after := len(logBytes(t, s)); after != before {
			t.Fatalf("the failed open truncated the log from %d to %d bytes", before, after)
		}
	})
}

func TestExtendedRootsAndReaderGateSurviveSweep(t *testing.T) {
	f := newOperationFixture(t)
	s := f.store
	pending := publishExtraTree(t, s, "pending.txt")
	offline := publishExtraTree(t, s, "offline.txt")
	exported := publishExtraTree(t, s, "export.txt")
	publishExtraTree(t, s, "garbage.txt")

	// The pending preparation roots the observation of the operation.
	appendRecord(t, s, "op:prepare", f.preparedAskWith(f.first.ID, pending), &PreparedOut{
		AtUTCns: 4, SpareLine: 900, Node: f.first.ID,
	})
	// The baseline of an offline copy stays alive.
	appendRecord(t, s, "op:copy-offline", &CopyRegisterAsk{
		Project: operationProject, CopyID: "copy-offline",
		Registration:  &Registration{RegistrationID: "reg-off", CanonicalPath: "/tmp/offline", FsID: "fs-1", HandleType: "dir"},
		ScopeHash:     "scope-1",
		Visibility:    "offline",
		InitialV:      VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
		BaselineImage: NodeImage{Kind: "existing", NodeID: f.second.ID, Tree: offline},
	}, &CopyRegisterOut{
		AtUTCns: 5, NewCopyCodes: []uint64{2}, Generation: 1, CopyCode: 2,
		Node: f.second.ID, Line: f.second.Line,
	})
	// The export of a resident program stays alive.
	f.programChain(t, "op:attach", "op:dirty", "op:save", "export")
	appendRecord(t, s, "op:save-verified", &SaveVerifiedAsk{
		Project: operationProject, Obligation: f.obligation, SaveOp: "op:save", AttemptOp: "op:save",
		Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, Copy: f.copyState(),
		Credential: ProgramCredential{
			CredentialID: "cred-1", Project: operationProject, Copy: f.copyState(), HostRunNo: 1,
			OperationID: "op:attempt", Program: Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
			DirtyVersion: 2,
		},
		ReceiptBlob: exported, ProgramTree: exported,
		ProofRef: f.programStopProof(t, "op:program-stopped"),
	}, &SaveVerifiedOut{AtUTCns: 6})

	// The sweep keeps every object a record roots and removes the rest.
	result, err := s.Sweep(t.Context())
	requireOK(t, err)
	if result.Removed == 0 {
		t.Fatal("the sweep removed nothing, so the test proves nothing")
	}
	for name, root := range map[string]string{
		"the pending observation":          pending,
		"the baseline of the offline copy": offline,
		"the export of the program":        exported,
	} {
		if !objectExists(t, s, root) {
			t.Fatalf("the sweep removed %s", name)
		}
	}

	// A sweep that cannot take the reader gate gives up and keeps the
	// objects.
	release, err := s.gateShared()
	requireOK(t, err)
	_, err = s.Sweep(t.Context())
	release()
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("the sweep with a live reader returned %v, not ErrBusy", err)
	}
	if !objectExists(t, s, pending) {
		t.Fatal("the refused sweep removed the object a pending record roots")
	}
}

func TestSwitchRootsAndForeignUnsyncedTail(t *testing.T) {
	f := newOperationFixture(t)
	s := f.store
	extra := publishExtraTree(t, s, "kept.txt")
	f.switchRequest(t, "op:switch", f.first.ID)

	// The source anchor of the pending switch stays pinned.
	before := deleteRecordCount(t, s)
	_, err := s.Delete(t.Context(), "op:delete-anchor", DeleteRequest{Nodes: []NodeID{f.first.ID}})
	if !errors.Is(err, ErrProtected) {
		t.Fatalf("the deletion of a pinned node returned %v, not ErrProtected", err)
	}
	if after := deleteRecordCount(t, s); after != before {
		t.Fatalf("the refused deletion wrote %d frames", after-before)
	}

	// A foreign writer appends a complete frame that was never synced.
	body := rawRecord(t, uint64(s.idx.seq+1), "op:foreign", "prepared", "prepared",
		f.preparedAskWith(f.first.ID, extra), &PreparedOut{AtUTCns: 4, SpareLine: 901, Node: f.first.ID})
	appendRawFrame(t, s, body, false)

	// The sweep takes the unconfirmed tail over first, so the object the
	// foreign frame roots is not a candidate.
	_, err = s.Sweep(t.Context())
	requireOK(t, err)
	if !objectExists(t, s, extra) {
		t.Fatal("the sweep removed the object the unconfirmed tail roots")
	}
	if kinds := pendingHolderKinds(t, s); !slices.Contains(kinds, "prepared") {
		t.Fatalf("the pending holders are %v, the foreign preparation is missing", kinds)
	}
}

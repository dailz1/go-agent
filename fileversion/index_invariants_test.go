package fileversion

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestFold_RejectsIllegalLineNames(t *testing.T) {
	const marker = "replace-line-name"
	start := indexNode(t, 1, 1, 0, 1, "main", false, 0)
	for _, shape := range []struct {
		name   string
		prefix []byte
		record record
	}{
		{"create", nil, indexNode(t, 1, 1, 0, 1, marker, false, 0)},
		{"rename", logFrame(t, indexJSON(t, start)), indexRecord(t, 2, kindLineName, lineNameAsk{1, marker}, nil)},
	} {
		t.Run(shape.name, func(t *testing.T) {
			for _, tc := range []struct {
				name string
				wire []byte
			}{
				{"newline", indexJSON(t, "bad\nname")},
				{"non_ascii_control", indexJSON(t, "bad\u0085name")},
				{"over_200_bytes", indexJSON(t, strings.Repeat("é", 101))},
				{"empty", indexJSON(t, "")},
				// The canonical encoder already refuses invalid UTF-8;
				// put the malformed string directly in the sealed frame.
				{"invalid_utf8", []byte{'"', 0xff, '"'}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					body := bytes.Replace(indexJSON(t, shape.record), indexJSON(t, marker), tc.wire, 1)
					wire := append(bytes.Clone(shape.prefix), logFrame(t, body)...)
					scan, err := scanLog(bytes.NewReader(wire))
					if tc.name == "invalid_utf8" {
						if !errors.Is(err, ErrCorruptLog) {
							t.Fatalf("scan invalid UTF-8: %v; want ErrCorruptLog", err)
						}
						return
					}
					if err != nil || scan.torn || uint64(len(scan.records)) != shape.record.Seq {
						t.Fatalf("expected well-formed frames, got %+v, %v", scan, err)
					}
					rejectFold(t, scan.records, "line name")
				})
			}
		})
	}
}

func TestInvariant_LineHeadMembership(t *testing.T) {
	idx := mustFold(t,
		indexNode(t, 1, 1, 0, 1, "main", false, 0),
		indexNode(t, 2, 2, 1, 2, "branch", false, 0),
	)
	assertForeignLineHeadRejected(t, idx, 1, idx.lines[2].Head)
}

func assertForeignLineHeadRejected(t *testing.T, idx *index, lineID LineID, foreignHead NodeID) {
	t.Helper()
	line := idx.lines[lineID]
	original := line
	line.Head = foreignHead
	idx.lines[lineID] = line
	err := idx.checkInvariants()
	idx.lines[lineID] = original
	if err == nil {
		t.Fatalf("seq %d: line %v accepted foreign head %v from line %v",
			idx.seq, lineID, foreignHead, idx.nodes[foreignHead].Line)
	}
}

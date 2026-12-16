package fileversion

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

func indexJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := encodeCanonical(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func indexRecord(t *testing.T, seq uint64, kind string, ask, out any) record {
	t.Helper()
	r := record{
		Seq: seq, Fmt: logFormat, Op: fmt.Sprintf("index:%d", seq), Step: stepCommit,
		Kind: kind, Ask: indexJSON(t, ask), Out: indexJSON(t, out),
	}
	decoded, state := decodeRecord(indexJSON(t, r))
	if state != frameOK {
		t.Fatalf("fixture record %d: state %v", seq, state)
	}
	return decoded
}

func indexNode(t *testing.T, seq uint64, id, parent NodeID, line LineID, name string, named bool, from NodeID) record {
	t.Helper()
	a := nodeAsk{Line: indexJSON(t, line), Named: named, Desc: describeText{By: "auto", Text: "initial"}}
	if name != "" {
		a.Line = indexJSON(t, name)
	}
	if parent != 0 {
		a.Parent = &parent
	}
	if from != 0 {
		a.Origin = &originAsk{From: from, Paths: []string{"note.txt"}}
	}
	return indexRecord(t, seq, kindNode, a, nodeOut{
		ID: id, Line: line, Created: int64(seq), Root: strings.Repeat("ab", 32),
	})
}

func indexDelete(t *testing.T, seq uint64, ids, named []NodeID) record {
	t.Helper()
	return indexRecord(t, seq, kindDelete, deleteAsk{IDs: ids, AllowNamed: named}, deleteOut{Deleted: ids})
}

func mustFold(t *testing.T, records ...record) *index {
	t.Helper()
	idx, err := fold(records)
	if err != nil {
		t.Fatal(err)
	}
	return idx
}

func rejectFold(t *testing.T, records []record, reason string) {
	t.Helper()
	idx, err := fold(records)
	seq := records[len(records)-1].Seq
	if idx != nil || !errors.Is(err, ErrCorruptLog) ||
		!strings.Contains(err.Error(), fmt.Sprintf("seq %d", seq)) || !strings.Contains(err.Error(), reason) {
		t.Fatalf("fold returned index=%t, error=%v; want corrupt seq %d (%s)", idx != nil, err, seq, reason)
	}
}

func TestFold_NodeLifecycle(t *testing.T) {
	first := indexNode(t, 1, 1, 0, 1, "main", true, 0)
	second := indexNode(t, 2, 2, 1, 1, "", false, 1)
	idx := mustFold(t, first, second)
	n1, n2 := idx.nodes[1], idx.nodes[2]
	if n1 == nil || n2 == nil {
		t.Fatalf("nodes missing: %v", idx.nodes)
	}
	if !n1.Named || n1.Parent != 0 || n1.Desc != (Description{ByAuto, "initial"}) ||
		n2.Named || n2.Parent != 1 || n2.Line != 1 || n2.Gap != 0 || n2.deleted ||
		n2.Origin.From != 1 || strings.Join(n2.Origin.Paths, ",") != "note.txt" ||
		n2.root.String() != strings.Repeat("ab", 32) || !n2.Created.Equal(time.Unix(0, 2)) ||
		idx.lines[1] != (LineInfo{ID: 1, Name: "main", Head: 2}) ||
		idx.nextNode != 3 || idx.nextLine != 2 {
		t.Fatalf("unexpected projection: first=%+v second=%+v lines=%v next=(%v,%v)",
			n1, n2, idx.lines, idx.nextNode, idx.nextLine)
	}
	r, err := idx.lookupReceipt(first.Op, first.Step, first.Kind, first.Ask)
	if err != nil || r.seq != 1 || !bytes.Equal(r.out, first.Out) {
		t.Fatalf("first receipt = %+v, %v", r, err)
	}
}

func TestFold_NodeMustExtendHead(t *testing.T) {
	rejectFold(t, []record{
		indexNode(t, 1, 1, 0, 1, "main", false, 0),
		indexNode(t, 2, 2, 1, 1, "", false, 0),
		indexNode(t, 3, 3, 1, 1, "", false, 0),
	}, "head")
}

func TestFold_NewLineFromAnyNode(t *testing.T) {
	idx := mustFold(t,
		indexNode(t, 1, 1, 0, 1, "main", false, 0),
		indexNode(t, 2, 2, 1, 1, "", false, 0),
		indexNode(t, 3, 3, 1, 2, "branch", false, 0),
	)
	if idx.lines[1].Head != 2 || idx.lines[2].Head != 3 || idx.nodes[3].Parent != 1 {
		t.Fatalf("branch moved wrong head or parent: %v, %+v", idx.lines, idx.nodes[3])
	}
}

func TestFold_LineNameUnique(t *testing.T) {
	history := []record{
		indexNode(t, 1, 1, 0, 1, "main", false, 0),
		indexNode(t, 2, 2, 1, 2, "branch", false, 0),
	}
	rejectFold(t, append(history, indexNode(t, 3, 3, 1, 3, "main", false, 0)), "name")
	rejectFold(t, append(history, indexRecord(t, 3, kindLineName, lineNameAsk{2, "main"}, nil)), "name")
	rejectFold(t, append(history, indexRecord(t, 3, kindLineName, lineNameAsk{2, strings.Repeat("é", 101)}, nil)), "name")
	idx := mustFold(t, append(history,
		indexRecord(t, 3, kindLineName, lineNameAsk{2, "branch"}, nil),
		indexRecord(t, 4, kindLineName, lineNameAsk{2, "renamed"}, nil),
		indexNode(t, 5, 3, 2, 3, "branch", false, 0),
	)...)
	if idx.lines[2].Name != "renamed" || idx.lines[2].Head != 2 || idx.lines[3].Name != "branch" {
		t.Fatalf("wrong rename projection: %v", idx.lines)
	}
}

func TestFold_DescribeUserWinsOverLaterAuto(t *testing.T) {
	idx := mustFold(t,
		indexNode(t, 1, 1, 0, 1, "main", false, 0),
		indexRecord(t, 2, kindDescribe, describeAsk{1, "auto", "second auto"}, nil),
		indexRecord(t, 3, kindDescribe, describeAsk{1, "user", "older user"}, nil),
		indexRecord(t, 4, kindDescribe, describeAsk{1, "user", "latest user"}, nil),
		indexRecord(t, 5, kindDescribe, describeAsk{1, "auto", "latest auto"}, nil),
	)
	n := idx.nodes[1]
	if n.Desc != (Description{ByUser, "latest user"}) || n.Named || len(n.revisions) != 5 ||
		n.revisions[4].seq != 5 || n.revisions[4].desc.Text != "latest auto" {
		t.Fatalf("unexpected description history: %+v", n)
	}
}

func TestFold_PInvariantsHoldAfterEveryRecord(t *testing.T) {
	const seed, count = 4106, 400
	rng := rand.New(rand.NewPCG(seed, 0))
	idx := newIndex()
	var wire []byte
	history := []NodeID{1}
	var head NodeID = 1
	var next NodeID = 2
	lineCount := LineID(1)
	exercised := make(map[string]int)
	for i := range count {
		seq := uint64(i + 1)
		var r record
		switch action := rng.IntN(4); {
		case i == 0:
			r = indexNode(t, seq, 1, 0, 1, "main", false, 0)
		case action == 0:
			r = indexNode(t, seq, next, head, 1, "", false, 0)
			history = append(history, next)
			head, next = next, next+1
		case action == 1 && len(history) > 1:
			p := rng.IntN(len(history) - 1)
			r = indexDelete(t, seq, []NodeID{history[p]}, nil)
			history = append(history[:p], history[p+1:]...)
		case action == 2:
			lineCount++
			r = indexNode(t, seq, next, history[rng.IntN(len(history))], lineCount, fmt.Sprintf("b%d", seq), false, 0)
			next++
		case action == 3:
			r = indexRecord(t, seq, kindLineName, lineNameAsk{1, fmt.Sprintf("main%d", seq)}, nil)
		default:
			by := []string{"user", "auto"}[rng.IntN(2)]
			r = indexRecord(t, seq, kindDescribe, describeAsk{head, by, fmt.Sprintf("revision%d", seq)}, nil)
		}
		exercised[r.Kind]++
		wire = append(wire, logFrame(t, indexJSON(t, r))...)
	}
	scan, err := scanLog(bytes.NewReader(wire))
	if err != nil || scan.torn || len(scan.records) != count {
		t.Fatalf("scan: %d records, torn=%t, err=%v", len(scan.records), scan.torn, err)
	}
	var faultAt uint64
	for _, r := range scan.records {
		if err := idx.apply(r); err != nil {
			t.Fatalf("seed %d seq %d: %v", seed, r.Seq, err)
		}
		if err := idx.checkInvariants(); err != nil {
			t.Fatalf("seed %d seq %d: %v", seed, r.Seq, err)
		}
		if faultAt == 0 && len(idx.lines) == 2 {
			assertForeignLineHeadRejected(t, idx, 1, idx.lines[2].Head)
			faultAt = r.Seq
		}
	}
	for _, kind := range []string{kindNode, kindDelete, kindDescribe, kindLineName} {
		if exercised[kind] == 0 {
			t.Fatalf("seed %d did not exercise %s", seed, kind)
		}
	}
	t.Logf("seed=%d: checked all six invariants after each of %d framed records (node=%d delete=%d describe=%d line_name=%d)",
		seed, count, exercised[kindNode], exercised[kindDelete], exercised[kindDescribe], exercised[kindLineName])
	if faultAt == 0 {
		t.Fatalf("seed %d generated no branch for head fault injection", seed)
	}
	t.Logf("seed=%d: rejected a foreign line head injected at seq %d", seed, faultAt)
}

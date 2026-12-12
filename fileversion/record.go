package fileversion

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strconv"
)

const (
	logFormat    = 1
	stepCommit   = "c"
	kindNode     = "node"
	kindLineName = "line_name"
	kindDescribe = "describe"
	kindDelete   = "delete"
)

// The receipt keeps the exact canonical intent and result bytes.
type record struct {
	Seq  uint64          `json:"seq"`
	Fmt  uint64          `json:"fmt"`
	Op   string          `json:"op"`
	Step string          `json:"step"`
	Kind string          `json:"kind"`
	Ask  json.RawMessage `json:"ask"`
	Out  json.RawMessage `json:"out"`
}

type nodeAsk struct {
	Parent  *NodeID         `json:"parent"`
	Line    json.RawMessage `json:"line"` // Existing line ID or new line name.
	Changes []nodeChangeAsk `json:"changes"`
	Named   bool            `json:"named"`
	Desc    describeText    `json:"desc"`
	Origin  *originAsk      `json:"origin"`
}

type nodeChangeAsk struct {
	Path   string  `json:"path"`
	Delete bool    `json:"delete"`
	Hash   *string `json:"hash"`
	Mode   uint32  `json:"mode"`
}

type originAsk struct {
	From  NodeID   `json:"from"`
	Paths []string `json:"paths"`
}

type describeText struct {
	By   string `json:"by"`
	Text string `json:"text"`
}

type lineNameAsk struct {
	Line LineID `json:"line"`
	Name string `json:"name"`
}

type describeAsk struct {
	Node NodeID `json:"node"`
	By   string `json:"by"`
	Text string `json:"text"`
}

type deleteAsk struct {
	IDs        []NodeID `json:"ids"`
	AllowNamed []NodeID `json:"allow_named"`
}

type nodeOut struct {
	ID      NodeID `json:"id"`
	Line    LineID `json:"line"`
	Created int64  `json:"created"`
	Root    string `json:"root"`
}

type deleteOut struct {
	Deleted     []NodeID `json:"deleted"`
	Reclaimable int64    `json:"reclaimable"`
}

func validOp(op string) bool {
	if len(op) == 0 || len(op) > 128 {
		return false
	}
	for i := range len(op) {
		switch b := op[i]; {
		case 'a' <= b && b <= 'z', 'A' <= b && b <= 'Z', '0' <= b && b <= '9',
			b == '.', b == '_', b == ':', b == '-':
		default:
			return false
		}
	}
	return true
}

func decodeRecord(body []byte) (r record, state frameState) {
	// The envelope is fixed for fmt=1. Detect a future format before asking
	// it to match the old shape, since it may have introduced new fields.
	v, err := parseCanonical(body)
	if err != nil {
		return r, frameCorrupt
	}
	if obj, ok := v.(map[string]any); ok {
		if n, ok := obj["fmt"].(json.Number); ok && n[0] != '-' && n != "0" && n != "1" {
			return r, frameUnsupported
		}
	}
	if err := decodeCanonicalShape(body, &r); err != nil || r.Fmt != logFormat || !validOp(r.Op) {
		return r, frameCorrupt
	}
	var ask, out any
	switch r.Kind {
	case kindNode:
		if r.Step != stepCommit {
			return r, frameUnsupported
		}
		ask, out = new(nodeAsk), new(nodeOut)
	case kindLineName:
		if r.Step != stepCommit {
			return r, frameUnsupported
		}
		ask = new(lineNameAsk)
	case kindDescribe:
		if r.Step != stepCommit {
			return r, frameUnsupported
		}
		ask = new(describeAsk)
	case kindDelete:
		if r.Step != stepCommit {
			return r, frameUnsupported
		}
		ask, out = new(deleteAsk), new(deleteOut)
	default:
		entry, ok := operationKinds[r.Kind]
		if !ok || r.Step != r.Kind {
			return r, frameUnsupported
		}
		askValue := reflect.New(reflect.TypeOf(entry.Ask)).Interface().(RecordAsk)
		outValue := reflect.New(reflect.TypeOf(entry.Out)).Interface().(RecordOut)
		if err := DecodeAsk(r.Ask, askValue); err != nil {
			return r, frameCorrupt
		}
		if err := DecodeOut(r.Out, outValue); err != nil {
			return r, frameCorrupt
		}
		return r, frameOK
	}
	if err := decodeCanonicalShape(r.Ask, ask); err != nil {
		return r, frameCorrupt
	}
	if out == nil {
		if !bytes.Equal(r.Out, []byte("null")) {
			return r, frameCorrupt
		}
	} else if err := decodeCanonicalShape(r.Out, out); err != nil {
		return r, frameCorrupt
	}
	switch a := ask.(type) {
	case *nodeAsk:
		var name string
		if a.Line[0] == '"' {
			err = json.Unmarshal(a.Line, &name)
		} else {
			_, err = strconv.ParseUint(string(a.Line), 10, 64)
		}
		if err != nil || !validRecordHash(out.(*nodeOut).Root) || !validDescriptionAuthor(a.Desc.By) {
			return r, frameCorrupt
		}
		for _, change := range a.Changes {
			if change.Hash != nil && !validRecordHash(*change.Hash) {
				return r, frameCorrupt
			}
		}
	case *describeAsk:
		if !validDescriptionAuthor(a.By) {
			return r, frameCorrupt
		}
	}
	return r, frameOK
}

func validDescriptionAuthor(by string) bool { return by == "user" || by == "auto" }

func validRecordHash(h string) bool {
	if len(h) != 64 {
		return false
	}
	for i := range len(h) {
		if b := h[i]; !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f') {
			return false
		}
	}
	return true
}

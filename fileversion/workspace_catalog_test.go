package fileversion

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// sampleValue builds a populated value of the given struct type: every
// string carries a name, every number a small value, every slice an empty
// non-nil list and every pointer stays nil. It gives the round trip a
// payload that exercises the shape without hand-writing 54 fixtures.
func sampleValue(t *testing.T, typ reflect.Type) reflect.Value {
	t.Helper()
	switch typ.Kind() {
	case reflect.Struct:
		out := reflect.New(typ).Elem()
		for i := range typ.NumField() {
			field := typ.Field(i)
			if !field.IsExported() {
				continue
			}
			out.Field(i).Set(sampleValue(t, field.Type))
		}
		return out
	case reflect.Slice:
		out := reflect.MakeSlice(typ, 0, 0)
		return out
	case reflect.String:
		out := reflect.New(typ).Elem()
		out.SetString("x")
		return out
	case reflect.Bool:
		out := reflect.New(typ).Elem()
		out.SetBool(true)
		return out
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		out := reflect.New(typ).Elem()
		out.SetInt(1)
		return out
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		out := reflect.New(typ).Elem()
		out.SetUint(1)
		return out
	case reflect.Pointer:
		return reflect.Zero(typ)
	default:
		t.Fatalf("sample value: unsupported kind %s", typ.Kind())
		return reflect.Value{}
	}
}

// canonicalPayload re-encodes a payload as canonical JSON after one key
// was removed or replaced.
func canonicalPayload(t *testing.T, data []byte, key string, value any, remove bool) []byte {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if remove {
		delete(raw, key)
	} else {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("marshal %s: %v", key, err)
		}
		raw[key] = encoded
	}
	out, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	return out
}

// TestCatalogTypesRoundTrip pins the catalog's shapes: every record kind's
// ask and out survive a canonical JSON encode, a strict decode and a
// byte-equal re-encode.
func TestCatalogTypesRoundTrip(t *testing.T) {
	kinds := CatalogKinds()
	if len(kinds) == 0 {
		t.Fatal("catalog is empty")
	}
	seen := make(map[string]bool, len(kinds))
	for _, kind := range kinds {
		if seen[kind.Kind] {
			t.Errorf("kind %q appears twice in the catalog", kind.Kind)
		}
		seen[kind.Kind] = true

		t.Run(kind.Kind+"/ask", func(t *testing.T) {
			ask := sampleValue(t, reflect.TypeOf(kind.Ask)).Interface()
			encoded, err := encodeCanonical(ask)
			if err != nil {
				t.Fatalf("encode ask: %v", err)
			}
			decoded := reflect.New(reflect.TypeOf(kind.Ask)).Interface()
			if err := DecodeAsk(encoded, decoded.(RecordAsk)); err != nil {
				t.Fatalf("decode ask: %v", err)
			}
			again, err := encodeCanonical(decoded)
			if err != nil {
				t.Fatalf("re-encode ask: %v", err)
			}
			if !bytes.Equal(encoded, again) {
				t.Errorf("ask round trip is not byte equal:\n got %s\nwant %s", again, encoded)
			}
		})

		t.Run(kind.Kind+"/out", func(t *testing.T) {
			outValue := sampleValue(t, reflect.TypeOf(kind.Out)).Interface()
			encoded, err := encodeCanonical(outValue)
			if err != nil {
				t.Fatalf("encode out: %v", err)
			}
			decoded := reflect.New(reflect.TypeOf(kind.Out)).Interface()
			if err := DecodeOut(encoded, decoded.(RecordOut)); err != nil {
				t.Fatalf("decode out: %v", err)
			}
			again, err := encodeCanonical(decoded)
			if err != nil {
				t.Fatalf("re-encode out: %v", err)
			}
			if !bytes.Equal(encoded, again) {
				t.Errorf("out round trip is not byte equal:\n got %s\nwant %s", again, encoded)
			}
		})
	}
}

// TestCatalogOutRequiresAssignmentArrays pins that an out carries all
// four assignment arrays: a payload that drops one, or that carries null
// instead of an empty array, is refused.
func TestCatalogOutRequiresAssignmentArrays(t *testing.T) {
	for _, kind := range CatalogKinds() {
		t.Run(kind.Kind, func(t *testing.T) {
			encoded, err := encodeCanonical(sampleValue(t, reflect.TypeOf(kind.Out)).Interface())
			if err != nil {
				t.Fatalf("encode out: %v", err)
			}
			for _, name := range assignmentNames {
				dropped := canonicalPayload(t, encoded, name, nil, true)
				decoded := reflect.New(reflect.TypeOf(kind.Out)).Interface()
				if err := DecodeOut(dropped, decoded.(RecordOut)); err == nil {
					t.Errorf("out without %s was accepted", name)
				}
				nulled := canonicalPayload(t, encoded, name, nil, false)
				decoded = reflect.New(reflect.TypeOf(kind.Out)).Interface()
				if err := DecodeOut(nulled, decoded.(RecordOut)); err == nil {
					t.Errorf("out with null %s was accepted", name)
				}
			}
		})
	}
}

// TestCatalogAskRequiresProject pins that every ask names its project: a
// payload that drops the project, or that carries an empty one, is
// refused.
func TestCatalogAskRequiresProject(t *testing.T) {
	for _, kind := range CatalogKinds() {
		t.Run(kind.Kind, func(t *testing.T) {
			encoded, err := encodeCanonical(sampleValue(t, reflect.TypeOf(kind.Ask)).Interface())
			if err != nil {
				t.Fatalf("encode ask: %v", err)
			}
			dropped := canonicalPayload(t, encoded, "project", nil, true)
			decoded := reflect.New(reflect.TypeOf(kind.Ask)).Interface()
			if err := DecodeAsk(dropped, decoded.(RecordAsk)); err == nil {
				t.Error("ask without project was accepted")
			}
			empty := canonicalPayload(t, encoded, "project", "", false)
			decoded = reflect.New(reflect.TypeOf(kind.Ask)).Interface()
			if err := DecodeAsk(empty, decoded.(RecordAsk)); err == nil {
				t.Error("ask with empty project was accepted")
			}
		})
	}
}

// fieldTags maps the JSON key of every field of a struct type to the
// field itself.
func fieldTags(typ reflect.Type) map[string]reflect.StructField {
	out := make(map[string]reflect.StructField)
	for i := range typ.NumField() {
		field := typ.Field(i)
		key, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if key == "" {
			key = field.Name
		}
		out[key] = field
	}
	return out
}

func contains(list []string, want string) bool {
	for _, value := range list {
		if value == want {
			return true
		}
	}
	return false
}

// TestBoundarySavedAskCarriesSourceSavedFields pins that the merged
// boundary save keeps the fields of the switch contract's source_saved:
// the switch request it belongs to, the head the source-head route
// compares and the boundary scan windows, which are a list.
func TestBoundarySavedAskCarriesSourceSavedFields(t *testing.T) {
	tags := fieldTags(reflect.TypeOf(BoundarySavedAsk{}))
	for _, key := range []string{"requestRef", "expectedHead", "scanWindows"} {
		if _, ok := tags[key]; !ok {
			t.Errorf("BoundarySavedAsk has no %s field", key)
		}
	}
	if windows, ok := tags["scanWindows"]; ok && windows.Type.Kind() != reflect.Slice {
		t.Errorf("scanWindows is %s, want a list", windows.Type.Kind())
	}
	ask := BoundarySavedAsk{
		Project:      "p",
		RequestRef:   &RecordRef{Seq: 3, Op: "op-1", Step: "boundary_saved"},
		ExpectedHead: NodeID(7),
		ScanWindows: []ScanWindow{
			{Attempt: 1, StartUTCns: 10, EndUTCns: 20, ElapsedNS: 10},
			{Attempt: 2, StartUTCns: 30, EndUTCns: 40, ElapsedNS: 10},
		},
	}
	encoded, err := encodeCanonical(ask)
	if err != nil {
		t.Fatalf("encode ask: %v", err)
	}
	decoded := &BoundarySavedAsk{}
	if err := DecodeAsk(encoded, decoded); err != nil {
		t.Fatalf("decode ask: %v", err)
	}
	if decoded.RequestRef == nil || decoded.RequestRef.Op != "op-1" {
		t.Errorf("requestRef did not survive the round trip: %+v", decoded.RequestRef)
	}
	if decoded.ExpectedHead != NodeID(7) {
		t.Errorf("expectedHead is %v, want 7", decoded.ExpectedHead)
	}
	if len(decoded.ScanWindows) != 2 || decoded.ScanWindows[1].Attempt != 2 {
		t.Errorf("scanWindows did not survive the round trip: %+v", decoded.ScanWindows)
	}
}

// TestCatalogOwnerExtensions pins the switch contract's owner extensions:
// reserve and plan_part are also written by a switch request or by a
// directory and rehome preparation, and write_intent, actual_write and
// stopped accept an armed restore or a confirmed directory as owner.
func TestCatalogOwnerExtensions(t *testing.T) {
	byKind := make(map[string]CatalogKind)
	for _, kind := range CatalogKinds() {
		byKind[kind.Kind] = kind
	}
	cases := []struct {
		kind        string
		owner       string
		predecessor string
	}{
		{"reserve", "switch", "switch_request"},
		{"reserve", "switch", "dir_intent"},
		{"reserve", "switch", "rehome_prepared"},
		{"plan_part", "switch", "switch_request"},
		{"plan_part", "switch", "dir_intent"},
		{"plan_part", "switch", "rehome_prepared"},
		{"plan_part", "switch", "boundary_saved"},
		{"write_intent", "switch", "restore_prepared"},
		{"write_intent", "switch", "dir_identity"},
		{"actual_write", "switch", "write_intent"},
		{"stopped", "switch", "restore_prepared"},
		{"stopped", "switch", "dir_identity"},
	}
	for _, c := range cases {
		kind, ok := byKind[c.kind]
		if !ok {
			t.Fatalf("kind %q is not in the catalog", c.kind)
		}
		if !contains(kind.Owners, c.owner) {
			t.Errorf("%s: owner %q is not declared, owners are %v", c.kind, c.owner, kind.Owners)
		}
		if !contains(kind.Predecessors, c.predecessor) {
			t.Errorf("%s: predecessor %q is not declared, predecessors are %v", c.kind, c.predecessor, kind.Predecessors)
		}
	}
}

// TestChildOperationID pins the derivation of a child operation
// identifier: it is stable, it separates the three inputs, and it is a
// lowercase hexadecimal digest.
func TestChildOperationID(t *testing.T) {
	parent := OperationID("op-1")
	first := ChildOperationID(parent, "scan", 1)
	if first != ChildOperationID(parent, "scan", 1) {
		t.Error("child operation identifier is not stable")
	}
	if first == ChildOperationID(parent, "scan", 2) {
		t.Error("child operation identifier does not separate the ordinal")
	}
	if first == ChildOperationID(parent, "write", 1) {
		t.Error("child operation identifier does not separate the purpose")
	}
	if first == ChildOperationID(OperationID("op-2"), "scan", 1) {
		t.Error("child operation identifier does not separate the parent")
	}
	if len(first) != 64 || strings.ToLower(string(first)) != string(first) {
		t.Errorf("child operation identifier is not a lowercase hex digest: %q", first)
	}
}

// TestCheckAssignments pins that an out's assignment arrays carry the next
// legal high-water values and nothing else.
func TestCheckAssignments(t *testing.T) {
	out := ProjectOpenOut{NewNodes: []NodeID{7}, NewLines: []LineID{}}
	if err := CheckAssignments(out, 6, 3, 0, 0); err != nil {
		t.Errorf("expected assignment accepted: %v", err)
	}
	if err := CheckAssignments(out, 5, 3, 0, 0); err == nil {
		t.Error("assignment below the next high water was accepted")
	}
	tooMany := ProjectOpenOut{NewNodes: []NodeID{7, 8}}
	if err := CheckAssignments(tooMany, 6, 3, 0, 0); err == nil {
		t.Error("two assigned nodes were accepted")
	}
}

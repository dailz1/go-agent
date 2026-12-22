package fileversion

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
)

// The append path of the typed operation records and the helpers every
// family shares.

// parseHash reads a 64-digit lowercase hex object name.
func parseHash(s string) (Hash, error) {
	var h Hash
	if len(s) != 64 {
		return h, fmt.Errorf("fileversion: invalid object hash %q: %w", s, ErrInvalid)
	}
	if _, err := hex.Decode(h[:], []byte(s)); err != nil {
		return h, fmt.Errorf("fileversion: invalid object hash %q: %w", s, ErrInvalid)
	}
	return h, nil
}

// decodeAskInto decodes a canonical ask payload into a pointer to a
// concrete ask value and checks that the ask names its project.
func decodeAskInto(data []byte, dst any) error {
	if err := decodeCanonicalShape(data, dst); err != nil {
		return fmt.Errorf("fileversion: decode ask: %w", err)
	}
	ask, ok := dst.(RecordAsk)
	if !ok || ask.ProjectName() == "" {
		return fmt.Errorf("fileversion: ask without project")
	}
	return nil
}

// decodeOutInto decodes a canonical result payload into a pointer to a
// concrete result value and checks that the four assignment arrays are
// present.
func decodeOutInto(data []byte, dst any) error {
	if err := decodeCanonicalShape(data, dst); err != nil {
		return fmt.Errorf("fileversion: decode result: %w", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("fileversion: decode result: %w", err)
	}
	for _, name := range assignmentNames {
		if _, ok := raw[name]; !ok {
			return fmt.Errorf("fileversion: result without %s", name)
		}
	}
	result, ok := dst.(RecordOut)
	if !ok {
		return fmt.Errorf("fileversion: %T is not a record result", dst)
	}
	nodes, lines, copyCodes, runNos := result.Assignments()
	if nodes == nil || lines == nil || copyCodes == nil || runNos == nil {
		return fmt.Errorf("fileversion: result without assignment arrays")
	}
	return nil
}

// compactNodes drops the zero node IDs and the duplicates of a node list.
func compactNodes(nodes ...NodeID) []NodeID {
	seen := make(map[NodeID]bool, len(nodes))
	out := make([]NodeID, 0, len(nodes))
	for _, node := range nodes {
		if node == 0 || seen[node] {
			continue
		}
		seen[node] = true
		out = append(out, node)
	}
	return out
}

// nodeImageRoots lists the object roots of a node image.
func nodeImageRoots(img *NodeImage) []string {
	if img == nil {
		return nil
	}
	roots := []string{}
	if img.Tree != "" {
		roots = append(roots, img.Tree)
	}
	if img.LastPairedProgramTree != "" {
		roots = append(roots, img.LastPairedProgramTree)
	}
	return roots
}

// observationRoots lists the object roots of an observation.
func observationRoots(o *Observation) []string {
	if o == nil {
		return nil
	}
	roots := []string{}
	for _, tree := range []string{o.BaseTree, o.ResultTree, o.ClassificationTree} {
		if tree != "" {
			roots = append(roots, tree)
		}
	}
	return roots
}

// valueNode returns the node of an optional reference. An absent field
// means an absent pin.
func valueNode(node *NodeID) NodeID {
	if node == nil {
		return 0
	}
	return *node
}

// imageNode returns the node of an optional image. An absent field means an
// absent pin.
func imageNode(image *NodeImage) NodeID {
	if image == nil {
		return 0
	}
	return image.NodeID
}

// rootHash lists one object root when the name is not empty. A record that
// names no object roots nothing.
func rootHash(name string) []string {
	if name == "" {
		return nil
	}
	return []string{name}
}

// fileStateRoots lists the object roots of a file state.
func fileStateRoots(f *FileState) []string {
	if f == nil || f.Blob == nil || *f.Blob == "" {
		return nil
	}
	return []string{*f.Blob}
}

// emptyAssignmentArrays replaces the nil assignment arrays of an out with
// empty ones, so the canonical encoding carries [] instead of null.
func emptyAssignmentArrays(out RecordOut) error {
	v := reflect.ValueOf(out)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return fmt.Errorf("fileversion: the result must be a pointer: %w", ErrInvalid)
	}
	e := v.Elem()
	for _, name := range assignmentNames {
		f := e.FieldByName(name)
		if f.IsValid() && f.Kind() == reflect.Slice && f.IsNil() {
			f.Set(reflect.MakeSlice(f.Type(), 0, 0))
		}
	}
	return nil
}

// newOutValue returns an empty result value of the kind, ready to decode
// into.
func newOutValue(kind string) (RecordOut, bool) {
	entry, ok := operationKinds[kind]
	if !ok {
		return nil, false
	}
	return reflect.New(reflect.TypeOf(entry.Out)).Interface().(RecordOut), true
}

// requirePublished checks that every object a record roots is already a
// published object. A hash that is only a predicate is not an object root
// and is never checked here.
func (s *Store) requirePublished(objects []string) error {
	for _, name := range objects {
		hash, err := parseHash(name)
		if err != nil {
			return err
		}
		if _, ok := s.known[hash]; !ok {
			return fmt.Errorf("fileversion: object %s is not published: %w", name, ErrObjectMissing)
		}
	}
	return nil
}

// AppendOperation appends one typed operation record to the log.
//
// The operation ID is the host-issued ID of the operation; the step of the
// record is its kind. The record is validated against the refreshed
// projection under the project lock, and every object it references must be
// published before the frame is appended.
//
// A retry of the same (operation, step) with the same canonical ask returns
// the original result and reports executed=false: an old receipt never
// grants a new execution right. The same operation with another ask is
// ErrOperationMismatch. Both answers come before any mutable precondition.
func (s *Store) AppendOperation(ctx context.Context, op string, ask RecordAsk, out RecordOut) (RecordOut, bool, error) {
	return s.appendOperation(ctx, op, ask, out, nil)
}

// appendOperation is AppendOperation under a precondition the record is
// appended under. The precondition runs inside the project-lock
// transaction, after the receipt lookup and before the frame is appended:
// a caller that allocated something outside the lock reads the authority
// for its record under the lock that lands it.
func (s *Store) appendOperation(ctx context.Context, op string, ask RecordAsk, out RecordOut,
	precondition func(*index) error) (RecordOut, bool, error) {
	if op == "" || !validOp(op) {
		return nil, false, fmt.Errorf("fileversion: invalid operation ID: %w", ErrInvalid)
	}
	kind := ask.AskKind()
	if _, ok := operationRecordPlanners[kind]; !ok {
		return nil, false, fmt.Errorf("fileversion: unknown record kind %q: %w", kind, ErrUnsupportedFormat)
	}
	if err := emptyAssignmentArrays(out); err != nil {
		return nil, false, err
	}
	askBytes, err := encodeCanonical(ask)
	if err != nil {
		return nil, false, fmt.Errorf("fileversion: encode ask: %w", err)
	}
	outBytes, err := encodeCanonical(out)
	if err != nil {
		return nil, false, fmt.Errorf("fileversion: encode result: %w", err)
	}
	rec := record{Fmt: logFormat, Op: op, Step: kind, Kind: kind, Ask: askBytes, Out: outBytes}
	var result RecordOut
	executed := false
	err = s.withProject(ctx, func() error {
		// The receipt comes first. An identical retry returns the original
		// result and a changed ask is a mismatch; neither answer depends on
		// the state the operation would change.
		prior, err := s.idx.lookupReceipt(op, kind, kind, askBytes)
		if err != nil {
			return err
		}
		if prior.seq != 0 {
			priorOut, ok := newOutValue(kind)
			if !ok {
				return fmt.Errorf("fileversion: unknown record kind %q: %w", kind, ErrUnsupportedFormat)
			}
			if err := DecodeOut(prior.out, priorOut); err != nil {
				return err
			}
			result = priorOut
			return nil
		}
		if precondition != nil {
			if err := precondition(s.idx); err != nil {
				return err
			}
		}
		rec.Seq = s.idx.seq + 1
		plan, err := s.idx.prepareOperation(rec)
		if err != nil {
			return err
		}
		if err := s.requirePublished(plan.refs.Objects); err != nil {
			return err
		}
		body, err := encodeCanonical(rec)
		if err != nil {
			return fmt.Errorf("fileversion: encode record: %w", err)
		}
		frame, err := encodeFrame(body)
		if err != nil {
			return err
		}
		end, err := s.appendFrame(frame)
		if err != nil {
			return err
		}
		plan.apply()
		s.live = -1
		if err := s.stampTail(end); err != nil {
			return s.stop(err)
		}
		result = out
		executed = true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return result, executed, nil
}

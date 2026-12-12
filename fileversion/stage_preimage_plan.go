package fileversion

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// Preimage is the pinned pre-image a staging area materializes: the
// committed content the tool sees as its starting state, bound to the
// scope it was taken in. The stage materializes this pre-image and
// never a second copy of the live tree.
type Preimage struct {
	op        OperationID
	copyState CopyState
	root      string
	head      NodeID
	tree      string
	links     string
}

// NewPreimage binds a pre-image to a scope.
func NewPreimage(scope StageScope, head NodeID, tree string) (Preimage, error) {
	return NewPreimageWithLinks(scope, head, tree, "")
}

// NewPreimageWithLinks binds a pre-image with its link sidecar to a scope.
//
// The ordinary file manifest does not store the targets of the symbolic
// links, so they are kept in a sidecar of their own. A pre-image without
// a sidecar holds no link, and a sidecar that names no object is refused
// when the copy is made.
func NewPreimageWithLinks(scope StageScope, head NodeID, tree, links string) (Preimage, error) {
	if err := scope.Validate(); err != nil {
		return Preimage{}, err
	}
	if tree == "" {
		return Preimage{}, fmt.Errorf("%w: the pre-image names no tree", ErrInvalid)
	}
	return Preimage{
		op:        scope.Operation,
		copyState: scope.Copy,
		root:      scope.Root,
		head:      head,
		tree:      tree,
		links:     links,
	}, nil
}

// Links returns the name of the object that holds the links of the
// pre-image. It is empty when the pre-image holds none.
func (p Preimage) Links() string { return p.links }

// Validate checks the pre-image against the scope it must belong to. The
// zero pre-image is refused.
func (p Preimage) Validate(scope StageScope) error {
	if p.op == "" || p.tree == "" {
		return fmt.Errorf("%w: the pre-image is empty", ErrInvalid)
	}
	if p.op != scope.Operation {
		return fmt.Errorf("%w: the pre-image belongs to operation %s", ErrOperationMismatch, p.op)
	}
	if p.copyState.CopyID != scope.Copy.CopyID {
		return fmt.Errorf("%w: the pre-image belongs to copy %s", ErrOperationMismatch, p.copyState.CopyID)
	}
	if p.root != scope.Root {
		return fmt.Errorf("%w: the pre-image belongs to another root", ErrOperationMismatch)
	}
	return nil
}

// Head returns the committed node the pre-image was taken at.
func (p Preimage) Head() NodeID { return p.head }

// Tree returns the tree digest of the pre-image.
func (p Preimage) Tree() string { return p.tree }

// Plan is the net change a stopped staging area proposes, pinned against
// the pre-image it was computed from. It is intent only: applying it
// stays on the single write service, never on the stage.
type Plan struct {
	op         OperationID
	copyState  CopyState
	root       string
	generation uint64
	rows       []PlanRow
	digest     string
	// staged holds the candidate objects of the rows. They are staged,
	// not published: they become visible together with the record that
	// pins the plan, so the bytes the plan promises cannot be swept away
	// between the seal and the first live write.
	staged map[Hash]stagedObject
}

// NewPlan pins the rows of a net change to a scope. The digest is
// computed over the rows, so a plan that is carried anywhere else can
// be checked against what it says it contains.
func NewPlan(scope StageScope, rows []PlanRow) (Plan, error) {
	if err := scope.Validate(); err != nil {
		return Plan{}, err
	}
	if len(rows) == 0 {
		return Plan{}, fmt.Errorf("%w: the plan has no rows", ErrInvalid)
	}
	digest, err := planDigest(rows)
	if err != nil {
		return Plan{}, err
	}
	pinned := make([]PlanRow, len(rows))
	copy(pinned, rows)
	return Plan{
		op:         scope.Operation,
		copyState:  scope.Copy,
		root:       scope.Root,
		generation: scope.Copy.Generation,
		rows:       pinned,
		digest:     digest,
	}, nil
}

// Rows returns the rows of the net change.
func (p Plan) Rows() []PlanRow {
	rows := make([]PlanRow, len(p.rows))
	copy(rows, p.rows)
	return rows
}

// Digest returns the digest over the pinned rows.
func (p Plan) Digest() string { return p.digest }

// Validate checks the plan against the scope it must belong to. The
// zero plan is refused.
func (p Plan) Validate(scope StageScope) error {
	if p.op == "" || p.digest == "" || len(p.rows) == 0 {
		return fmt.Errorf("%w: the plan is empty", ErrInvalid)
	}
	if p.op != scope.Operation {
		return fmt.Errorf("%w: the plan belongs to operation %s", ErrOperationMismatch, p.op)
	}
	if p.copyState.CopyID != scope.Copy.CopyID {
		return fmt.Errorf("%w: the plan belongs to copy %s", ErrOperationMismatch, p.copyState.CopyID)
	}
	if p.generation != scope.Copy.Generation {
		return fmt.Errorf("%w: the plan was computed at another generation", ErrGenerationChanged)
	}
	if p.root != scope.Root {
		return fmt.Errorf("%w: the plan belongs to another root", ErrOperationMismatch)
	}
	return nil
}

// planDigest computes the digest over the rows of a plan. The rows are
// hashed length-prefixed, so no two different row lists share a
// digest.
func planDigest(rows []PlanRow) (string, error) {
	h := sha256.New()
	for _, row := range rows {
		encoded, err := encodeCanonical(row)
		if err != nil {
			return "", fmt.Errorf("%w: a plan row cannot be encoded: %v", ErrInvalid, err)
		}
		writeLengthPrefixed(h, encoded)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

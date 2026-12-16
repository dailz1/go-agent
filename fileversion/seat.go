package fileversion

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
)

// A seat is the claim of one physical copy by one run. It covers the
// admission, the opening capture, the execution, the stop and the
// end-of-round savepoint.
//
// Only a verified physical root can hold a seat. A copied marker file, a
// path string and a thread owner in this process prove nothing: the seat is
// bound to the device and inode numbers of the directory, checked against
// the held descriptor and the registration every time it is taken.

// AdmissionRequest is one seat request.
type AdmissionRequest struct {
	// CopyID names the copy the seat is for.
	CopyID string

	// Thread names the conversation the run belongs to.
	Thread ThreadRef

	// Expect is the thread's expectation of the copy, when the caller
	// has one.
	Expect *Expectation

	// Mode names what the run will do with the copy. It is "write"
	// unless the caller says otherwise.
	Mode string
}

// Seat is the claim of one physical copy.
type Seat struct {
	copyID   string
	identity RootIdentity
	mode     string
	release  func()
	once     sync.Once

	// token is the claim of this acquisition. A seat is live only while
	// the token is the one the workspace holds for its copy: a release
	// retires the token and every later acquisition of the same copy takes
	// another one, so a released seat never comes back by the copy being
	// seated again.
	token *seatToken

	// workspace is the handle the seat was taken on. The program lane
	// saves through it.
	workspace *Workspace
}

// seatToken is the identity of one acquisition of a copy. The serial is
// unique over the process, so two acquisitions never share an identity,
// whatever the allocator does with the memory of a released token.
type seatToken struct {
	serial uint64
}

// seatSerial numbers the acquisitions of the process.
var seatSerial atomic.Uint64

// seatKey names one physical copy: the copy inside the repository that
// owns it. Two runs that claim the same key contend for the same copy, even
// when they sit on different roots.
type seatKey struct {
	repo   string
	copyID string
}

// activeSeats holds the seats of this process. A physical copy has at most
// one unsettled run.
var activeSeats sync.Map

// Acquire takes the seat of a physical copy.
//
// The acquisition takes the stable repository-side copy lock, verifies the
// named root against the held root descriptor and the registration, and
// then takes the project lock to check the thread expectation and the copy
// state. The copy lock is held until the seat is released.
func (w *Workspace) Acquire(ctx context.Context, req AdmissionRequest) (*Seat, error) {
	if req.CopyID == "" {
		return nil, fmt.Errorf("fileversion: the seat request has no copy: %w", ErrInvalid)
	}
	mode := req.Mode
	if mode == "" {
		mode = "write"
	}
	if mode != "write" && mode != "read" {
		return nil, fmt.Errorf("fileversion: the seat mode %q is unknown: %w", mode, ErrInvalid)
	}
	// At most one unsettled run owns a physical copy. The claim comes
	// before the copy lock, so the second run is refused instead of
	// waiting for the first one.
	key := seatKey{repo: w.store.info.id, copyID: req.CopyID}
	if err := claimSeat(key); err != nil {
		return nil, err
	}
	// The claim of the process is the acquisition: the seat's token
	// replaces the bare claim under the same key, so one registry answers
	// both "is the copy seated" and "is this seat the acquisition".
	token := &seatToken{serial: seatSerial.Add(1)}
	activeSeats.CompareAndSwap(key, seatClaim{}, token)
	releaseCopy, err := w.acquireCopy(ctx, req.CopyID)
	if err != nil {
		releaseSeatClaim(key, token)
		return nil, err
	}
	held := false
	defer func() {
		if !held {
			releaseCopy()
			releaseSeatClaim(key, token)
		}
	}()
	// The path of the workspace must still name the physical root this
	// handle holds.
	if err := w.verifyRoot(); err != nil {
		return nil, err
	}
	// The copy state and the thread expectation are checked under the
	// project lock, against the refreshed ledger. The ledger holds the
	// truth about which root a copy belongs to.
	if err := w.withProject(ctx, func(idx *index) error {
		return w.checkSeatState(idx, req)
	}); err != nil {
		return nil, err
	}
	// The copy must also be one of the copies this root registered in the
	// physical index.
	if err := w.checkCopyListed(req.CopyID); err != nil {
		return nil, err
	}
	held = true
	return &Seat{
		copyID:    req.CopyID,
		identity:  w.rootID,
		mode:      mode,
		workspace: w,
		token:     token,
		release: func() {
			releaseCopy()
			releaseSeatClaim(key, token)
		},
	}, nil
}

// Release gives the seat back. The copy lock is released and the physical
// copy is free for the next run.
func (s *Seat) Release(ctx context.Context) error {
	s.once.Do(func() {
		if s.release != nil {
			s.release()
		}
	})
	return nil
}

// CopyID returns the copy the seat holds.
func (s *Seat) CopyID() string { return s.copyID }

// Mode returns what the run will do with the copy.
func (s *Seat) Mode() string { return s.mode }

// Identity returns the physical identity the seat is bound to.
func (s *Seat) Identity() RootIdentity { return s.identity }

// verifyRoot checks that the path of the workspace still names the
// physical root this handle holds.
//
// The held descriptor is the proof: a directory that was replaced under the
// same path has another identity, and a tree that was copied over the path
// carries the marker of the original but is another object.
func (w *Workspace) verifyRoot() error {
	canonical, identity, fsID, err := resolveRootPath(w.path)
	if err != nil {
		return err
	}
	if canonical != w.registration.CanonicalPath {
		return fmt.Errorf("fileversion: the root %s is now %s: %w",
			w.registration.CanonicalPath, canonical, ErrRootChanged)
	}
	if identity != w.rootID {
		return fmt.Errorf("fileversion: the root %s was replaced: %w", canonical, ErrRootChanged)
	}
	if fsID != w.registration.FsID {
		return fmt.Errorf("fileversion: the root %s moved to another filesystem: %w", canonical, ErrRootChanged)
	}
	marker, err := readRootMarker(canonical)
	if err != nil {
		return fmt.Errorf("fileversion: the root %s has no marker: %w", canonical, ErrRootChanged)
	}
	if marker != w.registration.MarkerID {
		return fmt.Errorf("fileversion: the root %s carries another marker: %w", canonical, ErrRootChanged)
	}
	return nil
}

// checkSeatState checks the copy state and the thread expectation of a seat
// request against the ledger.
func (w *Workspace) checkSeatState(idx *index, req AdmissionRequest) error {
	state, ok := idx.ext.copies[req.CopyID]
	if !ok {
		return fmt.Errorf("fileversion: the copy %q is not registered: %w", req.CopyID, ErrNotFound)
	}
	// A copy has one registered physical identity. The copy must belong
	// to the root this handle holds; a copy of another root is never
	// seated here, whatever the caller asks for.
	if err := w.checkCopyRoot(state); err != nil {
		return err
	}
	if req.Expect != nil {
		want := *req.Expect
		if want.CopyID != "" && want.CopyID != req.CopyID {
			return fmt.Errorf("fileversion: the expectation names the copy %q: %w", want.CopyID, ErrInvalid)
		}
		if want.ExpectedGeneration != 0 && want.ExpectedGeneration != state.Generation {
			return fmt.Errorf("fileversion: the copy %q is at generation %d: %w",
				req.CopyID, state.Generation, ErrGenerationChanged)
		}
		if want.ExpectedLine != 0 && want.ExpectedLine != state.Line {
			return fmt.Errorf("fileversion: the copy %q is on line %v: %w",
				req.CopyID, state.Line, ErrBindingConfirmationRequired)
		}
	}
	if req.Thread.ThreadID != "" {
		recorded, ok := idx.ext.threads[threadKey(req.Thread)]
		if ok && recorded.ExpectedGeneration != state.Generation {
			return fmt.Errorf("fileversion: the thread expects generation %d: %w",
				recorded.ExpectedGeneration, ErrGenerationChanged)
		}
	}
	return nil
}

// checkCopyRoot checks that the copy is registered to the physical root
// this handle holds.
func (w *Workspace) checkCopyRoot(state *copyState) error {
	if state.Registration.RegistrationID != w.registration.RegistrationID {
		return fmt.Errorf("fileversion: the copy %q is registered to the root %q, not to %s: %w",
			state.CopyID, state.Registration.CanonicalPath, w.registration.CanonicalPath, ErrRootChanged)
	}
	registered, ok := parseIdentity(state.Registration.PersistentRootHandle)
	if !ok {
		return fmt.Errorf("fileversion: the copy %q has no usable root handle: %w", state.CopyID, ErrCorruptLog)
	}
	if registered != w.rootID {
		return fmt.Errorf("fileversion: the copy %q is registered to another root: %w", state.CopyID, ErrRootChanged)
	}
	return nil
}

// checkCopyListed checks that the copy is one of the copies the root
// registered in the physical index.
//
// The registry file is published by a rename, so a read without the
// registry lock still sees one whole file. The check refuses when the list
// does not name the copy.
func (w *Workspace) checkCopyListed(copyID string) error {
	copies, err := w.registry.copyIDs(w.registration.RegistrationID)
	if err != nil {
		return err
	}
	if !slices.Contains(copies, copyID) {
		return fmt.Errorf("fileversion: the copy %q is not registered for the root %s: %w",
			copyID, w.registration.CanonicalPath, ErrNotFound)
	}
	return nil
}

// threadKey names one durable conversation in the projection.
func threadKey(thread ThreadRef) string {
	return thread.StoreNamespace + "\x00" + thread.ThreadID
}

// seatClaim is the bare claim of a copy: the copy is seated, and the
// seat that seated it holds a token in place of the bare claim.
type seatClaim struct{}

// claimSeat takes the claim of a physical copy in this process.
func claimSeat(key seatKey) error {
	if _, loaded := activeSeats.LoadOrStore(key, seatClaim{}); loaded {
		return fmt.Errorf("fileversion: the copy %q is already owned by a run: %w", key.copyID, ErrBusy)
	}
	return nil
}

// releaseSeat gives the claim of a physical copy back.
func releaseSeat(key seatKey) {
	activeSeats.Delete(key)
}

// releaseSeatClaim gives the claim back only while it still holds the
// token it was given: a claim that another acquisition replaced is not
// this one's to release.
func releaseSeatClaim(key seatKey, token *seatToken) {
	activeSeats.CompareAndDelete(key, token)
}

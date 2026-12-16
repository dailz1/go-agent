package fileversion

import (
	"context"
	"fmt"
)

// The launch gate of a program attempt.
//
// The credential of an attempt is redeemed once. The redemption is the
// program_start record: it is committed under the project lock before any
// side effect of the program, and it names the intent the credential was
// issued for, the holder that issued it and the copy it runs on.
//
// The retirement of an attempt is the other half of the gate. An unused
// credential is retired by comparison; a redeemed attempt retires only
// with a sealed and drained proof. The dirty duty, the pinned pre-images
// and the material that still needs reconciliation survive the
// retirement.

// ProgramStartRequest is the request that redeems the credential of one
// attempt.
type ProgramStartRequest struct {
	// Obligation names the duty the attempt belongs to.
	Obligation ObligationID

	// IntentOp names the operation that owns the intent of the attempt.
	IntentOp OperationID

	// Credential is the credential the attempt redeems.
	Credential ProgramCredential

	// Owner is the holder the credential was issued for.
	Owner Owner

	// Copy is the copy the attempt runs on.
	Copy CopyState

	// Action is "export", "inPlace" or "load".
	Action string

	// ArmID names the arm of the adapter that runs the attempt.
	ArmID string
}

// ProgramStartOutcome is the result of one redemption.
type ProgramStartOutcome struct {
	// Started reports that the credential was redeemed.
	Started bool

	// Credential is the credential the attempt redeemed.
	Credential ProgramCredential
}

// StartProgram redeems the credential of one attempt at the launch gate.
//
// The redemption is atomic: the record is committed under the project
// lock and the credential is marked consumed before the program runs. A
// second redemption, a replayed receipt of an earlier attempt and a start
// after the retirement are all refused, and none of them changes the
// ledger.
func (s *Seat) StartProgram(ctx context.Context, req ProgramStartRequest) (ProgramStartOutcome, error) {
	w := s.workspace
	if w == nil {
		return ProgramStartOutcome{}, fmt.Errorf("fileversion: the seat holds no workspace: %w", ErrInvalid)
	}
	if req.IntentOp == "" {
		return ProgramStartOutcome{}, fmt.Errorf("fileversion: the start names no intent: %w", ErrInvalid)
	}
	if req.Credential.CredentialID == "" {
		return ProgramStartOutcome{}, fmt.Errorf("fileversion: the start names no credential: %w", ErrInvalid)
	}
	var out ProgramStartOutcome
	err := w.withProject(ctx, func(idx *index) error {
		intent, err := idx.intentOf(string(req.IntentOp))
		if err != nil {
			return err
		}
		op := OperationID(string(req.IntentOp) + ":start")
		// The credential of an attempt is redeemed once. The retry of
		// the same start answers with the original outcome and starts
		// nothing: an old receipt never authorizes a second launch.
		if redeemed, ok := idx.ext.consumed[req.Credential.CredentialID]; ok {
			if _, found := idx.receipts[receiptKey{string(op), "program_start"}]; found {
				out.Credential = intent.credential
				return nil
			}
			return fmt.Errorf("fileversion: the credential %q was redeemed by the attempt %q: %w",
				req.Credential.CredentialID, redeemed, ErrInvalid)
		}
		ask := &ProgramStartAsk{
			Project: w.project, Obligation: req.Obligation, AttemptOp: req.IntentOp,
			CredentialID: req.Credential.CredentialID, IssuedOwner: req.Owner,
			Copy: req.Copy, Action: req.Action, ArmID: req.ArmID,
		}
		if _, err := w.appendProgramRecord(op, ask,
			&ProgramStartOut{AtUTCns: timeNow().UnixNano()}, nil); err != nil {
			return err
		}
		out = ProgramStartOutcome{Started: true, Credential: intent.credential}
		return nil
	})
	if err != nil {
		return ProgramStartOutcome{}, err
	}
	return out, nil
}

// ProgramRetireRequest is the request that retires one attempt.
type ProgramRetireRequest struct {
	// Obligation names the duty the attempt belongs to.
	Obligation ObligationID

	// AttemptOp names the operation that owns the attempt: the start
	// that redeemed the credential, or the intent that issued it.
	AttemptOp OperationID

	// CredentialID names the credential the attempt retires.
	CredentialID string

	// Copy is the copy the attempt ran on.
	Copy CopyState

	// Owner is the holder that owns the attempt.
	Owner Owner

	// Reason is "neverStarted", "failedStopped" or "superseded".
	Reason string

	// Proof is the stop proof of a redeemed attempt. It is required
	// when the credential was redeemed.
	Proof *RecordRef
}

// RetireProgram retires one attempt.
//
// An unused credential is retired by comparison under the same lock that
// issued it. A redeemed attempt retires only with a sealed and drained
// proof: the writers of the program stopped and the write set was
// drained. The dirty duty, the pinned pre-images and the material that
// still needs reconciliation survive the retirement.
func (s *Seat) RetireProgram(ctx context.Context, req ProgramRetireRequest) error {
	w := s.workspace
	if w == nil {
		return fmt.Errorf("fileversion: the seat holds no workspace: %w", ErrInvalid)
	}
	if req.AttemptOp == "" || req.CredentialID == "" {
		return fmt.Errorf("fileversion: the retirement names no attempt or no credential: %w", ErrInvalid)
	}
	err := w.withProject(ctx, func(idx *index) error {
		ask := &ProgramRetireAsk{
			Project: w.project, Obligation: req.Obligation, AttemptOp: req.AttemptOp,
			CredentialID: req.CredentialID, Copy: req.Copy, Owner: req.Owner,
			Reason: req.Reason, ProofRef: req.Proof,
		}
		op := OperationID(string(req.AttemptOp) + ":retire")
		_, err := w.appendProgramRecord(op, ask,
			&ProgramRetireOut{AtUTCns: timeNow().UnixNano()}, nil)
		return err
	})
	return err
}

// The states an attempt can be in.
const (
	// programAttemptUnused is an attempt whose credential was never
	// redeemed.
	programAttemptUnused = "unused"

	// programAttemptRunning is an attempt that was redeemed and whose
	// result is not known yet.
	programAttemptRunning = "running"

	// programAttemptVerified is an attempt whose save was verified. The
	// protected bytes are kept until the paired commit.
	programAttemptVerified = "verified"

	// programAttemptPaired is an attempt whose verified save was
	// committed in a paired savepoint.
	programAttemptPaired = "paired"

	// programAttemptRetired is an attempt that was retired.
	programAttemptRetired = "retired"

	// programAttemptUnknown is an attempt whose state cannot be
	// established: the program was lost, or it never knew the attempt.
	programAttemptUnknown = "unknown"
)

// ProgramAttemptState is the state of one attempt of a save.
//
// The state answers the question a reopening asks: may the attempt be
// started again, may its bytes be reused, or is it pending?
type ProgramAttemptState struct {
	// CredentialID names the credential of the attempt.
	CredentialID string

	// State is one of the attempt states.
	State string

	// DirtyVersion is the dirty version the attempt carries.
	DirtyVersion uint64

	// Tree is the tree of the verified export, empty when the attempt
	// was not verified.
	Tree string

	// Receipt is the receipt of the verified save, empty when the
	// attempt was not verified.
	Receipt *ProgramReceipt
}

// ProgramAttempt reports the state of one attempt of a save.
//
// Before the intent was confirmed no launch was authorized. After the
// intent but before the redemption the credential is still unused and may
// be revoked. After the redemption the attempt is the same attempt, and
// its state is asked for instead of a new one. After the verified save
// the protected bytes are reused when the duty and the version still
// match. After the paired commit the old receipt is returned.
func (w *Workspace) ProgramAttempt(ctx context.Context, obligation ObligationID, credentialID string) (ProgramAttemptState, error) {
	var out ProgramAttemptState
	var receiptBlob string
	err := w.withProject(ctx, func(idx *index) error {
		out = ProgramAttemptState{CredentialID: credentialID, State: programAttemptUnknown}
		attempt, ok := idx.attemptOf(credentialID)
		if !ok {
			return nil
		}
		out.DirtyVersion = attempt.dirtyVersion
		if attempt.retired {
			out.State = programAttemptRetired
			return nil
		}
		if attempt.verified == "" {
			if attempt.consumed {
				out.State = programAttemptRunning
			} else {
				out.State = programAttemptUnused
			}
			return nil
		}
		receiptBlob = attempt.receiptBlob
		out.State = programAttemptVerified
		// The paired commit that carries the receipt pairs the attempt,
		// and its old receipt is the answer.
		if attempt.paired {
			out.State = programAttemptPaired
		}
		// The duty that closed pairs the attempts it owns.
		if duty, ok := idx.ext.obligations[string(attempt.obligation)]; ok && duty.Finished {
			out.State = programAttemptPaired
		}
		return nil
	})
	if err != nil {
		return ProgramAttemptState{}, err
	}
	if receiptBlob != "" {
		receipt, err := w.readProgramReceipt(receiptBlob)
		if err != nil {
			return ProgramAttemptState{}, err
		}
		out.Receipt = &receipt
		out.Tree = receipt.ActualHash
	}
	return out, nil
}

// readProgramReceipt reads the receipt of a verified save back.
//
// The receipt is the content object the verified save pinned, so the
// receipt of the attempt is the one that was verified and not one the
// program reported later.
func (w *Workspace) readProgramReceipt(blob string) (ProgramReceipt, error) {
	var receipt ProgramReceipt
	data, err := w.captureBlob(blob)
	if err != nil {
		return receipt, err
	}
	if err := decodeCanonicalShape(data, &receipt); err != nil {
		return receipt, fmt.Errorf("fileversion: decode the receipt of the program: %w", err)
	}
	return receipt, nil
}

// programAttemptState is the folded state of one attempt of a save.
type programAttemptState struct {
	// dirtyVersion is the dirty version the attempt carries.
	dirtyVersion uint64

	// consumed reports that the credential was redeemed.
	consumed bool

	// retired reports that the attempt was retired.
	retired bool

	// verified is the operation that verified the save.
	verified string

	// paired reports that the verified save was committed in a paired
	// savepoint.
	paired bool

	// receiptBlob is the content object of the receipt of the verified
	// save.
	receiptBlob string

	// obligation is the duty the attempt belongs to.
	obligation ObligationID
}

// attemptOf returns the folded state of the attempt a credential names.
//
// The attempts are folded from the records of the program lane: the
// intent issues the credential, the start redeems it, the retirement
// ends it and the verified save keeps its bytes.
func (idx *index) attemptOf(credentialID string) (programAttemptState, bool) {
	var found programAttemptState
	seen := false
	for key, r := range idx.receipts {
		switch key.step {
		case "save_intent":
			var ask SaveIntentAsk
			if err := decodeCanonicalShape(r.ask, &ask); err != nil {
				continue
			}
			if ask.Credential.CredentialID != credentialID {
				continue
			}
			found.dirtyVersion = ask.High
			seen = true
		case "program_start":
			var ask ProgramStartAsk
			if err := decodeCanonicalShape(r.ask, &ask); err != nil {
				continue
			}
			if ask.CredentialID != credentialID {
				continue
			}
			found.consumed = true
			seen = true
		case "program_retire":
			var ask ProgramRetireAsk
			if err := decodeCanonicalShape(r.ask, &ask); err != nil {
				continue
			}
			if ask.CredentialID != credentialID {
				continue
			}
			found.retired = true
			seen = true
		case "save_verified":
			var ask SaveVerifiedAsk
			if err := decodeCanonicalShape(r.ask, &ask); err != nil {
				continue
			}
			if ask.Credential.CredentialID != credentialID {
				continue
			}
			found.verified = key.op
			found.receiptBlob = ask.ReceiptBlob
			found.obligation = ask.Obligation
			seen = true
		case "obligation_finish":
			// The paired commit closes the duty of the run, and the
			// program of that run is saved under the boundary duty: the
			// attempt is paired when the paired commit carries its
			// receipt.
			var ask ObligationFinishAsk
			if err := decodeCanonicalShape(r.ask, &ask); err != nil {
				continue
			}
			for _, receipt := range ask.ProgramReceipts {
				if receipt.Credential.CredentialID != credentialID {
					continue
				}
				found.paired = true
				seen = true
				break
			}
		}
	}
	return found, seen
}

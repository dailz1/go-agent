package main

// The state of the attempts of the fake program.

import (
	"context"

	"github.com/dailz1/go-agent/fileversion"
)

// Status reports the live state of an instance or of an attempt.
//
// The report has no side effect: it never touches the program and never
// changes the resident state. An attempt the program never started is
// unused, and a program that is gone answers unknown.
func (p *Program) Status(ctx context.Context, query fileversion.ProgramQuery) (fileversion.ProgramStatus, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	state := fileversion.ProgramStateUnknown
	switch {
	case p.closed || p.endedState():
		state = fileversion.ProgramStateUnknown
	case query.AttemptOp != "":
		if attempt, ok := p.attempts[string(query.AttemptOp)]; ok {
			state = attempt
		} else {
			state = fileversion.ProgramStateUnused
		}
	case len(p.order) > 0:
		state = p.attempts[p.order[len(p.order)-1]]
	default:
		state = fileversion.ProgramStateUnused
	}
	return fileversion.ProgramStatus{
		InstanceID:           p.Config.InstanceID,
		EngineeringProjectID: p.Config.EngineeringProjectID,
		State:                state,
		OpenedHash:           p.Config.LoadedHash,
		HasUnsavedChanges:    false,
		OperationID:          query.AttemptOp,
	}, nil
}

// endedState reports whether the program process is gone.
func (p *Program) endedState() bool {
	select {
	case <-p.ended:
		return true
	default:
		return false
	}
}

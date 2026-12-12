package main

// The exchange of the fake program: the commands the adapter sends, the
// events the program answers and the reports the adapter builds from them.

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/dailz1/go-agent/fileversion"
)

// exchange sends one command to the program and reads its events.
//
// The program answers WROTE with the file list of an export, READY when it
// stops at a barrier, DONE with the outcome of the command and MAY_EXIT
// when it has nothing left to do.
func (p *Program) exchange(command string) (fileversion.ProgramFiles, error) {
	if err := p.writeLine(command); err != nil {
		return fileversion.ProgramFiles{}, err
	}
	var manifest fileversion.ProgramFiles
	for {
		line, err := p.readLine()
		if err != nil {
			return fileversion.ProgramFiles{}, err
		}
		switch {
		case strings.HasPrefix(line, "WROTE "):
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "WROTE ")), &manifest); err != nil {
				return fileversion.ProgramFiles{}, fmt.Errorf("the program reported a file list that does not decode: %w", err)
			}
		case strings.HasPrefix(line, "READY "):
			if err := p.release(Barrier(strings.TrimPrefix(line, "READY "))); err != nil {
				return fileversion.ProgramFiles{}, err
			}
		case strings.HasPrefix(line, "DONE "):
			outcome := strings.TrimPrefix(line, "DONE ")
			if outcome != "complete" {
				return fileversion.ProgramFiles{}, fmt.Errorf("the program answered %q", outcome)
			}
			return manifest, nil
		case line == "MAY_EXIT":
		}
	}
}

// release lets the program continue past its barrier.
//
// The hook of the caller runs first and may block: the program stays at
// the barrier until the hook returns.
func (p *Program) release(at Barrier) error {
	if p.Config.OnBarrier != nil {
		p.Config.OnBarrier(at)
	}
	return p.writeLine("GO")
}

// saveReceipt builds the report of the save.
//
// The tree of the report is the tree the program reported: the host reads
// the exported bytes back and rebuilds the tree before it believes it.
func (p *Program) saveReceipt(req fileversion.SaveRequest, manifest fileversion.ProgramFiles) fileversion.SaveReceipt {
	receipt := fileversion.ProgramReceipt{
		Credential:                 req.Credential,
		Action:                     req.Mode,
		ActualInstanceID:           p.Config.InstanceID,
		ActualEngineeringProjectID: p.Config.EngineeringProjectID,
		ActualDirtyVersion:         req.Credential.DirtyVersion,
		Outcome:                    "complete",
		FilesTree:                  manifest.Tree,
		ActualHash:                 manifest.Tree,
		InstanceStateRevision:      1,
	}
	p.faulted(&receipt)
	return fileversion.SaveReceipt(receipt)
}

// loadReceipt builds the report of the load.
func (p *Program) loadReceipt(req fileversion.LoadRequest) fileversion.LoadReceipt {
	receipt := fileversion.ProgramReceipt{
		Credential:                 req.Credential,
		Action:                     "load",
		ActualInstanceID:           p.Config.InstanceID,
		ActualEngineeringProjectID: p.Config.EngineeringProjectID,
		ActualDirtyVersion:         req.Credential.DirtyVersion,
		Outcome:                    "complete",
		FilesTree:                  req.Credential.ExpectedHash,
		ActualHash:                 req.Credential.ExpectedHash,
		InstanceStateRevision:      1,
	}
	p.faulted(&receipt)
	return fileversion.LoadReceipt{
		ProgramReceipt:    receipt,
		OpenedHash:        receipt.ActualHash,
		HasUnsavedChanges: false,
		OperationState:    "complete",
	}
}

// faulted applies the injected failure to the report.
func (p *Program) faulted(receipt *fileversion.ProgramReceipt) {
	switch p.Config.Fault {
	case FaultWrongInstance:
		receipt.ActualInstanceID = "prog-other"
	case FaultWrongProject:
		receipt.ActualEngineeringProjectID = "eng-other"
	case FaultWrongRoot:
		receipt.Credential.Copy.RegistrationID = "reg-other"
	case FaultWrongHash:
		receipt.ActualHash = strings.Repeat("0", 64)
	case FaultWrongDirtyVersion:
		receipt.ActualDirtyVersion++
	}
}

// writeLine sends one line to the program.
func (p *Program) writeLine(line string) error {
	if err := p.commands.SetWriteDeadline(time.Now().Add(p.Config.Deadline)); err != nil {
		return err
	}
	_, err := p.commands.WriteString(line + "\n")
	return err
}

// readLine reads one line from the program.
func (p *Program) readLine() (string, error) {
	if err := p.events.SetReadDeadline(time.Now().Add(p.Config.Deadline)); err != nil {
		return "", err
	}
	line, err := p.reader.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(line, "\n"), nil
}

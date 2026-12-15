package main

// The program side of the fake: the process that holds the resident state
// and answers the adapter over the pipes.
//
// The protocol is line based. The adapter sends EXPORT, INPLACE, LOAD or
// GO; the program answers WROTE with the file list of an export, READY
// when it stops at a barrier, DONE with the outcome of the command and
// MAY_EXIT when it has nothing left to do.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dailz1/go-agent/fileversion"
)

// programScript is what the fake program does when it is asked.
type programScript struct {
	// Files are the files of the program, in path order.
	Files []fileversion.ProgramFile

	// Resident is the directory the resident files live in.
	Resident string

	// Barrier is the point the program stops at, empty for none.
	Barrier Barrier

	// Fault is the failure the program injects, empty for none.
	Fault Fault

	// Deadline bounds one exchange with the adapter.
	Deadline time.Duration

	// LoadedHash is the content hash the program has open. It is empty
	// when the program accepts any target.
	LoadedHash string

	// OnEvent is called when the program writes an event. The empty event
	// means that the program closed the pipe of its events.
	OnEvent func(event string)
}

// programProcess is the program side of one exchange.
type programProcess struct {
	// Commands is the pipe the adapter writes its commands to.
	Commands *os.File

	// Events is the pipe the program writes its events to.
	Events *os.File

	// Script is what the program does when it is asked.
	Script programScript

	// reader reads the commands of the adapter.
	reader *bufio.Reader
}

// run is the loop of the program.
//
// The loop reads one command at a time. A barrier stops the loop until the
// adapter answers GO, and a fault ends the loop early.
func (p *programProcess) run() error {
	defer p.closeEvents()
	for {
		line, err := p.readCommand()
		if err != nil {
			return err
		}
		switch {
		case strings.HasPrefix(line, "EXPORT "):
			err = p.export(strings.TrimPrefix(line, "EXPORT "), false)
		case strings.HasPrefix(line, "INPLACE "):
			err = p.export(strings.TrimPrefix(line, "INPLACE "), true)
		case strings.HasPrefix(line, "LOAD "):
			err = p.load(strings.TrimPrefix(line, "LOAD "))
		case line == "EXIT":
			return nil
		default:
			err = fmt.Errorf("the program does not know the command %q", line)
		}
		if err != nil {
			return err
		}
	}
}

// export writes the file list of the program into the directory and reports
// it.
//
// The barrier before the replacement holds the program while it is about to
// replace a file, the barrier after the export holds it after it wrote the
// files, and the faults end the program before it answers.
func (p *programProcess) export(dir string, inPlace bool) error {
	if p.Script.Fault == FaultProcessLost {
		return p.closeEvents()
	}
	if inPlace && p.Script.Barrier == BarrierBeforeReplace {
		if err := p.barrier(BarrierBeforeReplace); err != nil {
			return err
		}
	}
	files, err := p.writeFiles(dir)
	if err != nil {
		return err
	}
	tree, err := fileversion.ProgramFileTree(files)
	if err != nil {
		return err
	}
	manifest, err := json.Marshal(fileversion.ProgramFiles{Files: files, Tree: tree})
	if err != nil {
		return err
	}
	if err := p.answer("WROTE " + string(manifest)); err != nil {
		return err
	}
	if p.Script.Barrier == BarrierAfterExport {
		if err := p.barrier(BarrierAfterExport); err != nil {
			return err
		}
	}
	if p.Script.Fault == FaultCrash {
		return p.closeEvents()
	}
	if p.Script.Fault == FaultLateReceipt {
		return p.wait()
	}
	if err := p.answer("DONE complete"); err != nil {
		return err
	}
	return p.answer("MAY_EXIT")
}

// wait blocks until the adapter closes the pipes.
//
// The fault of a late receipt leaves the program silent: the adapter runs
// into its own deadline instead of getting an answer.
func (p *programProcess) wait() error {
	if err := p.Commands.SetReadDeadline(time.Time{}); err != nil {
		return err
	}
	_, err := p.reader.ReadString('\n')
	return err
}

// load opens the target of the command.
//
// The program answers with the hash it has open. A target it does not hold
// ends the attempt without an answer.
func (p *programProcess) load(target string) error {
	if p.Script.LoadedHash != "" && target != p.Script.LoadedHash {
		return p.answer("DONE failed")
	}
	if p.Script.Barrier == BarrierDuringLoad {
		if err := p.barrier(BarrierDuringLoad); err != nil {
			return err
		}
	}
	if p.Script.Barrier == BarrierBeforeConfirm {
		if err := p.barrier(BarrierBeforeConfirm); err != nil {
			return err
		}
	}
	if err := p.answer("DONE complete"); err != nil {
		return err
	}
	return p.answer("MAY_EXIT")
}

// barrier stops the program until the adapter releases it.
func (p *programProcess) barrier(at Barrier) error {
	if err := p.answer("READY " + string(at)); err != nil {
		return err
	}
	line, err := p.readCommand()
	if err != nil {
		return err
	}
	if line != "GO" {
		return fmt.Errorf("the program expected a release, got %q", line)
	}
	return nil
}

// writeFiles writes the file list of the program into the directory and
// returns the list it wrote.
//
// The bytes of a file are the ones the program holds: the bytes of its
// resident file when the user changed it, and the scripted content
// otherwise. The list names the bytes it wrote, so an export and the
// edit it saves agree. The fault of a stale pre-image writes other bytes
// than the list names, so the pre-image the program reported does not
// match the disk.
func (p *programProcess) writeFiles(dir string) ([]fileversion.ProgramFile, error) {
	out := make([]fileversion.ProgramFile, 0, len(p.Script.Files))
	for _, file := range p.Script.Files {
		content := p.residentContent(file.Path)
		if p.Script.Fault == FaultQueuedImageChanged {
			content = []byte("changed " + file.Path)
		}
		path := filepath.Join(dir, filepath.FromSlash(file.Path))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(path, content, 0o644); err != nil {
			return nil, err
		}
		out = append(out, fileversion.ProgramFile{
			Path: file.Path, Size: uint64(len(content)), Mode: 0o644,
			ContentID: fileversion.ContentID(content),
		})
	}
	return out, nil
}

// residentContent is the state of one file of the program: the bytes of
// its resident file when the directory holds one, and the scripted
// content otherwise.
func (p *programProcess) residentContent(path string) []byte {
	if p.Script.Resident != "" {
		if content, err := os.ReadFile(filepath.Join(p.Script.Resident, filepath.FromSlash(path))); err == nil {
			return content
		}
	}
	return programContent(path)
}

// readCommand reads one command of the adapter.
func (p *programProcess) readCommand() (string, error) {
	if err := p.Commands.SetReadDeadline(time.Now().Add(p.Script.Deadline)); err != nil {
		return "", err
	}
	line, err := p.reader.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(line, "\n"), nil
}

// answer writes one event to the adapter.
//
// The event is published to the observer of the program as well, so a
// caller can see what the program wrote while the adapter is busy.
func (p *programProcess) answer(event string) error {
	if err := p.Events.SetWriteDeadline(time.Now().Add(p.Script.Deadline)); err != nil {
		return err
	}
	if _, err := p.Events.WriteString(event + "\n"); err != nil {
		return err
	}
	p.publish(event)
	return nil
}

// closeEvents closes the pipe of the events and reports the end of the
// stream.
func (p *programProcess) closeEvents() error {
	err := p.Events.Close()
	p.publish("")
	return err
}

// publish reports one event of the program to its observer.
func (p *programProcess) publish(event string) {
	if p.Script.OnEvent != nil {
		p.Script.OnEvent(event)
	}
}

// programContent is the content of one file of the program.
func programContent(path string) []byte {
	return []byte("resident " + path)
}

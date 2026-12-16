package fileversion

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sourceBarrierFS runs a probe when a source file is opened.
type sourceBarrierFS struct {
	fsys
	source string
	probe  func() error
}

func (f *sourceBarrierFS) OpenFile(path string, flag int, perm os.FileMode) (file, error) {
	fd, err := f.fsys.OpenFile(path, flag, perm)
	if err != nil {
		return nil, err
	}
	if path == f.source && f.probe != nil {
		if err := f.probe(); err != nil {
			fd.Close()
			return nil, err
		}
	}
	return fd, nil
}

// durabilityProbeFS records the order of the durable steps.

// durabilityProbeFS records the order of the durable steps.
type durabilityProbeFS struct {
	fsys
	root  string
	store *Store
	trace []string
}

func (f *durabilityProbeFS) logPath() string { return filepath.Join(f.root, logName) }

func (f *durabilityProbeFS) OpenFile(path string, flag int, perm os.FileMode) (file, error) {
	fd, err := f.fsys.OpenFile(path, flag, perm)
	if err != nil {
		return nil, err
	}
	return &durabilityProbeFile{file: fd, probe: f, path: path}, nil
}

func (f *durabilityProbeFS) OpenDir(path string) (file, error) {
	fd, err := f.fsys.OpenDir(path)
	if err != nil {
		return nil, err
	}
	return &durabilityProbeFile{file: fd, probe: f, path: path}, nil
}

func (f *durabilityProbeFS) Link(src, dst string) error {
	f.trace = append(f.trace, "link:"+dst)
	return f.fsys.Link(src, dst)
}

type durabilityProbeFile struct {
	file
	probe *durabilityProbeFS
	path  string
}

func (f *durabilityProbeFile) WriteAt(p []byte, off int64) (int, error) {
	if f.path == f.probe.logPath() {
		f.probe.trace = append(f.probe.trace, "write:log")
	}
	return f.file.WriteAt(p, off)
}

func (f *durabilityProbeFile) Sync() error {
	if f.path == f.probe.logPath() {
		next := 0
		if f.probe.store != nil {
			next = int(f.probe.store.idx.nextNode)
		}
		f.probe.trace = append(f.probe.trace, fmt.Sprintf("sync:log:next=%d", next))
		return f.file.Sync()
	}
	f.probe.trace = append(f.probe.trace, "sync:"+f.path)
	return f.file.Sync()
}

// traceIndex finds the first entry with the given prefix.

// traceIndex finds the first entry with the given prefix.
func traceIndex(trace []string, prefix string) int {
	for i, entry := range trace {
		if strings.HasPrefix(entry, prefix) {
			return i
		}
	}
	return -1
}

func TestCommitNode_StagesOutsideLock(t *testing.T) {
	s := logRepo(t, osFS{})
	other, err := Open(t.Context(), s.root)
	requireOK(t, err)
	t.Cleanup(func() { _ = other.Close() })
	source := filepath.Join(t.TempDir(), "source.txt")
	requireOK(t, os.WriteFile(source, []byte("payload"), 0o600))

	held := false
	s.fs = &sourceBarrierFS{fsys: s.fs, source: source, probe: func() error {
		release, err := other.lockExclusiveNB()
		if err != nil {
			held = true
			return nil
		}
		release()
		return nil
	}}
	_, err = s.CommitNode(t.Context(), "op:staged", NodeRequest{
		NewLine: "main",
		Changes: []Change{{Path: "a.txt", Src: Source{Path: source}, Hash: contentHash([]byte("payload"))}},
	})
	requireOK(t, err)
	if held {
		t.Fatal("the project lock was held while the source was read")
	}
}

func TestCommitNode_RetryAfterParentDeleted(t *testing.T) {
	s := logRepo(t, osFS{})
	source := filepath.Join(t.TempDir(), "source.txt")
	requireOK(t, os.WriteFile(source, []byte("payload"), 0o600))
	change := Change{Path: "a.txt", Src: Source{Path: source}, Hash: contentHash([]byte("payload"))}
	first := commitNode(t, s, "op:1", NodeRequest{NewLine: "main", Changes: []Change{change}})
	second := commitNode(t, s, "op:2", NodeRequest{Line: first.Line, Parent: first.ID, Changes: []Change{change}})
	injectDelete(t, s, []NodeID{first.ID})
	requireOK(t, os.Remove(source))

	request := NodeRequest{Line: first.Line, Parent: first.ID, Changes: []Change{change}}
	again, err := s.CommitNode(t.Context(), "op:2", request)
	requireOK(t, err)
	if again != second {
		t.Fatalf("retry = %+v, want %+v", again, second)
	}
	request.Changes[0].Mode = 0o644
	_, err = s.CommitNode(t.Context(), "op:2", request)
	requireError(t, err, ErrOperationMismatch)
}

func TestCommitNode_DurabilityOrder(t *testing.T) {
	s := logRepo(t, osFS{})
	probe := &durabilityProbeFS{fsys: s.fs, root: s.root}
	handle, err := Open(t.Context(), s.root, withFS(probe))
	requireOK(t, err)
	t.Cleanup(func() { _ = handle.Close() })
	probe.store = handle
	probe.trace = nil

	_, err = handle.CommitNode(t.Context(), "op:durable", NodeRequest{
		NewLine: "main",
		Changes: []Change{blobChange("a.txt", "one", 0o644)},
	})
	requireOK(t, err)
	trace := probe.trace
	link := traceIndex(trace, "link:")
	if link < 0 {
		t.Fatalf("no object was linked: %q", trace)
	}
	sync := -1
	for i := link + 1; i < len(trace); i++ {
		if strings.HasPrefix(trace[i], "sync:") {
			sync = i
			break
		}
	}
	write := traceIndex(trace, "write:log")
	logSync := traceIndex(trace, "sync:log")
	if sync < 0 || write < sync || logSync < write {
		t.Fatalf("durable order = %q", trace)
	}
	if !strings.HasPrefix(trace[logSync], "sync:log:next=1") {
		t.Fatalf("the in-memory publish ran before the log sync: %q", trace[logSync])
	}
	if handle.idx.nextNode != 2 {
		t.Fatalf("the in-memory publish did not follow the log sync: nextNode=%d", handle.idx.nextNode)
	}
}

func TestCommitNode_HeadMovedBetweenPhases(t *testing.T) {
	s := logRepo(t, osFS{})
	other, err := Open(t.Context(), s.root)
	requireOK(t, err)
	t.Cleanup(func() { _ = other.Close() })
	first := commitNode(t, s, "op:1", NodeRequest{
		NewLine: "main",
		Changes: []Change{blobChange("a.txt", "one", 0o644)},
	})
	source := filepath.Join(t.TempDir(), "source.txt")
	requireOK(t, os.WriteFile(source, []byte("payload"), 0o600))

	published := 0
	s.fs = &sourceBarrierFS{fsys: s.fs, source: source, probe: func() error {
		_, err := other.CommitNode(t.Context(), "op:other", NodeRequest{
			Line:    first.Line,
			Parent:  first.ID,
			Changes: []Change{blobChange("b.txt", "two", 0o644)},
		})
		if err != nil {
			return err
		}
		published = publishedObjects(t, other)
		return nil
	}}
	_, err = s.CommitNode(t.Context(), "op:stale", NodeRequest{
		Line:    first.Line,
		Parent:  first.ID,
		Changes: []Change{{Path: "c.txt", Src: Source{Path: source}, Hash: contentHash([]byte("payload"))}},
	})
	requireError(t, err, ErrLineAdvanced)
	if publishedObjects(t, s) != published {
		t.Fatal("the stale commit published an object")
	}
}

func TestCommitNode_AmbiguousAppendReloads(t *testing.T) {
	s := logRepo(t, osFS{})
	errSync := errors.New("injected log sync error")
	s.logFile = &logFaultFile{file: s.logFile, syncErr: errSync}
	request := NodeRequest{
		NewLine: "main",
		Changes: []Change{blobChange("a.txt", "one", 0o644)},
	}
	_, err := s.CommitNode(t.Context(), "op:ambiguous", request)
	if !errors.Is(err, errSync) {
		t.Fatalf("commit = %v, want the injected error", err)
	}
	if s.idx.nextNode != 2 {
		t.Fatalf("the log was not rescanned: nextNode=%d", s.idx.nextNode)
	}
	again, err := s.CommitNode(t.Context(), "op:ambiguous", request)
	requireOK(t, err)
	if again.ID != 1 {
		t.Fatalf("retry = %+v, want the committed node", again)
	}
}

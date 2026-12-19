package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/dailz1/go-agent/tool"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

const (
	maxDocument = 1 << 20
	maxExcerpt  = 8 << 10
	maxEvidence = 128
)

type captureStore struct {
	dir string
	mu  sync.Mutex
}

type capturedDocument struct {
	Source string
	Text   string
	Kind   manuscript.SourceKind
}

type searchAttempt struct {
	Reason    string `json:"reason"`
	Tool      string `json:"tool,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	Count     int    `json:"count"`
}

func (c *captureStore) StoreCleaned(docID, source, text string) error {
	return c.store(docID, capturedDocument{Source: source, Text: text, Kind: manuscript.SourceWeb})
}

func (c *captureStore) store(id string, doc capturedDocument) error {
	if err := manuscript.ValidSlug(id); err != nil {
		return fmt.Errorf("invalid document ID: %w", err)
	}
	doc.Text = strings.ReplaceAll(doc.Text, "\r\n", "\n")
	if strings.TrimSpace(doc.Source) == "" || len(doc.Text) > maxDocument || !utf8.ValidString(doc.Text) {
		return errors.New("writer: invalid or oversized cleaned document")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	dir := filepath.Join(c.dir, "captured")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(dir, id+".json")
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	prior, err := os.ReadFile(path)
	switch {
	case err == nil:
		if string(prior) != string(raw) {
			return fmt.Errorf("writer: document ID %q already has another capture", id)
		}
		return nil
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	if err := writeFile(path, raw); err != nil {
		return err
	}
	return syncDirectory(c.dir)
}

func (c *captureStore) recordAttempt(file string, attempt searchAttempt) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	path := filepath.Join(c.dir, file)
	raw, err := readOptional(path)
	if err != nil {
		return err
	}
	var previous searchAttempt
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &previous); err != nil {
			return err
		}
	}
	attempt.Count = previous.Count + 1
	attempt.Reason = limitBytes(attempt.Reason)
	attempt.Arguments = limitBytes(attempt.Arguments)
	raw, err = json.Marshal(attempt)
	if err != nil {
		return err
	}
	return writeFile(path, raw)
}

func limitBytes(text string) string {
	return strings.ToValidUTF8(text[:min(len(text), maxExcerpt)], "")
}

type lineSpan struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

func (s lineSpan) extract(text string) ([]string, error) {
	lines := strings.Split(text, "\n")
	if s.Start < 1 || s.End < s.Start || s.End > len(lines) || s.End-s.Start >= 80 {
		return nil, fmt.Errorf("invalid or oversized line span %d-%d", s.Start, s.End)
	}
	picked := lines[s.Start-1 : s.End]
	if len(strings.Join(picked, "\n")) > maxExcerpt {
		return nil, errors.New("excerpt exceeds the byte limit; select fewer lines")
	}
	return picked, nil
}

type evidenceArgs struct {
	Document string `json:"doc_id"`
	lineSpan
}

func (j jobTools) addEvidence(_ context.Context, args evidenceArgs) (*tool.ToolResult, error) {
	if j.state.ActiveJob == nil {
		return tool.NewErrorResult("research job already submitted"), nil
	}
	if err := manuscript.ValidSlug(args.Document); err != nil {
		return tool.NewErrorResult("invalid document ID"), nil
	}
	raw, err := os.ReadFile(filepath.Join(j.dir, "captured", args.Document+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return tool.NewErrorResult("document %q was not captured", args.Document), nil
	}
	if err != nil {
		return nil, err
	}
	var doc capturedDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	lines, err := args.extract(doc.Text)
	if err != nil {
		return tool.NewErrorResult("%v", err), nil
	}
	path := filepath.Join(j.dir, "evidence.json")
	book, err := manuscript.LoadBook(path)
	if err != nil {
		return nil, err
	}
	ev := manuscript.Evidence{
		Kind: doc.Kind, Source: doc.Source, DocDigest: digest([]byte(doc.Text)),
		Locator: fmt.Sprintf("%d-%d", args.Start, args.End),
		Excerpt: strings.Join(lines, "\n"), CollectedAt: j.engine.cfg.Clock.Now(),
	}
	if args.Start == args.End {
		ev.Locator = fmt.Sprint(args.Start)
	}
	id, added, err := book.Add(ev)
	if err != nil {
		return tool.NewErrorResult("%v", err), nil
	}
	if added {
		if book.Len() > maxEvidence {
			return tool.NewErrorResult("evidence book has reached its entry limit"), nil
		}
		if err := book.Save(path); err != nil {
			return nil, err
		}
	}
	return tool.NewTextResult(id), nil
}

func (j jobTools) listEvidence(_ context.Context, _ struct{}) (*tool.ToolResult, error) {
	book, err := manuscript.LoadBook(filepath.Join(j.dir, "evidence.json"))
	if err != nil {
		return nil, err
	}
	var out strings.Builder
	for _, ev := range book.Records() {
		fmt.Fprintf(&out, "%s %s:%s\n", ev.ID, ev.Source, ev.Locator)
	}
	return tool.NewTextResult(out.String()), nil
}

type localArgs struct {
	Path string `json:"path"`
	lineSpan
}

func (j jobTools) localRoot() string {
	if j.state.SourceDir != "" {
		return j.state.SourceDir
	}
	return j.engine.cfg.LocalRoot
}

func (j jobTools) readExcerpt(_ context.Context, args localArgs) (*tool.ToolResult, error) {
	if j.state.ActiveJob == nil {
		return tool.NewErrorResult("research job already submitted"), nil
	}
	root, err := os.OpenRoot(j.localRoot())
	if err != nil {
		return nil, fmt.Errorf("open configured material root: %w", err)
	}
	defer root.Close()
	if !filepath.IsLocal(args.Path) || filepath.Clean(args.Path) != args.Path {
		return tool.NewErrorResult("material path must be a clean relative path"), nil
	}
	path := filepath.Join(j.localRoot(), args.Path)
	info, err := root.Stat(args.Path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxDocument {
		return tool.NewErrorResult("material must be a bounded regular file inside the configured root"), nil
	}
	if !stagingPathAllowed(path, j.engine.cfg.ProtectedPatterns) {
		return tool.NewErrorResult("protected local material cannot be read"), nil
	}
	f, err := root.Open(args.Path)
	if err != nil {
		return tool.NewErrorResult("cannot open local material: %v", err), nil
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || opened.Size() > maxDocument {
		return tool.NewErrorResult("material must be a bounded regular file inside the configured root"), nil
	}
	pathAllowed := stagingPathAllowed(path, j.engine.cfg.ProtectedPatterns)
	sameFile := os.SameFile(info, opened)
	// Check staging identities first, so a rename to the final name is still caught below.
	if !sameFile || !pathAllowed || !stagingIdentityAllowed(opened, j.engine.cfg.ProtectedPatterns) ||
		!materialAllowed(path, opened, j.engine.cfg.ProtectedPaths) {
		return tool.NewErrorResult("protected local material cannot be read"), nil
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxDocument+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxDocument || !utf8.Valid(raw) {
		return tool.NewErrorResult("material must be bounded UTF-8 text"), nil
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lines, err := args.extract(text)
	if err != nil {
		return tool.NewErrorResult("%v", err), nil
	}
	id := "doc-" + digest([]byte(args.Path + "\x00" + text))[:32]
	if err := j.docs.store(id, capturedDocument{Source: args.Path, Text: text, Kind: manuscript.SourceLocal}); err != nil {
		return nil, err
	}
	var out strings.Builder
	fmt.Fprintf(&out, "doc_id: %s\n", id)
	for i, line := range lines {
		fmt.Fprintf(&out, "%d: %s\n", args.Start+i, line)
	}
	return tool.NewTextResult(limitBytes(out.String())), nil
}

func stagingPathAllowed(path string, patterns []ProtectedFilePattern) bool {
	if len(patterns) == 0 {
		return true
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		// The path changed after stat or open; its target cannot be checked.
		return false
	}
	for _, protected := range patterns {
		match, _ := filepath.Match(protected.Pattern, filepath.Base(real))
		if !match {
			continue
		}
		if filepath.Dir(real) == protected.Directory {
			return false
		}
		dir, err := filepath.EvalSymlinks(protected.Directory)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || filepath.Dir(real) == dir {
			return false
		}
	}
	return true
}

func stagingIdentityAllowed(opened os.FileInfo, patterns []ProtectedFilePattern) bool {
	for _, protected := range patterns {
		entries, err := os.ReadDir(protected.Directory)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false
		}
		for _, entry := range entries {
			match, _ := filepath.Match(protected.Pattern, entry.Name())
			if !match {
				continue
			}
			info, err := os.Stat(filepath.Join(protected.Directory, entry.Name()))
			if err != nil || os.SameFile(opened, info) {
				return false
			}
		}
	}
	return true
}

func materialAllowed(path string, opened os.FileInfo, protected []string) bool {
	if len(protected) == 0 {
		return true
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	for _, denied := range protected {
		if real == denied {
			return false
		}
		target, err := filepath.EvalSymlinks(denied)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || real == target {
			return false
		}
		// Compare the open handle as well: an alias could move after open.
		info, err := os.Stat(target)
		if err != nil || os.SameFile(opened, info) {
			return false
		}
	}
	return true
}

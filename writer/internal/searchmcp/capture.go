package searchmcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/dailz1/go-agent/tool"
)

const (
	// MaxDocumentBytes bounds a stored document; oversize documents are rejected
	// whole so an excerpt never masquerades as a complete document.
	MaxDocumentBytes = 1 << 20
	// MaxExcerptBytes includes metadata and line numbers in the model response.
	MaxExcerptBytes = 8 << 10
	MaxExcerptLines = 80
)

type capturingTool struct {
	inner    tool.Tool
	owner    *connection
	document bool
}

func (t *capturingTool) Info() tool.ToolInfo { return t.inner.Info() }

// ExecuteSearch reports whether the tool call reached the outbound transport.
// Bridge-local validation and approval failures do not count as web attempts.
func (t *capturingTool) ExecuteSearch(ctx context.Context, args json.RawMessage) (*tool.ToolResult, bool, error) {
	var dispatched atomic.Bool
	result, err := t.Execute(context.WithValue(ctx, dispatchKey{}, &dispatched), args)
	return result, dispatched.Load(), err
}

func (t *capturingTool) Execute(ctx context.Context, args json.RawMessage) (*tool.ToolResult, error) {
	c := t.owner
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return tool.NewErrorResult("search MCP is closed"), nil
	}
	result, err := t.inner.Execute(ctx, args)
	if cancelErr := canceled(ctx, err); cancelErr != nil {
		return nil, cancelErr
	}
	if err != nil {
		return t.fail(args, RemoteFailed, err.Error())
	}
	if result.IsError() {
		return t.fail(args, RemoteFailed, result.Content)
	}
	if !t.document {
		// Drop opaque MCP data as well: it may repeat the complete body.
		return tool.NewTextResult(boundText(result.Content, MaxExcerptBytes)), nil
	}
	doc, err := parseDocument(result.Content)
	if err != nil {
		return t.fail(args, InvalidDocument, err.Error())
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%s%s", len(doc.URL), doc.URL, doc.Text)))
	id := "doc-" + hex.EncodeToString(sum[:16])
	if err := c.capture.StoreCleaned(id, doc.URL, doc.Text); err != nil {
		return nil, fmt.Errorf("store cleaned search document: %w", err)
	}
	var out strings.Builder
	fmt.Fprintf(&out, "doc_id: %s\nsource: %s\n", id, doc.URL)
	lines := strings.Split(doc.Text, "\n")
	fmt.Fprintf(&out, "total_lines: %d\n", len(lines))
	for i, line := range lines {
		if i >= MaxExcerptLines {
			break
		}
		prefix := fmt.Sprintf("%d: ", i+1)
		remaining := MaxExcerptBytes - out.Len() - len(prefix) - 1
		if remaining <= 0 {
			break
		}
		out.WriteString(prefix)
		out.WriteString(boundText(line, remaining))
		out.WriteByte('\n')
		if len(line) > remaining {
			break
		}
	}
	return tool.NewTextResult(out.String()), nil
}

func (t *capturingTool) fail(args json.RawMessage, reason Reason, detail string) (*tool.ToolResult, error) {
	failure := Failure{
		Reason: reason, Tool: t.Info().Name,
		Arguments: string(args), Detail: boundText(detail, MaxExcerptBytes/2),
	}
	if record := t.owner.cfg.RecordFailure; record != nil {
		if err := record(failure); err != nil {
			return nil, fmt.Errorf("record search failure: %w", err)
		}
	}
	result, err := tool.NewDataResult("search MCP failed: "+string(reason)+"\n"+failure.Detail, failure)
	if err != nil {
		return nil, err
	}
	result.Status = tool.ResultError
	return result, nil
}

type document struct {
	URL  string `json:"url"`
	Text string `json:"text"`
}

func parseDocument(content string) (document, error) {
	// mcpbridge appends structuredContent after text content. Decode consecutive
	// JSON values to accept the SDK's duplicated text + structured result; reject
	// conflicting documents rather than guessing which version to capture.
	decoder := json.NewDecoder(strings.NewReader(content))
	var doc document
	for {
		var next document
		err := decoder.Decode(&next)
		if err == io.EOF {
			break
		}
		if err != nil {
			return document{}, fmt.Errorf("document response must contain JSON url and text")
		}
		if doc.URL != "" && next != doc {
			return document{}, fmt.Errorf("conflicting document responses")
		}
		doc = next
	}
	u, err := url.Parse(doc.URL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return document{}, fmt.Errorf("document final URL is missing or invalid")
	}
	doc.Text = strings.ReplaceAll(doc.Text, "\r\n", "\n")
	if strings.TrimSpace(doc.Text) == "" || !utf8.ValidString(doc.Text) {
		return document{}, fmt.Errorf("document cleaned text is empty or invalid UTF-8")
	}
	if len(doc.Text) > MaxDocumentBytes || len(doc.URL) > 2048 {
		return document{}, fmt.Errorf("document exceeds capture limit")
	}
	return doc, nil
}

func boundText(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	end := limit
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end]
}

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dailz1/go-agent/tool"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

// Capture is structurally compatible with searchmcp.Capture.
type Capture interface {
	StoreCleaned(docID, source, text string) error
}

// SearchToolsProvider returns discovered tools. Eligible read-only tools must
// report whether execution reached the outbound transport.
type SearchToolsProvider func(ctx context.Context, capture Capture) (tools []tool.Tool, teardown func(), err error)

// dispatchedSearchTool distinguishes outbound calls from local tool errors.
type dispatchedSearchTool interface {
	tool.Tool
	ExecuteSearch(context.Context, json.RawMessage) (*tool.ToolResult, bool, error)
}

type outlineArgs struct {
	Markdown string `json:"markdown"`
}

type appTool struct {
	info tool.ToolInfo
	run  func(context.Context, json.RawMessage) (*tool.ToolResult, error)
}

func (t appTool) Info() tool.ToolInfo { return t.info }

func (t appTool) Execute(ctx context.Context, args json.RawMessage) (*tool.ToolResult, error) {
	return t.run(ctx, args)
}

func typedTool[T any](
	info tool.ToolInfo,
	run func(context.Context, T) (*tool.ToolResult, error),
) tool.Tool {
	return appTool{info: info, run: func(ctx context.Context, raw json.RawMessage) (*tool.ToolResult, error) {
		var args T
		d := json.NewDecoder(strings.NewReader(string(raw)))
		d.DisallowUnknownFields()
		if err := d.Decode(&args); err != nil {
			return tool.NewErrorResult("invalid arguments: %v", err), nil
		}
		if err := d.Decode(new(any)); !errors.Is(err, io.EOF) {
			return tool.NewErrorResult("arguments must be one JSON object"), nil
		}
		return run(ctx, args)
	}}
}

func schema(properties map[string]tool.Property) tool.ParameterSchema {
	required := slices.Sorted(maps.Keys(properties))
	allowExtra := false
	return tool.ParameterSchema{
		Type: "object", Properties: properties, Required: required, AdditionalProperties: &allowExtra,
	}
}

type jobTools struct {
	engine *writerEngine
	*article
	job             manuscript.Job
	docs            *captureStore
	searchAvailable bool
}

func (j *jobTools) research(ctx context.Context, rt *jobRuntime) (func(), error) {
	tools := []tool.Tool{
		typedTool(tool.ToolInfo{
			Name: "submit_outline", Description: "Submit the entire restricted-Markdown outline for user approval.",
			Parameters: schema(map[string]tool.Property{"markdown": tool.Param("string", "Complete outline.md text")}),
		}, j.submitOutline),
		typedTool(tool.ToolInfo{
			Name: "evidence_add", Description: "Save a line span from a captured document, never a search summary.",
			Parameters: schema(map[string]tool.Property{
				"doc_id": tool.Param("string", "Captured document ID"),
				"start":  tool.Param("integer", "First line, one-based"),
				"end":    tool.Param("integer", "Last line, inclusive"),
			}),
		}, j.addEvidence),
		typedTool(tool.ToolInfo{
			Name: "evidence_list", Description: "List article evidence IDs and source locations.",
			Parameters: schema(map[string]tool.Property{}),
		}, j.listEvidence),
	}
	if j.localRoot() != "" {
		tools = append(tools, typedTool(tool.ToolInfo{
			Name: "read_excerpt", Description: "Capture a bounded local file and return the requested numbered lines.",
			Parameters: schema(map[string]tool.Property{
				"path":  tool.Param("string", "Path relative to the configured local material root"),
				"start": tool.Param("integer", "First line, one-based"),
				"end":   tool.Param("integer", "Last line, inclusive"),
			}),
		}, j.readExcerpt))
	}
	for _, item := range tools {
		if err := rt.registry.Register(item); err != nil {
			return nil, err
		}
	}
	return j.registerSearch(ctx, rt)
}

func (j *jobTools) registerSearch(ctx context.Context, rt *jobRuntime) (func(), error) {
	tools := []tool.Tool{}
	teardown := func() {}
	unavailable := "search MCP is not configured"
	if connect := j.engine.cfg.Search; connect != nil {
		found, closeTools, err := connect(ctx, j.docs)
		if closeTools != nil {
			teardown = closeTools
		}
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			teardown()
			return nil, errors.Join(ctx.Err(), err)
		}
		switch {
		case err != nil:
			unavailable = err.Error()
		case len(found) == 0:
			unavailable = "search MCP returned no tools"
		default:
			tools, unavailable = found, "search MCP returned no eligible read-only tools"
		}
	}
	names := make([]string, 0, len(tools))
	closeTools := func() {
		for _, name := range names {
			rt.registry.Unregister(name)
		}
		teardown()
	}
	rt.readOnly = make(map[string]bool, len(tools))
	for _, item := range tools {
		info := item.Info()
		eligible := !info.RequiresApproval
		run := func(context.Context, json.RawMessage) (*tool.ToolResult, error) {
			return tool.NewErrorResult("search tool %q is not read-only", info.Name), nil
		}
		if eligible {
			search, ok := item.(dispatchedSearchTool)
			if !ok {
				closeTools()
				return nil, fmt.Errorf("search tool %q does not report outbound dispatch", info.Name)
			}
			run = j.runSearchTool(search)
			j.searchAvailable = true
			unavailable = ""
		}
		wrapped := appTool{info: info, run: run}
		// Enforce the approval callback for every external call. B2's
		// RequiresApproval=false is the bridge's read-only classification.
		wrapped.info.RequiresApproval = true
		if err := rt.registry.Register(wrapped); err != nil {
			closeTools()
			return nil, err
		}
		names = append(names, info.Name)
		rt.readOnly[info.Name] = eligible
	}
	if unavailable != "" {
		if err := j.docs.recordAttempt("material-attempt.json", searchAttempt{Reason: unavailable}); err != nil {
			closeTools()
			return nil, err
		}
	}
	return closeTools, nil
}

func (j jobTools) runSearchTool(t dispatchedSearchTool) func(context.Context, json.RawMessage) (*tool.ToolResult, error) {
	return func(ctx context.Context, args json.RawMessage) (*tool.ToolResult, error) {
		if j.state.ActiveJob == nil {
			return tool.NewErrorResult("research job already submitted"), nil
		}
		result, dispatched, callErr := t.ExecuteSearch(ctx, args)
		if !dispatched {
			return result, callErr
		}
		attempt := searchAttempt{Tool: t.Info().Name, Arguments: string(args)}
		switch {
		case callErr != nil:
			attempt.Reason = callErr.Error()
		case result == nil:
			result = tool.NewErrorResult("search tool returned no result")
			attempt.Reason = result.Content
		case result.IsError():
			attempt.Reason = result.Content
		}
		return result, errors.Join(callErr, j.docs.recordAttempt(j.webAttemptFile(), attempt))
	}
}

func (j jobTools) webAttemptFile() string {
	return "web-attempt-" + j.job.JobID + ".json"
}

func (j *jobTools) submitOutline(_ context.Context, args outlineArgs) (*tool.ToolResult, error) {
	if j.state.Reader == "" {
		return tool.NewErrorResult("%v", manuscript.ErrMissingAudience), nil
	}
	raw := []byte(args.Markdown)
	if j.hasCredential() {
		return j.commit("outline.md", raw)
	}
	if j.searchAvailable {
		attempt, err := readJSON[searchAttempt](filepath.Join(j.dir, j.webAttemptFile()))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if attempt.Count == 0 || attempt.Tool == "" {
			return tool.NewErrorResult("call a web search tool before submitting the outline"), nil
		}
	}
	validation, err := validateOutlineSubmission(j.article, raw)
	if err != nil {
		return nil, err
	}
	if validation != nil {
		return tool.NewErrorResult("%v", validation), nil
	}
	return j.commit("outline.md", raw)
}

// validateOutlineSubmission separates repairable input errors from I/O errors.
func validateOutlineSubmission(a *article, raw []byte) (validation, err error) {
	if a.state.Reader == "" {
		return manuscript.ErrMissingAudience, nil
	}
	book, err := manuscript.LoadBook(filepath.Join(a.dir, "evidence.json"))
	if err != nil {
		return nil, err
	}
	_, err = parseOutline(raw, book)
	if err != nil {
		return err, nil
	}
	return nil, nil
}

func parseOutline(raw []byte, book *manuscript.Book) (*manuscript.Outline, error) {
	ids := make([]string, 0, book.Len())
	for _, rec := range book.Records() {
		ids = append(ids, rec.ID)
	}
	return manuscript.Parse(raw, manuscript.KnownEvidence(ids...))
}

func (j jobTools) hasCredential() bool {
	_, ok := j.state.Commits[j.job.JobID]
	return ok
}

func (j jobTools) commit(target string, raw []byte) (*tool.ToolResult, error) {
	if !j.hasCredential() {
		if j.state.ActiveJob == nil || j.state.ActiveJob.JobID != j.job.JobID {
			return tool.NewErrorResult("no matching active job"), nil
		}
	}
	cred, err := j.engine.committer(j.article).Commit(
		j.job.JobID,
		target,
		raw,
		jobPreImage(j.job),
	)
	if errors.Is(err, manuscript.ErrJobConflict) {
		return tool.NewErrorResult("%v", err), nil
	}
	if err != nil {
		return nil, err
	}
	return tool.NewTextResult(fmt.Sprintf("saved %s for %s", cred.Target, cred.JobID)), nil
}

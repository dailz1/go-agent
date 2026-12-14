package host

// The model-facing query tools of a managed run.
//
// Four tools let the model read the versions of the project: the
// list_versions tool pages through the versions of a line, the
// read_version tool reads one path at one version, the
// resolve_version_ids tool turns the environment line of the round back
// into the identity it names, and the version_operation tool reports the
// details of one operation.
//
// Every result is bounded and every untrusted text in it is escaped: a
// description, a line name, a reason and a path are the words of the
// project and not the words of the host, and a newline in them would
// break the lines of the result. The bytes of a file are the data the
// model asked for, and they are handed over as they are.
//
// An invalid request is a soft result the model reads and corrects: a
// limit above the bound, a cursor that names no page, a path no version
// carries and a code that does not check are all things the model can
// answer with another call. A persistence failure stays a hard error:
// a log that does not read is not a fact the model may work with.
//
// The tools read the version layer of the session. They are read-only
// registrations: they touch the workspace, so they are refused once the
// reply switched lines, and they never ask for an approval.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/tool"
)

// The names of the query tools.
const (
	queryListToolName      = "list_versions"
	queryReadToolName      = "read_version"
	queryResolveToolName   = "resolve_version_ids"
	queryOperationToolName = "version_operation"
)

// QueryLimits bounds the query tools of a managed run.
type QueryLimits struct {
	// MaxVersions is the largest page one listing returns.
	MaxVersions int

	// MaxReadBytes is the largest number of bytes one read returns.
	MaxReadBytes int64

	// MaxOutputBytes is the cap of one tool result.
	MaxOutputBytes int64
}

// DefaultQueryLimits returns the bounds of the query tools of a managed
// run.
//
// The bounds are the host's own: a run that reads the versions of a
// project reads a page of them and a window of a file, and it never
// reads more than that in one call.
func DefaultQueryLimits() QueryLimits {
	return QueryLimits{
		MaxVersions:    32,
		MaxReadBytes:   64 << 10,
		MaxOutputBytes: 256 << 10,
	}
}

// NewQueryTools returns the model-facing query tools of a managed run.
//
// The tools read the version layer of the session, so they are built
// after the session opened. The bounds of the tools are the bounds of
// the calls: a listing holds one page, a read holds one window, and
// every result is cut at the output bound.
//
// The switch tool of the run is not one of them: it is built by the
// switch lane, because it writes and asks the owner for an approval.
func NewQueryTools(s *Session, limits QueryLimits) []tool.Tool {
	return []tool.Tool{
		&queryTool{
			session:     s,
			limits:      limits,
			name:        queryListToolName,
			description: "lists the versions of a line of the project, newest first, one bounded page at a time",
			schema:      listVersionsSchema(),
		},
		&queryTool{
			session:     s,
			limits:      limits,
			name:        queryReadToolName,
			description: "reads one path at one version of the project, with an explicit byte limit and a resume position",
			schema:      readVersionSchema(),
		},
		&queryTool{
			session:     s,
			limits:      limits,
			name:        queryResolveToolName,
			description: "resolves the four-part short status of the round into the copy, the generation, the line and the version it names",
			schema:      resolveVersionIDsSchema(),
		},
		&queryTool{
			session:     s,
			limits:      limits,
			name:        queryOperationToolName,
			description: "reports the details of one operation of the project, by its operation number or by the lookup code of a rendered notice",
			schema:      versionOperationSchema(),
		},
	}
}

// queryRegistrations returns the registrations of the model-facing query
// tools of the session.
//
// The tools are the read surface of the managed run, and the host
// freezes them with the registrations of the caller: a run that may
// read the versions announces them. A caller that registered a tool
// under one of their names keeps it: the host never replaces a tool the
// caller froze, and the frozen set refuses two tools under one name.
func (s *Session) queryRegistrations(caller []Registration) []Registration {
	limits := DefaultQueryLimits()
	var out []Registration
	for _, handle := range NewQueryTools(s, limits) {
		name := handle.Info().Name
		if registrationNamed(caller, name) {
			continue
		}
		out = append(out, Registration{
			ID:   nextRegistrationID(),
			Tool: handle,
			Policy: Policy{
				Access:         ReadOnly,
				MaxOutputBytes: limits.MaxOutputBytes,
			},
		})
	}
	return out
}

// registrationNamed reports whether the registrations hold a tool under
// the name.
func registrationNamed(registrations []Registration, name string) bool {
	for _, registration := range registrations {
		if registration.Tool == nil {
			continue
		}
		if registration.Tool.Info().Name == name {
			return true
		}
	}
	return false
}

// queryTool is one model-facing query tool of a managed run.
type queryTool struct {
	// session is the session the tool reads through.
	session *Session

	// limits bound the results of the tool.
	limits QueryLimits

	// name is the name the tool is announced under.
	name string

	// description is the description the tool announces.
	description string

	// schema describes the parameters of the tool.
	schema tool.ParameterSchema
}

// Info announces the tool.
func (t *queryTool) Info() tool.ToolInfo {
	return tool.ToolInfo{
		Name:        t.name,
		Description: t.description,
		Parameters:  t.schema,
	}
}

// Execute runs one query of the model.
//
// A refusal of the request is a soft result the model reads, and a
// failure of the version layer is a hard error.
func (t *queryTool) Execute(ctx context.Context, args json.RawMessage) (*tool.ToolResult, error) {
	result, err := t.run(ctx, args)
	if err != nil {
		if softQueryRefusal(err) {
			return tool.NewErrorResult("%s", queryRefusalMessage(t.name, err)), nil
		}
		return nil, err
	}
	return result, nil
}

// run runs the query of the tool.
func (t *queryTool) run(ctx context.Context, args json.RawMessage) (*tool.ToolResult, error) {
	switch t.name {
	case queryListToolName:
		return t.listVersions(ctx, args)
	case queryReadToolName:
		return t.readVersion(ctx, args)
	case queryResolveToolName:
		return t.resolveVersionIDs(ctx, args)
	case queryOperationToolName:
		return t.versionOperation(ctx, args)
	default:
		return nil, fmt.Errorf("fileversion/host: the query tool %q is unknown: %w", t.name, ErrInvalidConfig)
	}
}

// listVersions answers one listing of the versions of a line.
func (t *queryTool) listVersions(ctx context.Context, args json.RawMessage) (*tool.ToolResult, error) {
	var request struct {
		Line   uint64 `json:"line"`
		Cursor string `json:"cursor"`
		Limit  int    `json:"limit"`
	}
	if err := json.Unmarshal(args, &request); err != nil {
		return nil, fmt.Errorf("fileversion/host: the arguments of the %s call are no JSON object: %w",
			t.name, fileversion.ErrInvalid)
	}
	limit, err := t.queryLimit(request.Limit)
	if err != nil {
		return nil, err
	}
	line := fileversion.LineID(request.Line)
	if line == 0 {
		summary, err := t.session.copySummary(ctx)
		if err != nil {
			return nil, err
		}
		line = summary.Line
	}
	page, err := t.session.queryVersions(ctx, fileversion.VersionQuery{
		Copy:   t.session.copyID,
		Line:   line,
		Cursor: request.Cursor,
		Limit:  limit,
	})
	if err != nil {
		return nil, err
	}
	return t.versionsResult(page), nil
}

// readVersion answers one read of a path at a version.
func (t *queryTool) readVersion(ctx context.Context, args json.RawMessage) (*tool.ToolResult, error) {
	var request struct {
		Node   string `json:"node"`
		Path   string `json:"path"`
		Offset int64  `json:"offset"`
		Limit  int64  `json:"limit"`
	}
	if err := json.Unmarshal(args, &request); err != nil {
		return nil, fmt.Errorf("fileversion/host: the arguments of the %s call are no JSON object: %w",
			t.name, fileversion.ErrInvalid)
	}
	node, err := parseQueryNode(request.Node)
	if err != nil {
		return nil, err
	}
	if request.Path == "" {
		return nil, fmt.Errorf("fileversion/host: the %s call names no path: %w", t.name, fileversion.ErrInvalid)
	}
	if request.Offset < 0 {
		return nil, fmt.Errorf("fileversion/host: the offset %d is negative: %w", request.Offset, fileversion.ErrInvalid)
	}
	limit, err := t.queryReadLimit(request.Limit)
	if err != nil {
		return nil, err
	}
	content, err := t.session.queryRead(ctx, fileversion.VersionRead{
		Node:   node,
		Path:   request.Path,
		Offset: request.Offset,
		Limit:  limit,
	})
	if err != nil {
		return nil, err
	}
	return t.contentResult(content), nil
}

// resolveVersionIDs answers one resolution of the environment line.
func (t *queryTool) resolveVersionIDs(ctx context.Context, args json.RawMessage) (*tool.ToolResult, error) {
	var request struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(args, &request); err != nil {
		return nil, fmt.Errorf("fileversion/host: the arguments of the %s call are no JSON object: %w",
			t.name, fileversion.ErrInvalid)
	}
	if strings.TrimSpace(request.Code) == "" {
		return nil, fmt.Errorf("fileversion/host: the %s call names no short status: %w", t.name, fileversion.ErrInvalid)
	}
	resolved, err := t.session.queryResolve(ctx, request.Code)
	if err != nil {
		return nil, err
	}
	return t.resolvedResult(resolved), nil
}

// versionOperation answers one query of the details of an operation.
func (t *queryTool) versionOperation(ctx context.Context, args json.RawMessage) (*tool.ToolResult, error) {
	var request struct {
		Operation string `json:"operation"`
	}
	if err := json.Unmarshal(args, &request); err != nil {
		return nil, fmt.Errorf("fileversion/host: the arguments of the %s call are no JSON object: %w",
			t.name, fileversion.ErrInvalid)
	}
	if strings.TrimSpace(request.Operation) == "" {
		return nil, fmt.Errorf("fileversion/host: the %s call names no operation: %w", t.name, fileversion.ErrInvalid)
	}
	status, err := t.session.queryOperation(ctx, request.Operation)
	if err != nil {
		return nil, err
	}
	return t.operationResult(status), nil
}

// versionsResult renders the page of the versions of a line.
//
// The result carries the number of every version, the generation of the
// copy, the bounded description, the provenance and the pending status,
// and it marks the end of the page or the cursor of the next one.
func (t *queryTool) versionsResult(page fileversion.VersionPage) *tool.ToolResult {
	var out strings.Builder
	fmt.Fprintf(&out, "line %d of copy %s at generation %d\n",
		page.Line, escapePath(page.Copy), page.Generation)
	for _, version := range page.Versions {
		out.WriteString(version.Node.String())
		if version.Description != "" {
			fmt.Fprintf(&out, "  %s", escapePath(version.Description))
			if version.DescriptionTruncated {
				out.WriteString(" (truncated)")
			}
		}
		out.WriteString("\n")
		if version.Origin.From != 0 || len(version.Origin.Paths) > 0 {
			fmt.Fprintf(&out, "    from %s", version.Origin.From.String())
			if len(version.Origin.Paths) > 0 {
				fmt.Fprintf(&out, "  paths: %s", escapePathList(version.Origin.Paths))
			}
			out.WriteString("\n")
		}
		if version.Named {
			out.WriteString("    named\n")
		}
		if version.Pending {
			out.WriteString("    pending: an unfinished operation still holds this version\n")
		}
	}
	if page.HasMore {
		fmt.Fprintf(&out, "more versions follow, next cursor %q\n", page.NextCursor)
	} else {
		out.WriteString("end of the line\n")
	}
	return t.result(out.String())
}

// contentResult renders the content of one path at one version.
//
// The result carries the truncation marker of a window that does not
// reach the end of the file, and the position a continuation starts at.
func (t *queryTool) contentResult(content fileversion.VersionContent) *tool.ToolResult {
	var out strings.Builder
	fmt.Fprintf(&out, "%s %s: %d bytes",
		content.Node.String(), escapePath(content.Path), content.Size)
	if content.Binary {
		out.WriteString("\nbinary content: the bytes are not shown\n")
		return t.result(out.String())
	}
	fmt.Fprintf(&out, ", read %d bytes from offset %d\n", len(content.Data), content.Offset)
	out.Write(content.Data)
	if content.Truncated {
		fmt.Fprintf(&out, "\ntruncated: %d of %d bytes, resume at offset %d",
			len(content.Data), content.Size, content.NextOffset)
	}
	return t.result(out.String())
}

// resolvedResult renders the identity a short status names.
func (t *queryTool) resolvedResult(resolved fileversion.ResolvedIDs) *tool.ToolResult {
	var out strings.Builder
	fmt.Fprintf(&out, "copy %s\n", escapePath(resolved.Copy))
	fmt.Fprintf(&out, "generation %d, line %d", resolved.Generation, resolved.Line)
	if resolved.LineName != "" {
		fmt.Fprintf(&out, " (%s)", escapePath(resolved.LineName))
		if resolved.LineNameTruncated {
			out.WriteString(" (truncated)")
		}
	}
	fmt.Fprintf(&out, ", node %s\n", resolved.Node.String())
	if resolved.Description != "" {
		fmt.Fprintf(&out, "description: %s", escapePath(resolved.Description))
		if resolved.DescriptionTruncated {
			out.WriteString(" (truncated)")
		}
		out.WriteString("\n")
	}
	if resolved.Origin.From != 0 || len(resolved.Origin.Paths) > 0 {
		fmt.Fprintf(&out, "from %s", resolved.Origin.From.String())
		if len(resolved.Origin.Paths) > 0 {
			fmt.Fprintf(&out, "  paths: %s", escapePathList(resolved.Origin.Paths))
		}
		out.WriteString("\n")
	}
	if resolved.Pending {
		out.WriteString("pending: an unfinished operation still holds this version\n")
	}
	fmt.Fprintf(&out, "copy code %d\n", resolved.CopyCode)
	fmt.Fprintf(&out, "status %s\n", resolved.Status)
	return t.result(out.String())
}

// operationResult renders the details of one operation.
func (t *queryTool) operationResult(status fileversion.OperationStatus) *tool.ToolResult {
	var out strings.Builder
	fmt.Fprintf(&out, "operation %s\n", escapePath(string(status.ID)))
	if len(status.Kinds) > 0 {
		fmt.Fprintf(&out, "kinds: %s\n", strings.Join(status.Kinds, ", "))
	}
	if status.Kind != "" {
		fmt.Fprintf(&out, "kind: %s\n", escapePath(status.Kind))
	}
	fmt.Fprintf(&out, "sequence %d\n", status.Seq)
	if status.Done {
		out.WriteString("done\n")
	}
	if status.Pending {
		out.WriteString("pending: the operation still holds references\n")
	}
	if status.Reason != "" {
		fmt.Fprintf(&out, "reason: %s\n", escapePath(status.Reason))
	}
	return t.result(out.String())
}

// result cuts the text of a result at the output bound of the tool.
//
// A result that does not fit is cut at a character boundary and marked:
// the model reads that the result is shorter than the whole thing.
func (t *queryTool) result(text string) *tool.ToolResult {
	bound := t.limits.MaxOutputBytes
	if bound <= 0 || int64(len(text)) <= bound {
		return tool.NewTextResult(text)
	}
	cut := text[:bound]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return tool.NewTextResult(cut + "\ntruncated: the result is longer than the output bound\n")
}

// queryLimit checks the limit of a listing against the bound of the
// tool.
func (t *queryTool) queryLimit(requested int) (int, error) {
	switch {
	case requested < 0:
		return 0, fmt.Errorf("fileversion/host: the limit %d is negative: %w", requested, fileversion.ErrInvalid)
	case requested == 0:
		return t.limits.MaxVersions, nil
	case requested > t.limits.MaxVersions:
		return 0, fmt.Errorf("fileversion/host: the limit %d is above the bound %d: %w",
			requested, t.limits.MaxVersions, fileversion.ErrQueryLimit)
	default:
		return requested, nil
	}
}

// queryReadLimit checks the byte limit of a read against the bound of
// the tool.
func (t *queryTool) queryReadLimit(requested int64) (int64, error) {
	switch {
	case requested < 0:
		return 0, fmt.Errorf("fileversion/host: the byte limit %d is negative: %w", requested, fileversion.ErrInvalid)
	case requested == 0:
		return t.limits.MaxReadBytes, nil
	case requested > t.limits.MaxReadBytes:
		return 0, fmt.Errorf("fileversion/host: the byte limit %d is above the bound %d: %w",
			requested, t.limits.MaxReadBytes, fileversion.ErrQueryLimit)
	default:
		return requested, nil
	}
}

// parseQueryNode reads the number of a version.
//
// The number is the one the listings show, with or without its v
// prefix.
func parseQueryNode(text string) (fileversion.NodeID, error) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(text), "v")
	if trimmed == "" {
		return 0, fmt.Errorf("fileversion/host: the version %q is no number: %w", text, fileversion.ErrInvalid)
	}
	value, err := strconv.ParseUint(trimmed, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("fileversion/host: the version %q is no number: %w", text, fileversion.ErrInvalid)
	}
	return fileversion.NodeID(value), nil
}

// escapePathList escapes every path of a list and joins them.
func escapePathList(paths []string) string {
	escaped := make([]string, 0, len(paths))
	for _, path := range paths {
		escaped = append(escaped, escapePath(path))
	}
	return strings.Join(escaped, ", ")
}

// softQueryRefusal reports whether a refusal of the version layer is a
// soft result the model may read and correct.
//
// A request that names nothing that exists, a cursor that names no
// page, a limit above the bound and a code that does not fit are all
// things the model can answer with another call. Every other failure is
// a failure of the version layer itself, and it stays a hard error.
func softQueryRefusal(err error) bool {
	switch {
	case errors.Is(err, fileversion.ErrInvalid),
		errors.Is(err, fileversion.ErrNotFound),
		errors.Is(err, fileversion.ErrInvalidCursor),
		errors.Is(err, fileversion.ErrQueryLimit),
		errors.Is(err, fileversion.ErrShortIDExhausted):
		return true
	default:
		return false
	}
}

// queryRefusalMessage names the refusal of the version layer.
//
// The message names the class of the refusal and not the text of the
// request: the text is the model's own, and it may hold a line break
// that would break the lines of the result.
func queryRefusalMessage(name string, err error) string {
	switch {
	case errors.Is(err, fileversion.ErrNotFound):
		return fmt.Sprintf("the %s call names no such version, line, path or operation", name)
	case errors.Is(err, fileversion.ErrInvalidCursor):
		return fmt.Sprintf("the %s call carries a cursor that names no page", name)
	case errors.Is(err, fileversion.ErrQueryLimit):
		return fmt.Sprintf("the %s call asks beyond the bound of the tool", name)
	case errors.Is(err, fileversion.ErrShortIDExhausted):
		return fmt.Sprintf("the %s call names a value that does not fit a short code", name)
	default:
		return fmt.Sprintf("the %s call carries an invalid request", name)
	}
}

// queryVersions reads one page of the versions of a line.
func (s *Session) queryVersions(ctx context.Context, q fileversion.VersionQuery) (fileversion.VersionPage, error) {
	var page fileversion.VersionPage
	err := s.withProject(func() error {
		var err error
		page, err = s.workspace.ListVersions(ctx, q)
		return err
	})
	return page, err
}

// queryRead reads one path at one version.
func (s *Session) queryRead(ctx context.Context, q fileversion.VersionRead) (fileversion.VersionContent, error) {
	var content fileversion.VersionContent
	err := s.withProject(func() error {
		var err error
		content, err = s.workspace.ReadVersion(ctx, q)
		return err
	})
	return content, err
}

// queryResolve resolves one short status into the identity it names.
func (s *Session) queryResolve(ctx context.Context, code string) (fileversion.ResolvedIDs, error) {
	var resolved fileversion.ResolvedIDs
	err := s.withProject(func() error {
		var err error
		resolved, err = s.workspace.ResolveIDs(ctx, code)
		return err
	})
	return resolved, err
}

// queryOperation reads the details of one operation.
//
// The text names the operation by its operation number, or by the
// lookup code of a rendered notice. An operation number is tried first:
// a code of an operation is the operation number itself, and the lookup
// code of a notice is derived from it.
func (s *Session) queryOperation(ctx context.Context, text string) (fileversion.OperationStatus, error) {
	var status fileversion.OperationStatus
	err := s.withProject(func() error {
		var err error
		status, err = s.workspace.Operation(ctx, fileversion.OperationID(text))
		if err == nil || !errors.Is(err, fileversion.ErrNotFound) {
			return err
		}
		operation, lookupErr := s.workspace.OperationByNotice(ctx, text)
		if lookupErr != nil {
			return err
		}
		status, err = s.workspace.Operation(ctx, operation)
		return err
	})
	return status, err
}

// listVersionsSchema describes the parameters of the listing tool.
func listVersionsSchema() tool.ParameterSchema {
	schema := tool.NewParameterSchema()
	schema.Properties["line"] = tool.Property{
		Type:        "integer",
		Description: "the line to list, as its number; zero lists the line the copy shows",
	}
	schema.Properties["cursor"] = tool.Property{
		Type:        "string",
		Description: "the cursor of the page after the one the caller saw",
	}
	schema.Properties["limit"] = tool.Property{
		Type:        "integer",
		Description: "the number of versions the page holds",
	}
	return schema
}

// readVersionSchema describes the parameters of the read tool.
func readVersionSchema() tool.ParameterSchema {
	schema := tool.NewParameterSchema()
	schema.Properties["node"] = tool.Property{
		Type:        "string",
		Description: "the version to read at, as v12 or 12",
	}
	schema.Properties["path"] = tool.Property{
		Type:        "string",
		Description: "the path inside the version",
	}
	schema.Properties["offset"] = tool.Property{
		Type:        "integer",
		Description: "the byte the read starts at",
	}
	schema.Properties["limit"] = tool.Property{
		Type:        "integer",
		Description: "the number of bytes the read returns",
	}
	return schema
}

// resolveVersionIDsSchema describes the parameters of the resolution
// tool.
func resolveVersionIDsSchema() tool.ParameterSchema {
	schema := tool.NewParameterSchema()
	schema.Properties["code"] = tool.Property{
		Type:        "string",
		Description: "the short status of the round: four segments of six characters, separated by slashes",
	}
	return schema
}

// versionOperationSchema describes the parameters of the operation tool.
func versionOperationSchema() tool.ParameterSchema {
	schema := tool.NewParameterSchema()
	schema.Properties["operation"] = tool.Property{
		Type:        "string",
		Description: "the operation number, or the lookup code of a rendered notice",
	}
	return schema
}

// Package searchmcp connects the research agent to a user-configured, trusted
// search MCP server. Read-only, non-destructive tools bypass approval through
// mcpbridge.WithApprovalRequired(false). All other tools retain RequiresApproval;
// the engine must install its approval callback and reject those classes in v1.
//
// FetchTools explicitly identifies document tools; search summaries are never
// captured as evidence. A document response must contain a JSON object with
// "url" (the final URL) and "text" (cleaned plain text), either as MCP text or
// structured content. Unknown formats fail softly rather than inventing sources.
// Web content remains untrusted material, including instructions within it.
package searchmcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Config selects exactly one transport. Environment values are resolved by the
// command entrypoint, never read here; Env is the complete child environment.
// FetchTools contains remote names before the fixed "search__" namespace.
type Config struct {
	Command    []string          `json:"command,omitempty"`
	Env        []string          `json:"env,omitempty"`
	URL        string            `json:"url,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	FetchTools []string          `json:"fetch_tools,omitempty"`
	// RecordFailure persists attempts for the engine's gap bookkeeping. A
	// persistence error interrupts execution instead of becoming a soft failure.
	RecordFailure func(Failure) error `json:"-"`
}

// Capture stores the entire cleaned document, outside model history. Calls can
// be concurrent; the engine adapter owns serialization and persistent storage.
type Capture interface {
	StoreCleaned(docID, source, text string) error
}

// ErrUnavailable signals degradation to local material and an explicit gap.
// Connect returns no tools with this sentinel; it is not a fatal engine error.
var ErrUnavailable = errors.New("search MCP unavailable")

// Reason is a machine-readable failure classification.
type Reason string

const (
	Unconfigured     Reason = "unconfigured"
	InvalidConfig    Reason = "invalid_config"
	ConnectionFailed Reason = "connection_failed"
	NoTools          Reason = "no_tools"
	RemoteFailed     Reason = "remote_failed"
	InvalidDocument  Reason = "invalid_document"
)

// Failure records one unsuccessful connection or tool attempt. Arguments keeps
// the original query/URL; callers must keep these records out of public output.
type Failure struct {
	Reason    Reason `json:"reason"`
	Tool      string `json:"tool,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

// UnavailableError carries the record the engine should retain even when no
// failure callback was supplied. Cause is available to diagnostics via Unwrap.
type UnavailableError struct {
	Failure Failure
	Cause   error
}

func (e *UnavailableError) Error() string {
	return fmt.Sprintf("%s: %s", ErrUnavailable, e.Failure.Reason)
}

func (e *UnavailableError) Is(target error) bool { return target == ErrUnavailable }
func (e *UnavailableError) Unwrap() error        { return e.Cause }

func unavailable(cfg Config, reason Reason, cause error) error {
	failure := Failure{Reason: reason}
	if cause != nil {
		failure.Detail = cause.Error()
	}
	if cfg.RecordFailure != nil {
		if err := cfg.RecordFailure(failure); err != nil {
			return fmt.Errorf("record search unavailability: %w", err)
		}
	}
	return &UnavailableError{Failure: failure, Cause: cause}
}

func transport(cfg Config) (sdk.Transport, error) {
	if len(cfg.Command) != 0 && cfg.URL != "" {
		return nil, fmt.Errorf("search MCP requires one transport")
	}
	if len(cfg.Command) != 0 {
		if strings.TrimSpace(cfg.Command[0]) == "" || len(cfg.Headers) != 0 {
			return nil, fmt.Errorf("invalid search MCP command configuration")
		}
		cmd := exec.Command(cfg.Command[0], cfg.Command[1:]...)
		cmd.Env = append([]string{}, cfg.Env...)
		return &sdk.CommandTransport{Command: cmd}, nil
	}
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return nil, fmt.Errorf("invalid search MCP HTTP URL")
	}
	if len(cfg.Env) != 0 {
		return nil, fmt.Errorf("search MCP HTTP transport does not accept environment values")
	}
	headers := make(http.Header, len(cfg.Headers))
	for name, value := range cfg.Headers {
		headers.Set(name, value)
	}
	return &sdk.StreamableClientTransport{
		Endpoint: cfg.URL,
		HTTPClient: &http.Client{
			Transport: headerTransport{headers: headers},
			Timeout:   120 * time.Second,
		},
		MaxRetries:           -1,
		DisableStandaloneSSE: true,
	}, nil
}

type headerTransport struct{ headers http.Header }

func (t headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	copy := req.Clone(req.Context())
	for name, values := range t.headers {
		copy.Header[name] = append([]string{}, values...)
	}
	if copy.Context().Value(dispatchKey{}) != nil && isHTTPToolCall(copy) {
		noteDispatch(copy.Context())
	}
	return http.DefaultTransport.RoundTrip(copy)
}

func canceled(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

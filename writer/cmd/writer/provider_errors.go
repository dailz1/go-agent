package main

import (
	"context"
	"errors"
	"iter"
	"log/slog"
	"net"
	"os"

	"github.com/dailz1/go-agent/codexauth"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/llm/codex/auth"
	"github.com/dailz1/go-agent/tool"
)

type safeProvider struct {
	llm.Provider
}

func providerLogger(name string) *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, attr slog.Attr) slog.Attr {
			if err, ok := attr.Value.Any().(error); ok && err != nil {
				return slog.String(attr.Key, safeProviderError(err).Error())
			}
			return attr
		},
	})).With("provider", name)
}

func (p safeProvider) ContextWindow(model string) (int, bool) {
	if provider, ok := p.Provider.(llm.ContextWindowProvider); ok {
		return provider.ContextWindow(model)
	}
	return 0, false
}

func (p safeProvider) DefaultModelName() string {
	if provider, ok := p.Provider.(llm.DefaultModelReporter); ok {
		return provider.DefaultModelName()
	}
	return ""
}

func (p safeProvider) Chat(
	ctx context.Context, messages []llm.Message, tools []tool.ToolInfo, opts ...llm.Option,
) (*llm.Message, *llm.Usage, error) {
	msg, usage, err := p.Provider.Chat(ctx, messages, tools, opts...)
	return msg, usage, safeProviderError(err)
}

func (p safeProvider) ChatStream(
	ctx context.Context, messages []llm.Message, tools []tool.ToolInfo, opts ...llm.Option,
) (iter.Seq2[llm.Chunk, error], error) {
	seq, err := p.Provider.ChatStream(ctx, messages, tools, opts...)
	if err != nil {
		return nil, safeProviderError(err)
	}
	return func(yield func(llm.Chunk, error) bool) {
		for chunk, err := range seq {
			if !yield(chunk, safeProviderError(err)) {
				return
			}
		}
	}, nil
}

func safeProviderError(err error) error {
	if err == nil {
		return nil
	}
	// Codex's auth errors render local diagnostics, not HTTP response text.
	if errors.Is(err, codexauth.ErrBusy) || errors.Is(err, auth.ErrLoginRequired) {
		return err
	}
	// Providers can embed arbitrary response text, including transformed credentials.
	result := providerDiagnostic{original: err, message: "provider request failed"}
	if api, ok := errors.AsType[*llm.APIError](err); ok && api != nil {
		copy := *api
		copy.Body = "[redacted provider response]"
		result.api = &copy
		result.message = copy.Error()
	}
	switch {
	case errors.Is(err, context.Canceled):
		result.message = "provider request canceled"
	case errors.Is(err, context.DeadlineExceeded):
		result.message = "provider request timed out"
	}
	if overflow, ok := errors.AsType[*llm.ContextOverflowError](err); ok && overflow != nil {
		result.overflow = &llm.ContextOverflowError{Code: "redacted", Err: result.api}
		if result.api == nil {
			result.overflow.Err = errors.New(result.message)
		}
	}
	return result
}

// Keep the kernel classifiers without making raw diagnostics available to callers.
type providerDiagnostic struct {
	original error
	message  string
	api      *llm.APIError
	overflow *llm.ContextOverflowError
}

func (e providerDiagnostic) Error() string { return e.message }
func (e providerDiagnostic) Is(target error) bool {
	return errors.Is(e.original, target)
}

func (e providerDiagnostic) As(target any) bool {
	if out, ok := target.(**llm.APIError); ok && e.api != nil {
		*out = e.api
		return true
	}
	if out, ok := target.(**llm.ContextOverflowError); ok && e.overflow != nil {
		*out = e.overflow
		return true
	}
	if out, ok := target.(*net.Error); ok && llm.IsNetworkError(e.original) {
		*out = retryableDiagnostic{e}
		return true
	}
	return false
}

type retryableDiagnostic struct{ error }

func (retryableDiagnostic) Timeout() bool   { return false }
func (retryableDiagnostic) Temporary() bool { return true }

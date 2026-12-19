package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/dailz1/go-agent/codexauth"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/llm/codex"
	"github.com/dailz1/go-agent/llm/codex/auth"
	"github.com/dailz1/go-agent/llm/glm"
	"github.com/dailz1/go-agent/llm/openai"
	"github.com/dailz1/go-agent/llm/openairesponses"
	"github.com/dailz1/go-agent/tool"
	"github.com/dailz1/go-agent/writer/internal/engine"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
	"github.com/dailz1/go-agent/writer/internal/searchmcp"
)

const defaultConfigPath = ".omo/writer/config.json"

type fileConfig struct {
	Root       string                    `json:"manuscript_root"`
	SkillsDir  string                    `json:"skills_dir"`
	Audience   string                    `json:"audience"`
	Source     string                    `json:"source"`
	Out        string                    `json:"out"`
	Window     int                       `json:"context_window"`
	CodexStore string                    `json:"codex_store,omitempty"`
	Providers  map[string]providerConfig `json:"providers"`
	Roles      roleConfig                `json:"roles"`
	Search     *searchConfig             `json:"search_mcp"`
}

type providerConfig struct {
	BaseURL   string `json:"base_url"`
	APIKeyEnv string `json:"api_key_env"`
}

type roleConfig struct {
	Fast   selection `json:"fast"`
	Strong selection `json:"strong"`
}

type selection struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

type searchConfig struct {
	Command    []string          `json:"command"`
	ForwardEnv []string          `json:"forward_env"`
	URL        string            `json:"url"`
	Headers    map[string]string `json:"headers"`
	HeaderEnv  map[string]string `json:"header_env"`
	FetchTools []string          `json:"fetch_tools"`
}

func loadConfig(path string, explicit bool) (fileConfig, error) {
	cfg := fileConfig{
		Root:      ".omo/writer",
		Providers: map[string]providerConfig{},
		Roles: roleConfig{
			Fast:   selection{Provider: "openai", Model: "gpt-4.1-mini"},
			Strong: selection{Provider: "openai", Model: "gpt-4.1"},
		},
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) && !explicit {
		return cfg, nil
	}
	if err != nil {
		return cfg, fmt.Errorf("open config %q: %w", path, err)
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("decode config %q: %w", path, err)
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return cfg, fmt.Errorf("config %q must contain one JSON object", path)
	}
	return cfg, nil
}

func (cfg fileConfig) codexStorePath() (string, error) {
	if cfg.CodexStore != "" {
		if strings.TrimSpace(cfg.CodexStore) == "" {
			return "", errors.New("codex_store must not be whitespace only")
		}
		return filepath.Clean(cfg.CodexStore), nil
	}
	return codexauth.DefaultPath()
}

func (cfg fileConfig) codexSource() (*codexauth.FileSource, error) {
	_, configured := cfg.Providers["codex"]
	usedByRole := cfg.Roles.Fast.Provider == "codex" || cfg.Roles.Strong.Provider == "codex"
	if !configured && !usedByRole {
		return nil, nil
	}
	path, err := cfg.codexStorePath()
	if err != nil {
		return nil, err
	}
	source, err := codexauth.OpenFileSource(path, auth.RefreshConfig{})
	if errors.Is(err, os.ErrNotExist) {
		err = &auth.Error{Stage: "token", Message: "missing subscription credentials", LoginRequired: true, Cause: err}
	}
	return source, withLoginHint(err)
}

type providerSelection struct {
	name, model string
	windows     map[string]int
	codexSource auth.Source
	logger      *slog.Logger
}

func (cfg fileConfig) build(source auth.Source, logger *slog.Logger) (engine.Engine, error) {
	providers := make([]llm.Provider, 0, len(cfg.Providers)+2)
	needed := map[string]string{}
	for id := range cfg.Providers {
		needed[id] = ""
	}
	for _, role := range []selection{cfg.Roles.Fast, cfg.Roles.Strong} {
		if strings.TrimSpace(role.Provider) == "" || strings.TrimSpace(role.Model) == "" {
			return nil, errors.New("fast and strong roles require a provider and model")
		}
		if needed[role.Provider] == "" {
			needed[role.Provider] = role.Model
		}
	}
	for name, model := range needed {
		windows := map[string]int{}
		for _, role := range []selection{cfg.Roles.Fast, cfg.Roles.Strong} {
			if role.Provider == name && cfg.Window > 0 {
				windows[role.Model] = cfg.Window
			}
		}
		p, err := cfg.Providers[name].provider(providerSelection{
			name: name, model: model, windows: windows, codexSource: source, logger: logger,
		})
		if err != nil {
			return nil, err
		}
		providers = append(providers, p)
	}
	search, err := cfg.Search.connector()
	if err != nil {
		return nil, err
	}
	if cfg.Window < 0 {
		return nil, errors.New("context_window must be positive when set")
	}
	protected := []string{credentialPath}
	stages := []engine.ProtectedFilePattern{
		{Directory: filepath.Dir(credentialPath), Pattern: credentialStagePattern},
	}
	protectCodexStore := func(path string) {
		protected = append(protected, path)
		// Match the os.CreateTemp pattern used by codexauth/storage.go.
		stages = append(stages, engine.ProtectedFilePattern{Directory: filepath.Dir(path), Pattern: ".auth-*"})
	}
	if path, err := codexauth.DefaultPath(); err == nil {
		protectCodexStore(path)
	}
	if cfg.CodexStore != "" {
		path, err := cfg.codexStorePath()
		if err != nil {
			return nil, err
		}
		protectCodexStore(path)
	}
	return engine.New(engine.Config{
		Root: cfg.Root, SkillsDir: cfg.SkillsDir,
		ProtectedPaths:    protected,
		ProtectedPatterns: stages,
		ContextWindow:     cfg.Window, Providers: providers, Search: search,
		Logger: logger,
		Fast:   cfg.Roles.Fast.role(), Strong: cfg.Roles.Strong.role(),
	})
}

func (s selection) role() manuscript.ModelRole {
	return manuscript.ModelRole{Provider: s.Provider, Model: s.Model}
}

func (u providerConfig) provider(s providerSelection) (llm.Provider, error) {
	name, model, windows := s.name, s.model, s.windows
	logger := s.logger
	if logger == nil {
		logger = providerLogger(name)
	}
	base := strings.TrimRight(u.BaseURL, "/")
	if u.BaseURL != "" && !httpEndpoint(base) {
		return nil, fmt.Errorf("invalid base_url for provider %q", name)
	}
	if name == "codex" {
		opts := []codex.ProviderOption{
			codex.WithAuthSource(s.codexSource),
			codex.WithModelContextWindows(windows),
			codex.WithLogger(logger),
		}
		if base != "" {
			opts = append(opts, codex.WithBaseURL(base))
		}
		return safeProvider{Provider: codex.NewProvider(model, opts...)}, nil
	}
	if !isKeyProvider(name) {
		return nil, fmt.Errorf("unknown provider %q", name)
	}
	key, _, err := u.resolveKey(name, credentialPath)
	if err != nil {
		return nil, err
	}
	switch name {
	case "openai":
		opts := []openai.ProviderOption{openai.WithModelContextWindows(windows), openai.WithLogger(logger)}
		if base != "" {
			opts = append(opts, openai.WithBaseURL(base))
		}
		return safeProvider{Provider: openai.NewProvider(key, model, opts...)}, nil
	case "openai_responses":
		opts := []openairesponses.ProviderOption{
			openairesponses.WithModelContextWindows(windows),
			openairesponses.WithLogger(logger),
		}
		if base != "" {
			opts = append(opts, openairesponses.WithBaseURL(base))
		}
		return safeProvider{Provider: openairesponses.NewProvider(key, model, opts...)}, nil
	default: // glm is the only remaining supported key provider.
		opts := []glm.ProviderOption{glm.WithModelContextWindows(windows), glm.WithLogger(logger)}
		if base != "" {
			opts = append(opts, glm.WithBaseURL(base))
		}
		return safeProvider{Provider: glm.NewProvider(key, model, opts...)}, nil
	}
}

func httpEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") &&
		u.Hostname() != "" && u.User == nil && u.Fragment == ""
}

func (s *searchConfig) connector() (engine.SearchToolsProvider, error) {
	if s == nil {
		return nil, nil
	}
	cfg := searchmcp.Config{Command: s.Command, URL: s.URL, FetchTools: s.FetchTools}
	switch {
	case len(s.Command) > 0 && s.URL == "":
		if strings.TrimSpace(s.Command[0]) == "" || len(s.Headers)+len(s.HeaderEnv) > 0 {
			return nil, errors.New("stdio search_mcp needs a command and does not accept headers")
		}
		cfg.Env = make([]string, 0, len(s.ForwardEnv))
		for _, name := range s.ForwardEnv {
			if name == "" || strings.ContainsAny(name, "=\x00") {
				return nil, errors.New("invalid search_mcp forward_env entry")
			}
			if value, ok := os.LookupEnv(name); ok {
				cfg.Env = append(cfg.Env, name+"="+value)
			}
		}
	case len(s.Command) == 0 && httpEndpoint(s.URL):
		if len(s.ForwardEnv) != 0 {
			return nil, errors.New("HTTP search_mcp does not accept forward_env")
		}
		headers := make(http.Header, len(s.Headers)+len(s.HeaderEnv))
		for name, value := range s.Headers {
			headers.Set(name, value)
		}
		for name, variable := range s.HeaderEnv {
			if value, ok := os.LookupEnv(variable); ok {
				headers.Set(name, value)
			}
		}
		cfg.Headers = make(map[string]string, len(headers))
		for name := range headers {
			cfg.Headers[name] = headers.Get(name)
		}
	default:
		return nil, errors.New("search_mcp requires one stdio command or HTTP URL")
	}
	return func(ctx context.Context, capture engine.Capture) ([]tool.Tool, func(), error) {
		return searchmcp.Connect(ctx, cfg, capture)
	}, nil
}

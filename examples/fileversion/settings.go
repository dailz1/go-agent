package main

// The options of the run subcommand.
//
// The options name the managed directory and, unless the owner names
// them, the version repository, the root registry and the session store
// beside it and outside the managed scope: a repository inside the
// directory it versions would capture itself. The settings also carry
// the quota of a new repository, the iteration cap of a run and the
// paths a codemode script may write.

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/llm/openai"
)

// errHelp asks for the usage.
var errHelp = fmt.Errorf("usage")

// runSettings are the options of the run subcommand.
type runSettings struct {
	// Workspace is the managed directory.
	Workspace string

	// Repository, Registry and Store are the version repository, the root
	// registry file and the session store directory.
	Repository string
	Registry   string
	Store      string

	// Slot is the bounded persistent slot of a writable stage; empty
	// offers no writable stage.
	Slot string

	// Project, Copy and Thread name the ledger, the physical copy and the
	// durable thread.
	Project string
	Copy    string
	Thread  string

	// Quota bounds the repository in bytes; zero keeps the default.
	Quota int64

	// MaxIterations caps the iterations of a run; zero keeps the
	// kernel's default.
	MaxIterations int

	// CodemodePaths are the paths a codemode script may write through the
	// edit tool of the run.
	CodemodePaths []string
}

// parseRunSettings reads the options of the run subcommand.
//
// The version repository, the root registry and the session store
// default to a directory beside the managed directory, outside the
// managed scope: a repository inside the directory it versions would
// capture itself.
func parseRunSettings(args []string) (runSettings, error) {
	settings := runSettings{Project: "main", Copy: "main", Thread: "main"}
	for len(args) > 0 {
		option := args[0]
		args = args[1:]
		if option == "-help" || option == "--help" {
			return settings, errHelp
		}
		if len(args) == 0 {
			return settings, fmt.Errorf("the option %s names no value", option)
		}
		value := args[0]
		args = args[1:]
		var err error
		switch option {
		case "-workspace":
			settings.Workspace = value
		case "-repository":
			settings.Repository = value
		case "-registry":
			settings.Registry = value
		case "-store":
			settings.Store = value
		case "-slot":
			settings.Slot = value
		case "-project":
			settings.Project = value
		case "-copy":
			settings.Copy = value
		case "-thread":
			settings.Thread = value
		case "-quota":
			settings.Quota, err = strconv.ParseInt(value, 10, 64)
		case "-max-iter":
			settings.MaxIterations, err = strconv.Atoi(value)
		case "-codemode-paths":
			settings.CodemodePaths = strings.Split(value, ",")
		default:
			return settings, fmt.Errorf("unknown run option %q", option)
		}
		if err != nil {
			return settings, fmt.Errorf("the option %s names no number: %q", option, value)
		}
	}
	if settings.Workspace == "" {
		return settings, fmt.Errorf("the run names no managed directory: -workspace DIR")
	}
	workspace, err := filepath.Abs(settings.Workspace)
	if err != nil {
		return settings, err
	}
	settings.Workspace = workspace
	beside := filepath.Join(filepath.Dir(workspace), "."+filepath.Base(workspace)+"-fileversion")
	if settings.Repository == "" {
		settings.Repository = filepath.Join(beside, "repository")
	}
	if settings.Registry == "" {
		settings.Registry = filepath.Join(beside, "roots.json")
	}
	if settings.Store == "" {
		settings.Store = filepath.Join(beside, "store")
	}
	if len(settings.CodemodePaths) == 0 {
		settings.CodemodePaths = []string{"codemode.out"}
	}
	return settings, nil
}

// project returns the bootstrap settings of the run.
func (s runSettings) project() projectSettings {
	return projectSettings{
		RepositoryPath: s.Repository, RootRegistryPath: s.Registry, WorkspacePath: s.Workspace,
		Project: s.Project, CopyID: s.Copy, StoreNamespace: storeNamespace, ThreadID: s.Thread, Quota: s.Quota,
	}
}

// stageControl is the directory the durable records of an operation of
// the staging area live in, beside the session store.
func (s runSettings) stageControl() string {
	return filepath.Join(s.Store, "stage-control")
}

// prepare creates the managed directory and the directories the session
// writes outside it.
func (s runSettings) prepare() error {
	for _, dir := range []string{s.Workspace, s.Repository, s.Store, s.stageControl(), filepath.Dir(s.Registry)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create %s: %w", dir, err)
		}
	}
	return nil
}

// provider returns the model provider of the run: the OpenAI-compatible
// adapter over the environment, the way the quickstart example reads it.
func (s runSettings) provider() (llm.Provider, error) {
	key := os.Getenv("OPENAI_API_KEY")
	if key == "" {
		return nil, fmt.Errorf("set OPENAI_API_KEY (OPENAI_MODEL and OPENAI_BASE_URL are optional)")
	}
	model := os.Getenv("OPENAI_MODEL")
	if model == "" {
		model = "gpt-4o-mini"
	}
	var options []openai.ProviderOption
	if baseURL := os.Getenv("OPENAI_BASE_URL"); baseURL != "" {
		options = append(options, openai.WithBaseURL(baseURL))
	}
	return openai.NewProvider(key, model, options...), nil
}

// storeNamespace is the namespace of the session store of the example.
const storeNamespace = "fileversion"

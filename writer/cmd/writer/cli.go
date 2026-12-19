package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/dailz1/go-agent/writer/internal/engine"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
	"github.com/dailz1/go-agent/writer/internal/tui"
)

const help = `Usage:
  writer [--config PATH]                                   (interactive terminal)
  writer new TITLE [--audience TEXT] [--source DIR] [--out DIR] [--config PATH]
  writer run SLUG [--audience TEXT] [--comment TEXT] [--auto] [--config PATH]
  writer approve SLUG [--config PATH]
  writer steer SLUG --key KEY TEXT [--config PATH]
  writer status SLUG [--config PATH]
  writer resume [--config PATH]
  writer list [--config PATH]
  writer login [--mode browser|url|key|none] [--provider openai|openai_responses|glm] [--config PATH]
`

type streams struct {
	in  *os.File
	out io.Writer
	err io.Writer
}

type command struct {
	name, configPath, audience, source, out, comment, key string
	configSet, audienceSet, sourceSet, outSet, commentSet bool
	auto                                                  bool
	loginMode, loginProvider                              string
	args                                                  []string
}

func execute(ctx context.Context, argv []string, stdio streams) int {
	cmd, err := parseCommand(argv)
	if errors.Is(err, flag.ErrHelp) || (err == nil && cmd.name == "" && !tui.IsTerminal(stdio.in, stdio.out)) {
		if _, err := fmt.Fprint(stdio.out, help); err != nil {
			return 1
		}
		return 0
	}
	if err != nil {
		fmt.Fprintf(stdio.err, "writer: %v\n%s", err, help)
		return 2
	}
	cfg, err := loadConfig(cmd.configPath, cmd.configSet)
	if err == nil {
		if cmd.name == "login" {
			err = runLogin(ctx, cfg, loginOptions{mode: cmd.loginMode, provider: cmd.loginProvider, streams: stdio})
		} else {
			err = cmd.runConfigured(ctx, cfg, stdio)
		}
	}
	if err != nil {
		fmt.Fprintf(stdio.err, "writer: %v\n", err)
		return 1
	}
	return 0
}

func parseCommand(argv []string) (command, error) {
	cmd := command{}
	if len(argv) > 0 && !strings.HasPrefix(argv[0], "-") {
		cmd.name, argv = argv[0], argv[1:]
	}
	flags := flag.NewFlagSet(cmd.name, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&cmd.configPath, "config", defaultConfigPath, "JSON config path")
	var positional int
	var modeSet, providerSet bool
	switch cmd.name {
	case "", "resume", "list":
	case "login":
		flags.StringVar(&cmd.loginMode, "mode", "", "browser, url, key, or none")
		flags.StringVar(&cmd.loginProvider, "provider", "", "key provider (required for non-TTY key login)")
	case "new":
		positional = 1
		flags.StringVar(&cmd.audience, "audience", "", "confirmed reader profile")
		flags.StringVar(&cmd.source, "source", "", "local material directory")
		flags.StringVar(&cmd.out, "out", "", "delivery root")
	case "run":
		positional = 1
		flags.StringVar(&cmd.audience, "audience", "", "confirm the reader profile")
		flags.StringVar(&cmd.comment, "comment", "", "revise the outline")
		flags.BoolVar(&cmd.auto, "auto", false, "automatically approve the submitted outline")
	case "approve", "status":
		positional = 1
	case "steer":
		positional = 2
		flags.StringVar(&cmd.key, "key", "", "stable idempotency key")
	default:
		return cmd, fmt.Errorf("unknown command %q", cmd.name)
	}
	if err := flags.Parse(interspersed(flags, argv)); err != nil {
		return cmd, err
	}
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "config":
			cmd.configSet = true
		case "audience":
			cmd.audienceSet = true
		case "source":
			cmd.sourceSet = true
		case "out":
			cmd.outSet = true
		case "comment":
			cmd.commentSet = true
		case "mode":
			modeSet = true
		case "provider":
			providerSet = true
		}
	})
	if cmd.name == "login" {
		switch cmd.loginMode {
		case "browser", "url", "key", "none":
		case "":
			if modeSet {
				return cmd, errors.New("--mode must be browser, url, key, or none")
			}
		default:
			return cmd, errors.New("--mode must be browser, url, key, or none")
		}
		if providerSet && (cmd.loginMode != "key" || !isKeyProvider(cmd.loginProvider)) {
			return cmd, errors.New("--provider requires --mode key and openai, openai_responses, or glm")
		}
	}
	cmd.args = flags.Args()
	if len(cmd.args) != positional {
		return cmd, fmt.Errorf("%s expects %d positional argument(s)", cmd.name, positional)
	}
	if cmd.name == "steer" && strings.TrimSpace(cmd.key) == "" {
		return cmd, errors.New("steer requires a nonblank --key")
	}
	if cmd.name != "" && cmd.name != "new" && len(cmd.args) > 0 {
		if err := manuscript.ValidSlug(cmd.args[0]); err != nil {
			return cmd, err
		}
	}
	for _, value := range []string{cmd.configPath, cmd.audience, cmd.source, cmd.out, cmd.comment} {
		if value != "" && strings.TrimSpace(value) == "" {
			return cmd, errors.New("flag values must not be whitespace only")
		}
	}
	if cmd.configPath == "" || cmd.commentSet && cmd.comment == "" || cmd.audienceSet && cmd.audience == "" {
		return cmd, errors.New("--config, --comment, and --audience require nonempty values")
	}
	for _, arg := range cmd.args {
		if strings.TrimSpace(arg) == "" {
			return cmd, errors.New("positional arguments must not be blank")
		}
	}
	return cmd, nil
}

func (cmd command) runConfigured(ctx context.Context, cfg fileConfig, stdio streams) (err error) {
	source := &lazyCodexSource{open: cfg.codexSource}
	// TUI.Run joins its workers before returning; only then can the command release the lock.
	defer func() { err = errors.Join(err, source.Close()) }()
	var logger *slog.Logger
	if cmd.name == "" {
		logger = slog.New(slog.DiscardHandler)
	}
	e, err := cfg.build(source, logger)
	if err != nil {
		return err
	}
	return cmd.run(ctx, e, cfg, stdio)
}

// flag stops at the first positional. Keep flag parsing in FlagSet, but allow
// the documented title/slug-first spelling and a literal tail after --.
func interspersed(flags *flag.FlagSet, args []string) []string {
	options := make([]string, 0, len(args))
	positionals := make([]string, 0, len(args))
	for len(args) != 0 {
		arg := args[0]
		args = args[1:]
		if arg == "--" {
			positionals = append(positionals, args...)
			break
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			positionals = append(positionals, arg)
			continue
		}
		options = append(options, arg)
		name, _, inline := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		f := flags.Lookup(name)
		if inline || f == nil || len(args) == 0 {
			continue
		}
		if b, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
			continue
		}
		options = append(options, args[0])
		args = args[1:]
	}
	if len(positionals) == 0 {
		return options
	}
	return append(append(options, "--"), positionals...)
}

func (cmd command) run(ctx context.Context, e engine.Engine, cfg fileConfig, stdio streams) error {
	switch cmd.name {
	case "":
		return tui.Run(
			ctx,
			e,
			stdio.in,
			stdio.out,
			cmd.creationOptions(cfg)...,
		)
	case "new":
		opts := append(cmd.creationOptions(cfg), engine.WithTitle(cmd.args[0]))
		slug, err := e.NewArticle(ctx, opts...)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdio.out, slug)
		return err
	case "run":
		return cmd.advance(ctx, e, stdio)
	case "approve":
		status, err := e.Approve(ctx, cmd.args[0])
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(stdio.out, "%s\t%s\n", status.Slug, status.Stage)
		return err
	case "steer":
		id, err := e.Steer(
			ctx,
			cmd.args[0],
			cmd.key,
			cmd.args[1],
		)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdio.out, id)
		return err
	case "status":
		status, err := e.Status(ctx, cmd.args[0])
		if err != nil {
			return err
		}
		return printStatus(stdio.out, status)
	case "list", "resume":
		return printList(ctx, e, stdio.out, cmd.name == "resume")
	default:
		return fmt.Errorf("invalid command %q", cmd.name)
	}
}

func (cmd command) creationOptions(cfg fileConfig) []engine.NewOption {
	opts := []engine.NewOption{}
	if !cmd.audienceSet {
		cmd.audience = cfg.Audience
	}
	if !cmd.sourceSet {
		cmd.source = cfg.Source
	}
	if !cmd.outSet {
		cmd.out = cfg.Out
	}
	if cmd.audience != "" {
		opts = append(opts, engine.WithInitialAudience(cmd.audience))
	}
	if cmd.source != "" {
		opts = append(opts, engine.WithSourceDir(cmd.source))
	}
	if cmd.out != "" {
		opts = append(opts, engine.WithInitialOutputDir(cmd.out))
	}
	return opts
}

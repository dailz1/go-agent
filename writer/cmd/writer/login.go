package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/charmbracelet/x/term"
	"github.com/dailz1/go-agent/codexauth"
)

type loginOptions struct {
	mode, provider string
	streams
}

type loginPrompt struct {
	input      *bufio.Scanner
	out        io.Writer
	secret     func(string) (string, error)
	cancelable bool
}

func runLogin(ctx context.Context, cfg fileConfig, opts loginOptions) (err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	tty := opts.in != nil && term.IsTerminal(opts.in.Fd())
	if !tty && opts.mode == "key" && opts.provider == "" {
		return errors.New("non-TTY key login requires --provider")
	}
	prompt := loginPrompt{out: opts.err, input: bufio.NewScanner(opts.in)}
	promptsOnTTY := tty && (opts.mode == "" || opts.mode == "key" || opts.mode == "url")
	if promptsOnTTY || opts.mode == "key" {
		closePrompt, err := prompt.useInput(ctx, opts.in, tty)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, closePrompt()) }()
	}
	mode := opts.mode
	if mode == "" && tty {
		_, err := fmt.Fprintln(opts.err, `请选择登录方式：
  1. ChatGPT 浏览器登录
  2. ChatGPT 打印 URL 登录
  3. API key 登录
  4. 跳过，继续用环境变量`)
		if err != nil {
			return err
		}
		mode, err = prompt.choose("Choice [1]: ", map[string]string{
			"": "browser", "1": "browser", "2": "url", "3": "key", "4": "none",
		})
		if err != nil {
			return err
		}
	}
	switch mode {
	case "", "browser", "url":
		opts.mode = mode
		loginCfg, err := cfg.codexLoginConfig(opts, tty)
		if err != nil {
			return err
		}
		if tty && loginCfg.Headless && prompt.cancelable {
			return loginCodex(ctx, cfg, opts.out, codexLogin{config: loginCfg, paste: &prompt, cancel: cancel})
		}
		return loginCodex(ctx, cfg, opts.out, codexLogin{config: loginCfg})
	case "key":
		return loginKey(ctx, cfg, opts, prompt, tty)
	case "none":
		return cfg.printLoginStatus(opts.out, "已跳过，凭证未更改", "")
	default:
		return errors.New("invalid login mode")
	}
}

func (cfg fileConfig) codexLoginConfig(opts loginOptions, tty bool) (codexauth.LoginConfig, error) {
	path, err := cfg.codexStorePath()
	if err != nil {
		return codexauth.LoginConfig{}, err
	}
	manual := !tty || opts.mode == "url"
	loginCfg := codexauth.LoginConfig{Path: path, Output: opts.err, Headless: manual}
	if !manual {
		loginCfg.OnAuthorize = openBrowser
		return loginCfg, nil
	}
	if !tty && opts.mode != "url" {
		if _, err := fmt.Fprintln(opts.err, "Non-TTY stdin: using manual URL authorization."); err != nil {
			return codexauth.LoginConfig{}, err
		}
	}
	_, err = fmt.Fprintln(opts.err, "在浏览器打开下方 URL。")
	return loginCfg, err
}

func loginKey(ctx context.Context, cfg fileConfig, opts loginOptions, prompt loginPrompt, tty bool) error {
	name := opts.provider
	if name == "" {
		var err error
		name, err = prompt.choose("Provider [1=openai, 2=openai_responses, 3=glm]: ", map[string]string{
			"1": "openai", "2": "openai_responses", "3": "glm",
			"openai": "openai", "openai_responses": "openai_responses", "glm": "glm",
		})
		if err != nil {
			return err
		}
	}
	var key string
	if tty {
		var readErr error
		key, readErr = prompt.secret(name + " API key（输入不回显）: ")
		_, newlineErr := fmt.Fprintln(opts.err)
		if err := errors.Join(readErr, newlineErr); err != nil {
			return fmt.Errorf("read API key: %w", err)
		}
	} else {
		var err error
		key, err = prompt.line()
		if err != nil {
			return fmt.Errorf("read API key: %w", err)
		}
		if _, err := prompt.line(); !errors.Is(err, io.EOF) {
			if err != nil {
				return fmt.Errorf("read API key framing: %w", err)
			}
			return errors.New("stdin must contain exactly one API key line")
		}
	}
	if key == "" {
		return errors.New("API key must not be blank")
	}
	if tty {
		if _, err := fmt.Fprintf(opts.err, "保存 %s 的 API key？[y/N]: ", name); err != nil {
			return err
		}
		answer, err := prompt.line()
		if err != nil {
			return err
		}
		if !strings.EqualFold(answer, "y") && !strings.EqualFold(answer, "yes") {
			return cfg.printLoginStatus(opts.out, "未保存 API key", "")
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := saveKey(credentialPath, keyCredential{Provider: name, APIKey: key}); err != nil {
		return fmt.Errorf("save writer credentials: %w", err)
	}
	return cfg.printLoginStatus(opts.out, "已保存 "+name+" API key", name)
}

func (p loginPrompt) choose(label string, options map[string]string) (string, error) {
	for {
		if _, err := fmt.Fprint(p.out, label); err != nil {
			return "", err
		}
		line, err := p.line()
		if err != nil {
			return "", err
		}
		if choice, ok := options[line]; ok {
			return choice, nil
		}
		if _, err := fmt.Fprintln(p.out, "无效选项，请重试。"); err != nil {
			return "", err
		}
	}
}

func (p loginPrompt) line() (string, error) {
	if p.input.Scan() {
		return strings.TrimSpace(p.input.Text()), nil
	}
	if err := p.input.Err(); err != nil {
		return "", err
	}
	return "", io.EOF
}

func (cfg fileConfig) printLoginStatus(out io.Writer, action, savedProvider string) error {
	sources := make([]string, 0, 2)
	for _, role := range []struct {
		name string
		selection
	}{
		{name: "fast", selection: cfg.Roles.Fast},
		{name: "strong", selection: cfg.Roles.Strong},
	} {
		source := "未配置凭证"
		switch {
		case role.Provider == "codex":
			source = cfg.codexLoginStatus(savedProvider)
		case isKeyProvider(role.Provider):
			if _, resolved, err := cfg.Providers[role.Provider].resolveKey(role.Provider, credentialPath); err == nil {
				source = resolved
			}
		}
		sources = append(sources, fmt.Sprintf("%s(%q)=%s", role.name, role.Provider, source))
	}
	_, err := fmt.Fprintf(out, "%s；%s；再次运行 writer login 可更换凭证。\n", action, strings.Join(sources, "，"))
	return err
}

func (cfg fileConfig) codexLoginStatus(savedProvider string) string {
	if savedProvider != "codex" {
		path, err := cfg.codexStorePath()
		if err != nil {
			return "未配置凭证"
		}
		// Status only needs a snapshot; Load does not acquire the writer lock.
		state, err := codexauth.Load(path)
		if err != nil || state.Token.AccountID == "" {
			return "未配置凭证"
		}
	}
	return "codexauth"
}

func openBrowser(ctx context.Context, address string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	switch runtime.GOOS {
	case "darwin":
		return exec.CommandContext(ctx, "open", address).Run()
	case "windows":
		return exec.CommandContext(
			ctx,
			"rundll32",
			"url.dll,FileProtocolHandler",
			address,
		).Run()
	default:
		return exec.CommandContext(ctx, "xdg-open", address).Run()
	}
}

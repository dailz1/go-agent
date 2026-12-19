package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/dailz1/go-agent/codexauth"
	"github.com/dailz1/go-agent/llm/codex/auth"
)

type codexLogin struct {
	config codexauth.LoginConfig
	paste  *loginPrompt
	cancel context.CancelFunc
}

func loginCodex(ctx context.Context, cfg fileConfig, out io.Writer, login codexLogin) error {
	var pasted <-chan struct{}
	if login.paste != nil {
		login.config.OnAuthorize = func(ctx context.Context, _ string) error {
			done := make(chan struct{})
			pasted = done
			go func() {
				defer close(done)
				readCodexCallback(ctx, *login.paste)
			}()
			return nil
		}
	}
	_, err := codexauth.Login(ctx, login.config)
	if pasted != nil {
		login.cancel() // Interrupt the terminal read when the browser completes authorization.
		<-pasted
	}
	if err != nil {
		return err
	}
	return cfg.printLoginStatus(out, "已保存 ChatGPT 登录", "codex")
}

func readCodexCallback(ctx context.Context, prompt loginPrompt) {
	transport := &http.Transport{} // Connect directly to loopback, even when a proxy is configured.
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		Timeout:   5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	for ctx.Err() == nil {
		address, err := prompt.secret("等待浏览器回调，或粘贴完整回调 URL（不回显）: ")
		fmt.Fprintln(prompt.out)
		if err != nil {
			return
		}
		if submitCodexCallback(ctx, client, address) == nil {
			return
		}
		if ctx.Err() == nil {
			fmt.Fprintln(prompt.out, "回调 URL 无效或未被接受，请重试。")
		}
	}
}

func submitCodexCallback(ctx context.Context, client *http.Client, address string) error {
	pasted, err := url.Parse(address)
	if err != nil {
		return errors.New("invalid callback URL")
	}
	redirect, err := url.Parse(auth.RedirectURI)
	if err != nil {
		return errors.New("invalid Codex redirect URI")
	}
	originMatches := pasted.Scheme == redirect.Scheme && pasted.Host == redirect.Host
	pathMatches := pasted.Path == redirect.Path && pasted.RawPath == ""
	hasExtras := pasted.User != nil || pasted.Fragment != "" || pasted.RawQuery == ""
	if !originMatches || !pathMatches || hasExtras {
		return errors.New("invalid callback URL")
	}
	// Only the query is user-supplied. The codexauth listener still validates state and code.
	redirect.Host = "127.0.0.1:" + redirect.Port()
	redirect.RawQuery = pasted.RawQuery
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, redirect.String(), nil)
	if err != nil {
		return errors.New("invalid callback request")
	}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("callback request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("callback not accepted")
	}
	return nil
}

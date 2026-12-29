package oauth

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"
)

const codexCallbackPath = "/auth/callback"

// CodexBrowser owns the loopback listener and single-use callback for one sign-in.
type CodexBrowser struct {
	URL      string
	redirect string
	state    string
	pkce     PKCE
	server   *http.Server
	callback chan callbackResult
	once     sync.Once
}

// StartCodexBrowser prepares the authorization link and listens on a Codex loopback port.
func StartCodexBrowser(ctx context.Context) (*CodexBrowser, error) {
	return startCodexBrowser(ctx, 1455, 1457)
}

func startCodexBrowser(ctx context.Context, port, fallback int) (*CodexBrowser, error) {
	pkce, err := newPKCE()
	if err != nil {
		return nil, err
	}
	state, err := newState()
	if err != nil {
		return nil, err
	}
	var config net.ListenConfig
	listen := func(port int) (net.Listener, error) {
		return config.Listen(ctx, "tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	}
	listener, err := listen(port)
	if errors.Is(err, syscall.EADDRINUSE) {
		listener, err = listen(fallback)
	}
	if err != nil {
		return nil, fmt.Errorf("start Codex browser callback: %w", err)
	}
	redirect := fmt.Sprintf("http://localhost:%d%s", listener.Addr().(*net.TCPAddr).Port, codexCallbackPath)
	query := url.Values{
		"response_type": {"code"}, "client_id": {codexClientID}, "redirect_uri": {redirect},
		"scope": {"openid profile email offline_access"}, "code_challenge": {pkce.Challenge},
		"code_challenge_method": {"S256"}, "id_token_add_organizations": {"true"},
		"codex_cli_simplified_flow": {"true"}, "state": {state}, "originator": {"opencode"},
	}
	flow := &CodexBrowser{
		URL: codexIssuer + "/oauth/authorize?" + query.Encode(), redirect: redirect,
		state: state, pkce: pkce, callback: make(chan callbackResult, 1),
	}
	flow.server = &http.Server{Handler: http.HandlerFunc(flow.handle), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = flow.server.Serve(listener) }()
	return flow, nil
}

func (flow *CodexBrowser) matchesState(query url.Values) bool {
	return subtle.ConstantTimeCompare([]byte(query.Get("state")), []byte(flow.state)) == 1
}

func (flow *CodexBrowser) deliver(result callbackResult) {
	flow.once.Do(func() { flow.callback <- result })
}

func (flow *CodexBrowser) handle(w http.ResponseWriter, r *http.Request) {
	if r.URL.EscapedPath() != codexCallbackPath {
		http.NotFound(w, r)
		return
	}
	query := r.URL.Query()
	result := codexRedirectResult(query)
	if result.err == nil {
		switch {
		case result.code == "":
			result.err = errors.New("Missing authorization code") //nolint:staticcheck // Match OpenCode OAuth attempt status.
		case !flow.matchesState(query):
			result.err = errors.New("Invalid OAuth state") //nolint:staticcheck // Match OpenCode OAuth attempt status.
		}
	}
	if result.err != nil {
		writeCallbackHTML(w, http.StatusBadRequest, result.err.Error())
	} else {
		writeCallbackPage(w, http.StatusOK, "Authorization successful. You can close this window and return to Opcode42.", true)
	}
	flow.deliver(result)
}

// Submit accepts the returned URL when the browser cannot reach the loopback listener.
func (flow *CodexBrowser) Submit(text string) string {
	redirect, err := url.Parse(strings.TrimSpace(text))
	if err != nil || !redirect.IsAbs() || ((redirect.Scheme == "http" || redirect.Scheme == "https") && redirect.Hostname() == "") {
		return "Paste the full URL from the browser's address bar"
	}
	query := redirect.Query()
	if !flow.matchesState(query) {
		return "This URL belongs to a different sign-in"
	}
	result := codexRedirectResult(query)
	if result.err == nil && result.code == "" {
		return "The URL does not contain an authorization code"
	}
	flow.deliver(result)
	return ""
}

func codexRedirectResult(query url.Values) callbackResult {
	detail := query.Get("error_description")
	if !query.Has("error_description") {
		detail = query.Get("error")
	}
	if detail != "" {
		return callbackResult{err: errors.New(detail)}
	}
	return callbackResult{code: query.Get("code")}
}

// Await exchanges the first authorization code for a stored Codex credential.
func (flow *CodexBrowser) Await(ctx context.Context) (json.RawMessage, error) {
	return flow.await(ctx, codexTokenClient)
}

func (flow *CodexBrowser) await(ctx context.Context, client *http.Client) (json.RawMessage, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-flow.callback:
		flow.Close()
		if result.err != nil {
			return nil, result.err
		}
		return exchangeCodexCode(ctx, client, CodexBrowserMethod, result.code, flow.redirect, flow.pkce.Verifier)
	}
}

// Close releases the listener and lets an active browser response finish.
func (flow *CodexBrowser) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if flow.server.Shutdown(ctx) != nil {
		_ = flow.server.Close()
	}
}

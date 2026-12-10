package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/server"
)

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// authServer is an httptest server standing in for a Taskwondo API with the
// OAuth authorization server: discovery documents, token and revoke
// endpoints, and resource routes that check the bearer.
type authServer struct {
	*httptest.Server
	t *testing.T

	mu             sync.Mutex
	prmMode        string // "ok", "404", "html", "wrong-resource", "500", "429"
	metaStatus     int    // non-zero: the authorization server metadata answers this status
	endpoints      map[string]string
	redirectTo     string // /redirect/* answers 307 to redirectTo + the same path
	onRevoke       func(token string)
	issuer         string // "" means the server's own URL
	grantTypes     []string
	codes          map[string]codeGrant
	access         map[string]bool
	refresh        map[string]bool // live refresh tokens
	rotated        map[string]bool
	revoked        []string
	refreshCalls   int
	replays        int
	refreshDelay   time.Duration
	refreshFail    int // HTTP status to answer refreshes with (0 = normal)
	legacyKeys     map[string]bool
	rejectAccess   map[string]bool
	resourceAuths  []string
	tokenUserAgent string
}

type codeGrant struct {
	challenge, redirectURI string
}

func newAuthServer(t *testing.T) *authServer {
	t.Helper()
	a := &authServer{
		t: t, prmMode: "ok",
		codes: map[string]codeGrant{}, access: map[string]bool{}, refresh: map[string]bool{},
		rotated: map[string]bool{}, legacyKeys: map[string]bool{}, rejectAccess: map[string]bool{},
	}
	a.Server = httptest.NewServer(http.HandlerFunc(a.serve))
	t.Cleanup(a.Close)
	return a
}

func (a *authServer) iss() string {
	if a.issuer != "" {
		return a.issuer
	}
	return a.URL
}

func (a *authServer) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch r.URL.Path {
	case "/.well-known/oauth-protected-resource/api":
		switch a.prmMode {
		case "404":
			http.NotFound(w, r)
		case "html":
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, "<!doctype html><html><body>app</body></html>")
		case "wrong-resource":
			writeJSON(w, map[string]any{"resource": "https://elsewhere.example.com/api"})
		case "500":
			http.Error(w, "boom", http.StatusInternalServerError)
		case "429":
			w.Header().Set("Retry-After", "1")
			http.Error(w, "slow down", http.StatusTooManyRequests)
		default:
			writeJSON(w, map[string]any{"resource": a.URL + "/api", "authorization_servers": []string{a.iss()}})
		}
	case "/.well-known/oauth-authorization-server":
		if a.metaStatus != 0 {
			http.Error(w, "unavailable", a.metaStatus)
			return
		}
		doc := map[string]any{
			"issuer":                           a.iss(),
			"authorization_endpoint":           a.URL + "/oauth/authorize",
			"token_endpoint":                   a.URL + "/api/v1/oauth/token",
			"revocation_endpoint":              a.URL + "/api/v1/oauth/revoke",
			"code_challenge_methods_supported": []string{"S256"},
			"authorization_response_iss_parameter_supported": true,
		}
		if a.grantTypes != nil {
			doc["grant_types_supported"] = a.grantTypes
		}
		for k, v := range a.endpoints {
			doc[k] = v
		}
		writeJSON(w, doc)
	case "/redirect/token", "/redirect/revoke":
		w.Header().Set("Location", a.redirectTo+r.URL.Path)
		w.WriteHeader(http.StatusTemporaryRedirect)
	case "/api/v1/oauth/token":
		a.serveToken(w, r)
	case "/api/v1/oauth/revoke":
		_ = r.ParseForm()
		if a.onRevoke != nil {
			a.onRevoke(r.PostForm.Get("token"))
		}
		a.revoked = append(a.revoked, r.PostForm.Get("token"))
		delete(a.refresh, r.PostForm.Get("token"))
		w.WriteHeader(http.StatusOK)
	default:
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		a.resourceAuths = append(a.resourceAuths, tok)
		if (!a.access[tok] && !a.legacyKeys[tok]) || a.rejectAccess[tok] {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"code":"UNAUTHORIZED","message":"invalid token"}}`)
			return
		}
		switch r.URL.Path {
		case "/api/v1/auth/me":
			writeJSON(w, map[string]any{"data": User{ID: "u1", Email: "alice@example.com", DisplayName: "Alice", GlobalRole: "user"}})
		case "/api/v1/default/projects", "/api/v1/acme/projects":
			writeJSON(w, map[string]any{"data": []Project{{Key: "TF", Name: "Tracker"}}})
		default:
			http.NotFound(w, r)
		}
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (a *authServer) issuePairLocked(w http.ResponseWriter) {
	at, rt := "twko_"+randHex(32), "twkor_"+randHex(32)
	a.access[at] = true
	a.refresh[rt] = true
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]any{"access_token": at, "token_type": "Bearer", "expires_in": 3600, "refresh_token": rt, "scope": "taskwondo"})
}

func oauthErr(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error":%q}`, code)
}

func (a *authServer) serveToken(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	a.tokenUserAgent = r.Header.Get("User-Agent")
	f := r.PostForm
	if f.Get("client_id") != firstPartyClientID || r.Header.Get("Authorization") != "" {
		oauthErr(w, 401, "invalid_client")
		return
	}
	if f.Get("resource") != "" && f.Get("resource") != a.URL+"/api" {
		oauthErr(w, 400, "invalid_target")
		return
	}
	switch f.Get("grant_type") {
	case "authorization_code":
		g, ok := a.codes[f.Get("code")]
		delete(a.codes, f.Get("code"))
		if !ok || g.redirectURI != f.Get("redirect_uri") || pkceChallenge(f.Get("code_verifier")) != g.challenge {
			oauthErr(w, 400, "invalid_grant")
			return
		}
		a.issuePairLocked(w)
	case "refresh_token":
		a.refreshCalls++
		rt := f.Get("refresh_token")
		if a.refreshDelay > 0 {
			a.mu.Unlock()
			time.Sleep(a.refreshDelay)
			a.mu.Lock()
		}
		if a.refreshFail != 0 {
			oauthErr(w, a.refreshFail, "server_error")
			return
		}
		if a.rotated[rt] {
			a.replays++
			oauthErr(w, 400, "invalid_grant")
			return
		}
		if !a.refresh[rt] {
			oauthErr(w, 400, "invalid_grant")
			return
		}
		delete(a.refresh, rt)
		a.rotated[rt] = true
		a.issuePairLocked(w)
	default:
		oauthErr(w, 400, "unsupported_grant_type")
	}
}

// browser is a fake user agent: it "approves" the consent page by calling
// the loopback redirect, optionally after forged callbacks that must be
// refused.
type browser struct {
	t      *testing.T
	a      *authServer
	forged bool
	errorQ string // send ?error=<this> instead of a code
	never  bool   // never come back to the loopback listener

	mu           sync.Mutex
	forgedStatus []int
	finalStatus  int
	finalBody    string
	opened       []string
	done         chan struct{}
}

func newBrowser(t *testing.T, a *authServer) *browser {
	return &browser{t: t, a: a, done: make(chan struct{})}
}

func (b *browser) open(raw string) error {
	b.mu.Lock()
	b.opened = append(b.opened, raw)
	b.mu.Unlock()
	if b.never {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	q := u.Query()
	go func() {
		defer close(b.done)
		get := func(target string) (int, string) {
			resp, err := http.Get(target)
			if err != nil {
				return 0, err.Error()
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, string(body)
		}
		if u.Path == "/auth/cli/authorize" {
			b.a.mu.Lock()
			b.a.legacyKeys["twk_legacy_new"] = true
			b.a.mu.Unlock()
			status, body := get(fmt.Sprintf("http://127.0.0.1:%s/callback?key=twk_legacy_new&theme=dark&brand=%%3Cscript%%3E", q.Get("callback_port")))
			b.mu.Lock()
			b.finalStatus, b.finalBody = status, body
			b.mu.Unlock()
			return
		}
		redirect := q.Get("redirect_uri")
		code := randHex(32)
		b.a.mu.Lock()
		b.a.codes[code] = codeGrant{challenge: q.Get("code_challenge"), redirectURI: redirect}
		b.a.mu.Unlock()
		if b.forged {
			for _, query := range []string{
				"code=evil&state=wrong&iss=" + url.QueryEscape(b.a.iss()),
				"code=evil&iss=" + url.QueryEscape(b.a.iss()),
				"code=evil&state=" + url.QueryEscape(q.Get("state")) + "&iss=https%3A%2F%2Fevil.example.com",
				"code=evil&state=" + url.QueryEscape(q.Get("state")),
			} {
				status, _ := get(redirect + "?" + query)
				b.mu.Lock()
				b.forgedStatus = append(b.forgedStatus, status)
				b.mu.Unlock()
			}
		}
		final := redirect + "?state=" + url.QueryEscape(q.Get("state")) + "&iss=" + url.QueryEscape(b.a.iss())
		if b.errorQ != "" {
			final += "&error=" + url.QueryEscape(b.errorQ)
		} else {
			final += "&code=" + code
		}
		status, body := get(final)
		b.mu.Lock()
		b.finalStatus, b.finalBody = status, body
		b.mu.Unlock()
	}()
	return nil
}

// stdioEnv points the stdio server at a and an empty config directory.
func stdioEnv(t *testing.T, a *authServer) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TASKWONDO_CONFIG_DIR", dir)
	t.Setenv("TASKWONDO_URL", a.URL)
	t.Setenv("TASKWONDO_API_KEY", "")
	t.Setenv("TASKWONDO_NAMESPACE", "")
	return dir
}

func writeCredentials(t *testing.T, dir string, v map[string]any) {
	t.Helper()
	data, _ := json.Marshal(v)
	if err := os.WriteFile(filepath.Join(dir, "credentials.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readCredentials(t *testing.T, dir string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "credentials.json"))
	if err != nil {
		t.Fatalf("credentials.json: %v", err)
	}
	out := map[string]any{}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func readTokenFile(t *testing.T, dir string) *tokenFile {
	t.Helper()
	tf, err := newTokenStore(dir).load()
	if err != nil {
		t.Fatal(err)
	}
	return tf
}

func loginServer(b *browser) (*server.MCPServer, context.Context) {
	return newMCPServer(modeStdio, &toolSession{}, newStdioCredentials()), withBrowser(context.Background(), b.open)
}

// --- discovery ---

func TestDiscoveryFallsBackToLegacy(t *testing.T) {
	for _, mode := range []string{"404", "html", "wrong-resource"} {
		t.Run(mode, func(t *testing.T) {
			a := newAuthServer(t)
			a.prmMode = mode
			srv, notice, err := discoverOAuth(context.Background(), http.DefaultClient, a.URL)
			if err != nil || srv != nil || notice != "" {
				t.Fatalf("got %+v %q %v, want legacy", srv, notice, err)
			}
		})
	}
	t.Run("no authorization_code grant", func(t *testing.T) {
		a := newAuthServer(t)
		a.grantTypes = []string{"client_credentials"}
		srv, _, err := discoverOAuth(context.Background(), http.DefaultClient, a.URL)
		if err != nil || srv != nil {
			t.Fatalf("got %+v %v, want legacy", srv, err)
		}
	})
	t.Run("issuer mismatch", func(t *testing.T) {
		a := newAuthServer(t)
		a.issuer = "https://configured.example.com"
		srv, notice, err := discoverOAuth(context.Background(), http.DefaultClient, a.URL)
		if err != nil || srv != nil || !strings.Contains(notice, "This server's BASE_URL is https://configured.example.com") {
			t.Fatalf("got %+v %q %v", srv, notice, err)
		}
	})
	t.Run("endpoints off the issuer's origin", func(t *testing.T) {
		for _, key := range []string{"authorization_endpoint", "token_endpoint", "revocation_endpoint"} {
			for _, other := range []string{"https://evil.example.com/x", "SAME-HOST-OTHER-PORT", "SAME-HOST-HTTPS"} {
				a := newAuthServer(t)
				u, _ := url.Parse(a.URL)
				switch other {
				case "SAME-HOST-OTHER-PORT":
					other = "http://" + u.Hostname() + ":1/x"
				case "SAME-HOST-HTTPS":
					other = "https://" + u.Host + "/x"
				}
				a.endpoints = map[string]string{key: other}
				srv, notice, err := discoverOAuth(context.Background(), http.DefaultClient, a.URL)
				if err != nil || srv != nil || !strings.Contains(notice, "endpoints outside "+a.URL) {
					t.Fatalf("%s=%s: got %+v %q %v, want legacy with a notice", key, other, srv, notice, err)
				}
			}
		}
	})
	t.Run("endpoints on the issuer's origin, any case", func(t *testing.T) {
		a := newAuthServer(t)
		a.endpoints = map[string]string{"token_endpoint": strings.Replace(a.URL, "http://", "HTTP://", 1) + "/api/v1/oauth/token"}
		if srv, notice, err := discoverOAuth(context.Background(), http.DefaultClient, a.URL); err != nil || srv == nil || notice != "" {
			t.Fatalf("got %+v %q %v", srv, notice, err)
		}
	})
	t.Run("supported", func(t *testing.T) {
		a := newAuthServer(t)
		srv, _, err := discoverOAuth(context.Background(), http.DefaultClient, a.URL)
		if err != nil || srv == nil || srv.resource != a.URL+"/api" || srv.issuer != a.URL || !srv.issParamSupported {
			t.Fatalf("got %+v %v", srv, err)
		}
	})
}

// A server that is down, overloaded or unreachable says nothing about OAuth
// support: the sign-in stops with a retryable error instead of minting a
// permanent key through the legacy flow.
func TestDiscoveryOutageIsRetryableNotLegacy(t *testing.T) {
	setups := map[string]func(a *authServer){
		"resource metadata 500": func(a *authServer) { a.prmMode = "500" },
		"resource metadata 429": func(a *authServer) { a.prmMode = "429" },
		"server metadata 503":   func(a *authServer) { a.metaStatus = http.StatusServiceUnavailable },
		"server metadata 429":   func(a *authServer) { a.metaStatus = http.StatusTooManyRequests },
		"no answer":             func(a *authServer) { a.Close() },
	}
	for name, setup := range setups {
		t.Run(name, func(t *testing.T) {
			a := newAuthServer(t)
			stdioEnv(t, a)
			setup(a)
			srv, _, err := discoverOAuth(context.Background(), http.DefaultClient, a.URL)
			if srv != nil || err != errDiscoveryUnavailable {
				t.Fatalf("discover = %+v %v", srv, err)
			}
			b := newBrowser(t, a)
			s, ctx := loginServer(b)
			result := callTool(t, s, ctx, "login", nil)
			if !result.IsError || !strings.Contains(allText(result), "Taskwondo is not reachable right now; try again") {
				t.Fatalf("login = %q", allText(result))
			}
			if strings.Contains(allText(result), a.URL) {
				t.Fatalf("login result names the URL: %q", allText(result))
			}
			if len(b.opened) != 0 {
				t.Fatalf("a browser was opened: %v", b.opened)
			}
		})
	}
}

func TestLegacyLoginWithIssuerMismatchNotice(t *testing.T) {
	a := newAuthServer(t)
	a.issuer = "https://configured.example.com"
	dir := stdioEnv(t, a)
	writeCredentials(t, dir, map[string]any{"url": a.URL, "namespace": "acme", "editor": "vim"})
	b := newBrowser(t, a)
	s, ctx := loginServer(b)

	result := callTool(t, s, ctx, "login", nil)
	if result.IsError {
		t.Fatalf("login: %s", allText(result))
	}
	text := allText(result)
	if !strings.Contains(text, "This server's BASE_URL is https://configured.example.com") {
		t.Fatalf("no notice: %q", text)
	}
	if !strings.Contains(b.opened[0], "/auth/cli/authorize?callback_port=") {
		t.Fatalf("opened %v", b.opened)
	}
	creds := readCredentials(t, dir)
	if creds["api_key"] != "twk_legacy_new" || creds["namespace"] != "acme" || creds["editor"] != "vim" {
		t.Fatalf("credentials = %v", creds)
	}
	<-b.done
	if b.finalStatus != 200 || strings.Contains(b.finalBody, "<script>") || !strings.Contains(b.finalBody, "background-color: #f9fafb") {
		t.Fatalf("legacy page reflects parameters or is not the static light page: %d", b.finalStatus)
	}
}

// --- sign-in ---

func TestOAuthLoginEndToEnd(t *testing.T) {
	a := newAuthServer(t)
	dir := stdioEnv(t, a)
	writeCredentials(t, dir, map[string]any{"url": a.URL, "namespace": "acme", "editor": "vim"})
	b := newBrowser(t, a)
	b.forged = true
	s, ctx := loginServer(b)

	result := callTool(t, s, ctx, "login", nil)
	if result.IsError {
		t.Fatalf("login: %s", allText(result))
	}
	<-b.done
	for i, status := range b.forgedStatus {
		if status != http.StatusBadRequest {
			t.Errorf("forged callback %d answered %d, want 400 and keep waiting", i, status)
		}
	}
	if b.finalStatus != 200 || !strings.Contains(b.finalBody, "You're all set!") {
		t.Fatalf("final page %d", b.finalStatus)
	}

	auth, _ := url.Parse(b.opened[0])
	q := auth.Query()
	if auth.Path != "/oauth/authorize" || q.Get("client_id") != "taskwondo-mcp" || q.Get("code_challenge_method") != "S256" ||
		q.Get("scope") != "taskwondo" || q.Get("resource") != a.URL+"/api" || q.Get("response_type") != "code" ||
		!strings.HasPrefix(q.Get("redirect_uri"), "http://127.0.0.1:") || len(q.Get("state")) != 43 || len(q.Get("code_challenge")) != 43 {
		t.Fatalf("authorize URL %s", b.opened[0])
	}

	tf := readTokenFile(t, dir)
	if tf == nil || !tf.hasTokens() || tf.URL != a.URL || tf.Issuer != a.URL || tf.ClientID != "taskwondo-mcp" ||
		tf.Resource != a.URL+"/api" || tf.Scope != "taskwondo" || tf.AccessExpiresAt.Before(time.Now().Add(50*time.Minute)) {
		t.Fatalf("token file = %+v", tf)
	}
	creds := readCredentials(t, dir)
	if _, ok := creds["api_key"]; ok || creds["namespace"] != "acme" || creds["editor"] != "vim" || creds["url"] != a.URL {
		t.Fatalf("credentials = %v", creds)
	}
	text := allText(result)
	if strings.Contains(text, string(tf.AccessToken)) || strings.Contains(text, string(tf.RefreshToken)) {
		t.Fatal("tool result carries a token")
	}
	if !strings.HasPrefix(a.tokenUserAgent, "taskwondo-mcp/dev (") {
		t.Fatalf("User-Agent = %q", a.tokenUserAgent)
	}
	if runtime.GOOS != "windows" {
		fi, _ := os.Stat(newTokenStore(dir).path())
		di, _ := os.Stat(newTokenStore(dir).dir())
		if fi.Mode().Perm() != 0o600 || di.Mode().Perm() != 0o700 {
			t.Fatalf("modes file %v dir %v", fi.Mode().Perm(), di.Mode().Perm())
		}
	}

	// Tools now use the OAuth token.
	if r := callTool(t, s, context.Background(), "list_projects", nil); r.IsError {
		t.Fatalf("list_projects: %s", allText(r))
	}
	text = allText(callTool(t, s, context.Background(), "whoami", nil))
	if !strings.Contains(text, "Credential: browser sign-in") {
		t.Fatalf("whoami = %q", text)
	}
}

func TestOAuthLoginDenied(t *testing.T) {
	a := newAuthServer(t)
	stdioEnv(t, a)
	b := newBrowser(t, a)
	b.errorQ = "access_denied<script>alert(1)</script>"
	s, ctx := loginServer(b)
	result := callTool(t, s, ctx, "login", nil)
	<-b.done
	if !result.IsError || strings.Contains(allText(result), "<script>") {
		t.Fatalf("result = %q", allText(result))
	}
	if strings.Contains(b.finalBody, "<script>") || !strings.Contains(b.finalBody, "Sign-in failed") {
		t.Fatalf("callback page reflects the error parameter")
	}
}

// signInOnce runs the login tool against a and fails the test on an error.
func signInOnce(t *testing.T, a *authServer) {
	t.Helper()
	b := newBrowser(t, a)
	s, ctx := loginServer(b)
	if r := callTool(t, s, ctx, "login", nil); r.IsError {
		t.Fatalf("login: %s", allText(r))
	}
	<-b.done
}

func TestReloginRevokesThePreviousSessionAfterSaving(t *testing.T) {
	a := newAuthServer(t)
	dir := stdioEnv(t, a)
	old := seedTokenFile(t, a, dir, time.Now().Add(time.Hour))
	var onDisk *tokenFile
	a.onRevoke = func(string) { onDisk, _ = newTokenStore(dir).load() }

	signInOnce(t, a)

	a.mu.Lock()
	revoked := append([]string(nil), a.revoked...)
	a.mu.Unlock()
	if len(revoked) != 1 || revoked[0] != string(old.RefreshToken) {
		t.Fatalf("revoked %v, want only the previous refresh token", revoked)
	}
	if onDisk == nil || !onDisk.hasTokens() || onDisk.RefreshToken == old.RefreshToken {
		t.Fatalf("the previous session was revoked before the new pair was stored: %+v", onDisk)
	}
	if got := readTokenFile(t, dir); got.RefreshToken == old.RefreshToken || string(got.extra["future_field"]) != `"keep me"` {
		t.Fatalf("token file after re-login = %+v", got)
	}
}

func TestFailedReloginKeepsTheSession(t *testing.T) {
	cases := map[string]func(b *browser){
		"denied": func(b *browser) { b.errorQ = "access_denied" },
		"timed out": func(b *browser) {
			old := loginTimeout
			loginTimeout = 200 * time.Millisecond
			b.t.Cleanup(func() { loginTimeout = old })
			b.never = true
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			a := newAuthServer(t)
			dir := stdioEnv(t, a)
			old := seedTokenFile(t, a, dir, time.Now().Add(time.Hour))
			b := newBrowser(t, a)
			setup(b)
			s, ctx := loginServer(b)
			if r := callTool(t, s, ctx, "login", nil); !r.IsError {
				t.Fatalf("login = %q, want an error", allText(r))
			}
			if !b.never {
				<-b.done
			}
			a.mu.Lock()
			revoked, live := len(a.revoked), a.refresh[string(old.RefreshToken)]
			a.mu.Unlock()
			if revoked != 0 || !live {
				t.Fatalf("revoked %d, previous session live %v", revoked, live)
			}
			if got := readTokenFile(t, dir); !got.hasTokens() || got.RefreshToken != old.RefreshToken {
				t.Fatalf("token file = %+v", got)
			}
			// The kept session still works.
			r := callTool(t, newMCPServer(modeStdio, &toolSession{}, newStdioCredentials()), context.Background(), "list_projects", nil)
			if r.IsError {
				t.Fatalf("list_projects after a failed re-login: %s", allText(r))
			}
		})
	}
}

func TestReloginNeverRevokesAnotherServersSession(t *testing.T) {
	a := newAuthServer(t)
	other := newAuthServer(t)
	dir := stdioEnv(t, a)
	seedTokenFile(t, other, dir, time.Now().Add(time.Hour))

	signInOnce(t, a)

	for _, srv := range []*authServer{a, other} {
		srv.mu.Lock()
		n := len(srv.revoked)
		srv.mu.Unlock()
		if n != 0 {
			t.Fatalf("%s got %d revocations", srv.URL, n)
		}
	}
	if got := readTokenFile(t, dir); got.URL != a.URL || !got.hasTokens() {
		t.Fatalf("token file = %+v", got)
	}
}

// sink records every request that reaches it; nothing should.
func newSink(t *testing.T) (*httptest.Server, func() int) {
	t.Helper()
	var mu sync.Mutex
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		writeJSON(w, map[string]any{"access_token": "twko_" + randHex(32), "refresh_token": "twkor_" + randHex(32), "expires_in": 3600, "token_type": "Bearer"})
	}))
	t.Cleanup(srv.Close)
	return srv, func() int { mu.Lock(); defer mu.Unlock(); return hits }
}

func TestTokenPostsDoNotFollowRedirects(t *testing.T) {
	t.Run("code redemption", func(t *testing.T) {
		a := newAuthServer(t)
		sink, hits := newSink(t)
		a.redirectTo = sink.URL
		a.endpoints = map[string]string{"token_endpoint": a.URL + "/redirect/token"}
		dir := stdioEnv(t, a)
		b := newBrowser(t, a)
		s, ctx := loginServer(b)
		r := callTool(t, s, ctx, "login", nil)
		<-b.done
		if !r.IsError || !strings.Contains(allText(r), "HTTP 307") {
			t.Fatalf("login = %q", allText(r))
		}
		if hits() != 0 {
			t.Fatal("the code was forwarded through the redirect")
		}
		if tf := readTokenFile(t, dir); tf != nil {
			t.Fatalf("token file written: %+v", tf)
		}
	})
	t.Run("refresh", func(t *testing.T) {
		a := newAuthServer(t)
		sink, hits := newSink(t)
		a.redirectTo = sink.URL
		dir := stdioEnv(t, a)
		tf := seedTokenFile(t, a, dir, time.Now().Add(-time.Minute))
		tf.TokenEndpoint = a.URL + "/redirect/token"
		if err := newTokenStore(dir).save(tf); err != nil {
			t.Fatal(err)
		}
		r := callTool(t, newMCPServer(modeStdio, &toolSession{}, newStdioCredentials()), context.Background(), "list_projects", nil)
		if !r.IsError || !strings.Contains(allText(r), "try again") {
			t.Fatalf("result = %q", allText(r))
		}
		if hits() != 0 {
			t.Fatal("the refresh token was forwarded through the redirect")
		}
		if got := readTokenFile(t, dir); got.SignedOut || got.RefreshToken != tf.RefreshToken {
			t.Fatalf("a redirect signed the user out: %+v", got)
		}
	})
	t.Run("revoke", func(t *testing.T) {
		a := newAuthServer(t)
		sink, hits := newSink(t)
		a.redirectTo = sink.URL
		dir := stdioEnv(t, a)
		tf := seedTokenFile(t, a, dir, time.Now().Add(time.Hour))
		tf.RevocationEndpoint = a.URL + "/redirect/revoke"
		if err := newTokenStore(dir).save(tf); err != nil {
			t.Fatal(err)
		}
		r := callTool(t, newMCPServer(modeStdio, &toolSession{}, newStdioCredentials()), context.Background(), "logout", nil)
		if r.IsError {
			t.Fatalf("logout: %s", allText(r))
		}
		if hits() != 0 {
			t.Fatal("the refresh token was forwarded through the redirect")
		}
	})
}

// A token file naming endpoints on another host (stale or tampered) never
// sends its refresh token there: the issuer's own paths are used instead.
func TestStoredEndpointsOffTheIssuerAreIgnored(t *testing.T) {
	a := newAuthServer(t)
	sink, hits := newSink(t)
	dir := stdioEnv(t, a)
	tf := seedTokenFile(t, a, dir, time.Now().Add(-time.Minute))
	tf.TokenEndpoint = sink.URL + "/api/v1/oauth/token"
	tf.RevocationEndpoint = sink.URL + "/api/v1/oauth/revoke"
	if err := newTokenStore(dir).save(tf); err != nil {
		t.Fatal(err)
	}
	s := newMCPServer(modeStdio, &toolSession{}, newStdioCredentials())
	if r := callTool(t, s, context.Background(), "list_projects", nil); r.IsError {
		t.Fatalf("list_projects: %s", allText(r))
	}
	if r := callTool(t, s, context.Background(), "logout", nil); r.IsError {
		t.Fatalf("logout: %s", allText(r))
	}
	if hits() != 0 {
		t.Fatalf("the other host got %d requests", hits())
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.refreshCalls != 1 || len(a.revoked) != 1 {
		t.Fatalf("issuer got %d refreshes and %d revocations", a.refreshCalls, len(a.revoked))
	}
}

func TestCallbackPagesAreStatic(t *testing.T) {
	results := make(chan authorizationResult, 1)
	h := newCallbackHandler("expected-state", "https://taskwondo.example.com", true, results)
	for _, query := range []string{
		"state=expected-state&iss=https%3A%2F%2Ftaskwondo.example.com&error=%3Cscript%3Ex%3C%2Fscript%3E&theme=%3Cb%3E&brand=%3Ci%3E",
		"state=bad&error=%3Cscript%3E",
		"state=expected-state&state=expected-state&iss=https%3A%2F%2Ftaskwondo.example.com&code=c",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/callback?"+query, nil))
		body := rec.Body.String()
		if strings.Contains(body, "<script>") || strings.Contains(body, "<b>") || strings.Contains(body, "<i>") {
			t.Fatalf("page reflects the query %q", query)
		}
		if rec.Header().Get("Content-Security-Policy") == "" {
			t.Fatal("no CSP on the callback page")
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/other", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("/other = %d", rec.Code)
	}
}

// --- precedence ---

func TestPrecedenceLegacyKeyLoginLogoutStaysSignedOut(t *testing.T) {
	a := newAuthServer(t)
	a.legacyKeys["twk_old"] = true
	dir := stdioEnv(t, a)
	t.Setenv("TASKWONDO_URL", "")
	writeCredentials(t, dir, map[string]any{"url": a.URL, "api_key": "twk_old", "namespace": "default", "editor": "vim"})
	b := newBrowser(t, a)
	s, ctx := loginServer(b)

	// 4: legacy key
	text := allText(callTool(t, s, context.Background(), "whoami", nil))
	if !strings.Contains(text, legacyKeyWhoamiNote) {
		t.Fatalf("whoami on the legacy key = %q", text)
	}
	// login → 2: token file
	r := callTool(t, s, ctx, "login", nil)
	if r.IsError || !strings.Contains(allText(r), legacyKeyLeftNote) {
		t.Fatalf("login = %q", allText(r))
	}
	tf := readTokenFile(t, dir)
	callTool(t, s, context.Background(), "list_projects", nil)
	a.mu.Lock()
	last := a.resourceAuths[len(a.resourceAuths)-1]
	a.mu.Unlock()
	if last != string(tf.AccessToken) {
		t.Fatal("tools did not switch to the OAuth token")
	}
	// logout → 3: signed out, not back on the legacy key
	r = callTool(t, s, context.Background(), "logout", nil)
	if r.IsError || !strings.HasPrefix(allText(r), "Signed out on this device.") || !strings.Contains(allText(r), legacyKeyLeftNote) {
		t.Fatalf("logout = %q", allText(r))
	}
	a.mu.Lock()
	revoked := append([]string(nil), a.revoked...)
	a.mu.Unlock()
	if len(revoked) != 1 || revoked[0] != string(tf.RefreshToken) {
		t.Fatalf("revoked = %v", revoked)
	}
	after := readTokenFile(t, dir)
	if !after.SignedOut || after.RefreshToken != "" || after.AccessToken != "" || after.URL != a.URL {
		t.Fatalf("tombstone = %+v", after)
	}
	creds := readCredentials(t, dir)
	if creds["api_key"] != "twk_old" || creds["namespace"] != "default" || creds["editor"] != "vim" {
		t.Fatalf("credentials changed: %v", creds)
	}
	r = callTool(t, s, context.Background(), "list_projects", nil)
	if !r.IsError || !strings.Contains(allText(r), "Not signed in. Run the login tool, or set TASKWONDO_API_KEY.") {
		t.Fatalf("after logout = %q", allText(r))
	}
}

func TestLegacyLogoutRemovesOnlyTheKey(t *testing.T) {
	a := newAuthServer(t)
	dir := stdioEnv(t, a)
	writeCredentials(t, dir, map[string]any{"url": a.URL, "api_key": "twk_old", "namespace": "acme", "editor": "vim"})
	s := newMCPServer(modeStdio, &toolSession{}, newStdioCredentials())
	r := callTool(t, s, context.Background(), "logout", nil)
	if r.IsError {
		t.Fatal(allText(r))
	}
	creds := readCredentials(t, dir)
	if _, ok := creds["api_key"]; ok || creds["namespace"] != "acme" || creds["editor"] != "vim" {
		t.Fatalf("credentials = %v", creds)
	}
}

func TestEnvKeyWinsAndEmptyIsUnset(t *testing.T) {
	a := newAuthServer(t)
	a.legacyKeys["twk_env"] = true
	dir := stdioEnv(t, a)
	tf := seedTokenFile(t, a, dir, time.Now().Add(time.Hour))
	s := newMCPServer(modeStdio, &toolSession{}, newStdioCredentials())

	// Empty TASKWONDO_API_KEY (the mcpb bundle's blank field) is unset.
	callTool(t, s, context.Background(), "list_projects", nil)
	t.Setenv("TASKWONDO_API_KEY", "twk_env")
	callTool(t, s, context.Background(), "list_projects", nil)
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.resourceAuths) != 2 || a.resourceAuths[0] != string(tf.AccessToken) || a.resourceAuths[1] != "twk_env" {
		t.Fatalf("auths = %v", a.resourceAuths)
	}
}

func TestTokenFileForAnotherURLIsNeverSent(t *testing.T) {
	a := newAuthServer(t)
	other := newAuthServer(t)
	dir := stdioEnv(t, a)
	seedTokenFile(t, a, dir, time.Now().Add(time.Hour))
	t.Setenv("TASKWONDO_URL", other.URL)
	s := newMCPServer(modeStdio, &toolSession{}, newStdioCredentials())
	r := callTool(t, s, context.Background(), "list_projects", nil)
	if !r.IsError || !strings.Contains(allText(r), "Not signed in") {
		t.Fatalf("result = %q", allText(r))
	}
	other.mu.Lock()
	defer other.mu.Unlock()
	if len(other.resourceAuths) != 0 {
		t.Fatalf("other server got %v", other.resourceAuths)
	}
}

func TestURLRecoveredFromTokenFile(t *testing.T) {
	a := newAuthServer(t)
	dir := stdioEnv(t, a)
	t.Setenv("TASKWONDO_URL", "")
	seedTokenFile(t, a, dir, time.Now().Add(time.Hour))
	s := newMCPServer(modeStdio, &toolSession{}, newStdioCredentials())
	if r := callTool(t, s, context.Background(), "list_projects", nil); r.IsError {
		t.Fatalf("without credentials.json: %s", allText(r))
	}
}

// --- refresh ---

// seedTokenFile issues a pair on a and stores it as if a sign-in had happened.
func seedTokenFile(t *testing.T, a *authServer, dir string, expires time.Time) *tokenFile {
	t.Helper()
	at, rt := "twko_"+randHex(32), "twkor_"+randHex(32)
	a.mu.Lock()
	a.access[at] = true
	a.refresh[rt] = true
	a.mu.Unlock()
	tf := &tokenFile{
		URL: a.URL, Issuer: a.URL, ClientID: firstPartyClientID, Resource: a.URL + "/api", Scope: "taskwondo",
		AccessToken: secret(at), AccessExpiresAt: expires.UTC().Truncate(time.Second), RefreshToken: secret(rt),
		TokenEndpoint: a.URL + "/api/v1/oauth/token", RevocationEndpoint: a.URL + "/api/v1/oauth/revoke",
		extra: map[string]json.RawMessage{"future_field": json.RawMessage(`"keep me"`)},
	}
	if err := newTokenStore(dir).save(tf); err != nil {
		t.Fatal(err)
	}
	return tf
}

func TestConcurrentRefreshProducesOneRefresh(t *testing.T) {
	a := newAuthServer(t)
	a.refreshDelay = 150 * time.Millisecond
	dir := stdioEnv(t, a)
	seedTokenFile(t, a, dir, time.Now().Add(-time.Minute))

	// Two "processes": separate sources, separate file handles and locks.
	sources := make([]*oauthTokenSource, 4)
	for i := range sources {
		tf := readTokenFile(t, dir)
		sources[i] = newOAuthTokenSource(newTokenStore(dir), a.URL, tf, http.DefaultClient)
	}
	tokens := make([]string, len(sources))
	errs := make([]error, len(sources))
	var wg sync.WaitGroup
	for i, s := range sources {
		wg.Add(1)
		go func(i int, s *oauthTokenSource) {
			defer wg.Done()
			tokens[i], errs[i] = s.Token(context.Background())
		}(i, s)
	}
	wg.Wait()
	for i := range sources {
		if errs[i] != nil {
			t.Fatalf("source %d: %v", i, errs[i])
		}
		if tokens[i] != tokens[0] {
			t.Fatalf("sources disagree on the access token")
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.refreshCalls != 1 || a.replays != 0 {
		t.Fatalf("refresh calls = %d, replays = %d; want exactly one refresh", a.refreshCalls, a.replays)
	}
	if got := readTokenFile(t, dir); string(got.AccessToken) != tokens[0] || string(got.extra["future_field"]) != `"keep me"` {
		t.Fatalf("token file after refresh = %+v %s", got, got.extra["future_field"])
	}
}

func TestInvalidGrantSignsOut(t *testing.T) {
	a := newAuthServer(t)
	dir := stdioEnv(t, a)
	tf := seedTokenFile(t, a, dir, time.Now().Add(-time.Minute))
	a.mu.Lock()
	delete(a.refresh, string(tf.RefreshToken)) // revoked from Connected apps
	a.mu.Unlock()
	s := newMCPServer(modeStdio, &toolSession{}, newStdioCredentials())

	r := callTool(t, s, context.Background(), "list_projects", nil)
	if !r.IsError || !strings.Contains(allText(r), "Your Taskwondo session ended; run the login tool to sign in again.") {
		t.Fatalf("result = %q", allText(r))
	}
	after := readTokenFile(t, dir)
	if !after.SignedOut || after.RefreshToken != "" || string(after.extra["future_field"]) != `"keep me"` {
		t.Fatalf("token file = %+v", after)
	}
}

func TestServerErrorOnRefreshKeepsSession(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusTooManyRequests} {
		a := newAuthServer(t)
		a.refreshFail = status
		dir := stdioEnv(t, a)
		tf := seedTokenFile(t, a, dir, time.Now().Add(-time.Minute))
		s := newMCPServer(modeStdio, &toolSession{}, newStdioCredentials())
		r := callTool(t, s, context.Background(), "list_projects", nil)
		if !r.IsError || !strings.Contains(allText(r), "try again") {
			t.Fatalf("result = %q", allText(r))
		}
		after := readTokenFile(t, dir)
		if after.SignedOut || after.RefreshToken != tf.RefreshToken {
			t.Fatalf("HTTP %d signed the user out", status)
		}
	}
}

func TestUnauthorizedMidSessionRefreshesAndRetriesOnce(t *testing.T) {
	a := newAuthServer(t)
	dir := stdioEnv(t, a)
	tf := seedTokenFile(t, a, dir, time.Now().Add(time.Hour))
	a.mu.Lock()
	a.rejectAccess[string(tf.AccessToken)] = true
	a.mu.Unlock()
	s := newMCPServer(modeStdio, &toolSession{}, newStdioCredentials())
	r := callTool(t, s, context.Background(), "list_projects", nil)
	if r.IsError {
		t.Fatalf("result = %q", allText(r))
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.refreshCalls != 1 || len(a.resourceAuths) != 2 || a.resourceAuths[0] == a.resourceAuths[1] {
		t.Fatalf("refreshes %d auths %v", a.refreshCalls, a.resourceAuths)
	}
}

func TestLockTimeoutIsRetryable(t *testing.T) {
	dir := t.TempDir()
	store := newTokenStore(dir)
	unlock, err := store.lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	_, err = lockFile(context.Background(), store.lockPath(), 100*time.Millisecond)
	if err != errLockTimeout {
		t.Fatalf("second lock = %v, want timeout", err)
	}
}

// --- storage ---

func TestTokensAreRedactedInFormattedOutput(t *testing.T) {
	tf := &tokenFile{URL: "https://taskwondo.example.com", AccessToken: secret("twko_" + strings.Repeat("a", 64)), RefreshToken: secret("twkor_" + strings.Repeat("b", 64))}
	for _, s := range []string{
		fmt.Sprintf("%v", tf), fmt.Sprintf("%+v", *tf), fmt.Sprintf("%#v", tf), fmt.Sprintf("%s", tf.AccessToken),
		fmt.Sprintf("%v", tf.RefreshToken), fmt.Sprintf("%q", tf.AccessToken), fmt.Sprintf("%#v", tf.RefreshToken),
		fmt.Sprint(staticToken{value: secret("twk_" + strings.Repeat("c", 40))}),
	} {
		if strings.Contains(s, "aaaa") || strings.Contains(s, "bbbb") || strings.Contains(s, "cccc") {
			t.Fatalf("token leaked: %s", s)
		}
	}
	if redactSecret("twko_abc") != "twko_…" || redactSecret("twkor_abc") != "twkor_…" || redactSecret("twk_abc") != "twk_…" || redactSecret("other") != "…" {
		t.Fatal("redaction prefixes")
	}
}

func TestTokenFileSymlinkRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows; the reparse-point check is exercised by the build")
	}
	dir := t.TempDir()
	store := newTokenStore(dir)
	if err := store.ensureDir(); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "elsewhere.json")
	if err := os.WriteFile(target, []byte(`{"url":"x","refresh_token":"twkor_x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, store.path()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.load(); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("load = %v, want a refusal", err)
	}
	// A write replaces the link rather than writing through it.
	if err := store.save(&tokenFile{URL: "https://a.example.com", ClientID: firstPartyClientID, SignedOut: true}); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(target); !strings.Contains(string(data), "twkor_x") {
		t.Fatal("write followed the symlink")
	}
}

func TestCredentialsSymlinkRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows; the reparse-point check is exercised by the build")
	}
	a := newAuthServer(t)
	a.legacyKeys["twk_planted"] = true
	dir := stdioEnv(t, a)
	target := filepath.Join(t.TempDir(), "planted.json")
	data, _ := json.Marshal(map[string]any{"url": a.URL, "api_key": "twk_planted"})
	if err := os.WriteFile(target, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, credentialsPath(dir)); err != nil {
		t.Fatal(err)
	}
	if _, err := loadCredentialsRaw(dir); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("load = %v, want a refusal", err)
	}
	r := callTool(t, newMCPServer(modeStdio, &toolSession{}, newStdioCredentials()), context.Background(), "list_projects", nil)
	if !r.IsError {
		t.Fatal("a symlinked credentials.json was used")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.resourceAuths) != 0 {
		t.Fatalf("the planted key was sent: %v", a.resourceAuths)
	}
}

func TestOAuthDirSymlinkRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	dir := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, "oauth")); err != nil {
		t.Fatal(err)
	}
	if err := newTokenStore(dir).save(&tokenFile{}); err == nil {
		t.Fatal("wrote through a symlinked oauth directory")
	}
}

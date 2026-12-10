package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/rs/zerolog"
)

const (
	testClientSecret = "test-remote-client-secret-0123456789abcdef"
	testResourceURL  = "https://taskwondo.example.com/mcp"
)

// subjectToken makes a well-shaped connector token.
func subjectToken(name string) string {
	sum := sha256.Sum256([]byte("subject:" + name))
	return "twko_" + hex.EncodeToString(sum[:])
}

// exchangeAPI is an httptest server standing in for the Taskwondo API: a token
// endpoint doing RFC 8693 exchange, and resource routes that accept only the
// tokens it issued.
type exchangeAPI struct {
	*httptest.Server
	t *testing.T

	mu          sync.Mutex
	exchanges   int
	issued      map[string]string // exchanged token -> subject
	rejected    map[string]bool   // exchanged tokens the resource routes answer 401 to
	refuse      map[string]bool   // subjects answered "subject_token invalid"
	exchangeFn  func(w http.ResponseWriter, r *http.Request) bool
	expiresIn   int
	routes      map[string]http.HandlerFunc
	calls       []apiCall
	tokenBodies []url.Values
}

type apiCall struct {
	Method, Path, Auth, Body string
}

func newExchangeAPI(t *testing.T) *exchangeAPI {
	t.Helper()
	a := &exchangeAPI{
		t:         t,
		issued:    map[string]string{},
		rejected:  map[string]bool{},
		refuse:    map[string]bool{},
		expiresIn: 300,
		routes:    map[string]http.HandlerFunc{},
	}
	a.Server = httptest.NewServer(http.HandlerFunc(a.serve))
	t.Cleanup(a.Close)
	return a
}

func (a *exchangeAPI) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/v1/oauth/token" {
		a.serveToken(w, r)
		return
	}
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	a.mu.Lock()
	a.calls = append(a.calls, apiCall{Method: r.Method, Path: r.URL.Path, Auth: r.Header.Get("Authorization"), Body: string(body)})
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	_, known := a.issued[token]
	rejected := a.rejected[token]
	h, ok := a.routes[r.Method+" "+r.URL.Path]
	if !ok {
		h, ok = a.routes[r.URL.Path]
	}
	a.mu.Unlock()
	if !known || rejected {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"code":"UNAUTHORIZED","message":"invalid token"}}`)
		return
	}
	if !ok {
		http.Error(w, `{"error":{"code":"NOT_FOUND","message":"not found"}}`, http.StatusNotFound)
		return
	}
	h(w, r)
}

func (a *exchangeAPI) serveToken(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	a.exchanges++
	fn := a.exchangeFn
	a.mu.Unlock()
	if fn != nil && fn(w, r) {
		return
	}
	user, pass, ok := r.BasicAuth()
	if err := r.ParseForm(); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	a.mu.Lock()
	a.tokenBodies = append(a.tokenBodies, r.PostForm)
	a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if !ok || user != remoteClientID || pass != testClientSecret {
		w.Header().Set("WWW-Authenticate", `Basic realm="taskwondo"`)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"invalid_client","error_description":"client authentication failed"}`)
		return
	}
	if r.PostForm.Get("grant_type") != tokenExchangeGrant || r.PostForm.Get("subject_token_type") != accessTokenTypeURN {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"invalid_request","error_description":"bad request"}`)
		return
	}
	subject := r.PostForm.Get("subject_token")
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.refuse[subject] {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"invalid_request","error_description":"subject_token invalid"}`)
		return
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("exchanged:%s:%d", subject, a.exchanges)))
	token := "twko_" + hex.EncodeToString(sum[:])
	a.issued[token] = subject
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": token, "issued_token_type": accessTokenTypeURN,
		"token_type": "Bearer", "expires_in": a.expiresIn, "scope": "taskwondo",
	})
}

func (a *exchangeAPI) handle(pattern string, h http.HandlerFunc) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.routes[pattern] = h
}

func (a *exchangeAPI) exchangeCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.exchanges
}

func (a *exchangeAPI) resourceCalls() []apiCall {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]apiCall(nil), a.calls...)
}

func (a *exchangeAPI) subjectOf(auth string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.issued[strings.TrimPrefix(auth, "Bearer ")]
}

func testServeConfig(apiURL string) *serveConfig {
	return &serveConfig{
		apiURL:             apiURL,
		resourceURL:        testResourceURL,
		issuer:             "https://taskwondo.example.com",
		clientSecret:       testClientSecret,
		addr:               ":0",
		rateLimit:          100000,
		rateBurst:          100000,
		trustedProxies:     nil,
		trustedProxyHops:   1,
		maxAttachmentBytes: defaultMaxAttachmentBytes,
		maxConcurrentLarge: defaultMaxLarge,
	}
}

// remoteHarness runs serve mode's HTTP handler against an exchangeAPI.
type remoteHarness struct {
	api  *exchangeAPI
	rs   *remoteServer
	srv  *httptest.Server
	logs *syncBuffer
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newRemoteHarness(t *testing.T, mutate func(*serveConfig)) *remoteHarness {
	t.Helper()
	api := newExchangeAPI(t)
	cfg := testServeConfig(api.URL)
	if mutate != nil {
		mutate(cfg)
	}
	logs := &syncBuffer{}
	rs := newRemoteServer(cfg, zerolog.New(logs))
	srv := httptest.NewServer(rs.handler())
	t.Cleanup(srv.Close)
	return &remoteHarness{api: api, rs: rs, srv: srv, logs: logs}
}

func rpcBody(method string, params any) []byte {
	msg := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method}
	if params != nil {
		msg["params"] = params
	}
	b, _ := json.Marshal(msg)
	return b
}

func initializeBody() []byte {
	return rpcBody("initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "test", "version": "1"},
	})
}

func toolCallBody(name string, args map[string]any) []byte {
	return rpcBody("tools/call", map[string]any{"name": name, "arguments": args})
}

func (h *remoteHarness) post(t *testing.T, auth string, body []byte, headers ...string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.srv.URL+"/mcp", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp, out
}

// callRemoteTool runs tools/call over HTTP and decodes a 200 reply.
func (h *remoteHarness) callTool(t *testing.T, bearer, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	resp, body := h.post(t, "Bearer "+bearer, toolCallBody(name, args))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tools/call %s: HTTP %d %s", name, resp.StatusCode, body)
	}
	return decodeToolResult(t, body)
}

func decodeToolResult(t *testing.T, body []byte) *mcp.CallToolResult {
	t.Helper()
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	if envelope.Error != nil {
		t.Fatalf("JSON-RPC error: %s", envelope.Error.Message)
	}
	result, err := mcp.ParseCallToolResult(&envelope.Result)
	if err != nil {
		t.Fatalf("parse result %s: %v", envelope.Result, err)
	}
	return result
}

const wantChallenge = `Bearer resource_metadata="https://taskwondo.example.com/.well-known/oauth-protected-resource/mcp", scope="taskwondo"`

func assertChallenge(t *testing.T, resp *http.Response, invalidToken bool) {
	t.Helper()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	want := wantChallenge
	if invalidToken {
		want += `, error="invalid_token"`
	}
	if got := resp.Header.Get("WWW-Authenticate"); got != want {
		t.Fatalf("WWW-Authenticate = %q, want %q", got, want)
	}
	assertCORS(t, resp)
}

func assertCORS(t *testing.T, resp *http.Response) {
	t.Helper()
	if resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("missing Access-Control-Allow-Origin on %d", resp.StatusCode)
	}
	if !strings.Contains(resp.Header.Get("Access-Control-Expose-Headers"), "WWW-Authenticate") ||
		!strings.Contains(resp.Header.Get("Access-Control-Expose-Headers"), "Retry-After") {
		t.Errorf("Access-Control-Expose-Headers = %q", resp.Header.Get("Access-Control-Expose-Headers"))
	}
}

func assertUnavailable(t *testing.T, resp *http.Response, body []byte) {
	t.Helper()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (%s)", resp.StatusCode, body)
	}
	if resp.Header.Get("Retry-After") != "5" {
		t.Errorf("Retry-After = %q, want 5", resp.Header.Get("Retry-After"))
	}
	if resp.Header.Get("WWW-Authenticate") != "" {
		t.Errorf("503 carries a challenge: %q", resp.Header.Get("WWW-Authenticate"))
	}
	if !strings.Contains(string(body), `"SERVICE_UNAVAILABLE"`) {
		t.Errorf("body = %s", body)
	}
	assertCORS(t, resp)
}

// --- configuration ---

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func validServeEnv() map[string]string {
	return map[string]string{
		"TASKWONDO_API_URL":           "http://api:8080",
		"TASKWONDO_MCP_RESOURCE_URL":  "https://Taskwondo.Example.com:443/mcp/",
		"TASKWONDO_MCP_CLIENT_SECRET": testClientSecret,
	}
}

func TestServeConfigDefaults(t *testing.T) {
	cfg, warnings, err := loadServeConfig(envMap(validServeEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Errorf("warnings = %v", warnings)
	}
	if cfg.resourceURL != "https://taskwondo.example.com/mcp" {
		t.Errorf("resource = %q", cfg.resourceURL)
	}
	if cfg.issuer != "https://taskwondo.example.com" {
		t.Errorf("issuer = %q", cfg.issuer)
	}
	if cfg.addr != ":8090" || cfg.rateLimit != 300 || cfg.rateBurst != 60 || cfg.maxAttachmentBytes != 10485760 ||
		cfg.maxConcurrentLarge != 2 {
		t.Errorf("defaults = %+v", cfg)
	}
	wantProxies := []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128"), netip.MustParsePrefix("172.16.0.0/12")}
	if fmt.Sprint(cfg.trustedProxies) != fmt.Sprint(wantProxies) || cfg.trustedProxyHops != 1 {
		t.Errorf("trusted proxies = %v, hops = %d", cfg.trustedProxies, cfg.trustedProxyHops)
	}
	if cfg.metadataURL() != "https://taskwondo.example.com/.well-known/oauth-protected-resource/mcp" {
		t.Errorf("metadata URL = %q", cfg.metadataURL())
	}
	if got := cfg.requestBodyLimit(); got != 10485760*4/3+1<<20 {
		t.Errorf("body limit = %d", got)
	}
}

func TestServeConfigRefusesStartup(t *testing.T) {
	cases := map[string]map[string]string{
		"missing api url":       {"TASKWONDO_API_URL": ""},
		"relative api url":      {"TASKWONDO_API_URL": "api:8080"},
		"missing resource":      {"TASKWONDO_MCP_RESOURCE_URL": ""},
		"resource with query":   {"TASKWONDO_MCP_RESOURCE_URL": "https://h.example.com/mcp?x=1"},
		"resource path only":    {"TASKWONDO_MCP_RESOURCE_URL": "/mcp"},
		"resource no host":      {"TASKWONDO_MCP_RESOURCE_URL": "https:///mcp"},
		"resource not http":     {"TASKWONDO_MCP_RESOURCE_URL": "ftp://h.example.com/mcp"},
		"bad issuer":            {"TASKWONDO_MCP_ISSUER": "not a url"},
		"missing secret":        {"TASKWONDO_MCP_CLIENT_SECRET": ""},
		"short secret":          {"TASKWONDO_MCP_CLIENT_SECRET": "short-secret-value"},
		"secret bad characters": {"TASKWONDO_MCP_CLIENT_SECRET": "this secret has spaces in it and is long"},
		"bad rate limit":        {"TASKWONDO_MCP_RATE_LIMIT": "fast"},
		"zero burst":            {"TASKWONDO_MCP_RATE_BURST": "0"},
		"bad proxies":           {"TASKWONDO_MCP_TRUSTED_PROXIES": "10.0.0.0/8,nonsense"},
		"zero proxy hops":       {"TASKWONDO_MCP_TRUSTED_PROXY_HOPS": "0"},
		"bad proxy hops":        {"TASKWONDO_MCP_TRUSTED_PROXY_HOPS": "two"},
		"negative attachment":   {"TASKWONDO_MCP_MAX_ATTACHMENT_BYTES": "-1"},
		"zero concurrent large": {"TASKWONDO_MCP_MAX_CONCURRENT_ATTACHMENTS": "0"},
		"bad listen address":    {"TASKWONDO_MCP_ADDR": "8090"},
	}
	for name, override := range cases {
		t.Run(name, func(t *testing.T) {
			env := validServeEnv()
			for k, v := range override {
				env[k] = v
			}
			_, _, err := loadServeConfig(envMap(env))
			if err == nil {
				t.Fatal("startup not refused")
			}
			if s := env["TASKWONDO_MCP_CLIENT_SECRET"]; s != "" && strings.Contains(err.Error(), s) {
				t.Fatalf("error prints the secret: %v", err)
			}
		})
	}
}

func TestServeConfigWarnsAboutStdioVariables(t *testing.T) {
	env := validServeEnv()
	env["TASKWONDO_API_KEY"] = "twk_x"
	env["TASKWONDO_CONFIG_DIR"] = "/tmp/x"
	env["TASKWONDO_MCP_ISSUER"] = "https://other.example.com"
	env["TASKWONDO_MCP_TRUSTED_PROXIES"] = "10.0.0.0/8, 192.168.1.1"
	cfg, warnings, err := loadServeConfig(envMap(env))
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 2 || !strings.Contains(strings.Join(warnings, ";"), "TASKWONDO_API_KEY is set but ignored") {
		t.Fatalf("warnings = %v", warnings)
	}
	if strings.Contains(strings.Join(warnings, ";"), "twk_x") {
		t.Fatal("warning prints a value")
	}
	if cfg.issuer != "https://other.example.com" || len(cfg.trustedProxies) != 2 {
		t.Fatalf("cfg = %+v", cfg)
	}
}

func TestRunRefusesBadArguments(t *testing.T) {
	var stderr bytes.Buffer
	if code := run([]string{"bogus"}, &stderr); code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "taskwondo-mcp serve") {
		t.Fatalf("usage = %q", stderr.String())
	}
}

// --- endpoints ---

func TestMetadataDocument(t *testing.T) {
	h := newRemoteHarness(t, nil)
	for _, path := range []string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-protected-resource"} {
		resp, err := http.Get(h.srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/json" ||
			resp.Header.Get("Access-Control-Allow-Origin") != "*" || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: %d %v", path, resp.StatusCode, resp.Header)
		}
		var doc map[string]any
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatal(err)
		}
		want := `{"authorization_servers":["https://taskwondo.example.com"],"bearer_methods_supported":["header"],"resource":"https://taskwondo.example.com/mcp","resource_name":"Taskwondo","scopes_supported":["taskwondo"]}`
		got, _ := json.Marshal(doc)
		if string(got) != want {
			t.Fatalf("metadata = %s", got)
		}
	}
	req, _ := http.NewRequest(http.MethodOptions, h.srv.URL+"/.well-known/oauth-protected-resource/mcp", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("preflight = %d", resp.StatusCode)
	}
}

func TestHealthzAndUnknownPaths(t *testing.T) {
	h := newRemoteHarness(t, nil)
	resp, err := http.Get(h.srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "ok" {
		t.Fatalf("healthz = %d %q", resp.StatusCode, body)
	}
	resp, err = http.Get(h.srv.URL + "/api/v1/auth/me")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown path = %d", resp.StatusCode)
	}
	if h.api.exchangeCount() != 0 {
		t.Fatal("healthz called the API")
	}
}

func TestPreflightNeedsNoBearer(t *testing.T) {
	h := newRemoteHarness(t, nil)
	req, _ := http.NewRequest(http.MethodOptions, h.srv.URL+"/mcp", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get("Access-Control-Allow-Origin") != "*" ||
		!strings.Contains(resp.Header.Get("Access-Control-Allow-Headers"), "Authorization") {
		t.Fatalf("preflight = %d %v", resp.StatusCode, resp.Header)
	}
}

func TestChallengeWithoutBearer(t *testing.T) {
	h := newRemoteHarness(t, nil)
	resp, body := h.post(t, "", initializeBody())
	assertChallenge(t, resp, false)
	if !strings.Contains(string(body), `"UNAUTHORIZED"`) {
		t.Fatalf("body = %s", body)
	}
	resp, _ = h.post(t, "Basic dXNlcjpwYXNz", initializeBody())
	assertChallenge(t, resp, false)
	if h.api.exchangeCount() != 0 {
		t.Fatal("exchanged without a bearer")
	}
}

func TestShapeCheckRefusesWithoutExchange(t *testing.T) {
	h := newRemoteHarness(t, nil)
	sub := subjectToken("a")
	for name, bearer := range map[string]string{
		"api key":       "twk_" + strings.Repeat("a", 64),
		"jwt":           "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.c2lnbmF0dXJl",
		"refresh token": "twkor_" + strings.Repeat("a", 64),
		"truncated":     sub[:len(sub)-1],
		"uppercase hex": "twko_" + strings.Repeat("A", 64),
		"too long":      sub + "0",
	} {
		resp, _ := h.post(t, "Bearer "+bearer, initializeBody())
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s: status %d", name, resp.StatusCode)
		}
		assertChallenge(t, resp, true)
	}
	if n := h.api.exchangeCount(); n != 0 {
		t.Fatalf("%d exchanges for malformed bearers", n)
	}
}

func TestExchangeIsTheValidation(t *testing.T) {
	h := newRemoteHarness(t, nil)
	sub := subjectToken("alice")
	resp, body := h.post(t, "Bearer "+sub, initializeBody())
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initialize: %d %s", resp.StatusCode, body)
	}
	if resp.Header.Get("Mcp-Session-Id") != "" {
		t.Fatal("stateless server returned a session id")
	}
	if h.api.exchangeCount() != 1 {
		t.Fatalf("exchanges = %d", h.api.exchangeCount())
	}
	form := h.api.tokenBodies[0]
	if form.Get("subject_token") != sub || form.Get("grant_type") != tokenExchangeGrant ||
		form.Get("subject_token_type") != accessTokenTypeURN || form.Has("resource") || form.Has("client_secret") {
		t.Fatalf("exchange form = %v", form)
	}
	if len(h.api.resourceCalls()) != 0 {
		t.Fatal("initialize called an API route besides the exchange")
	}
}

func TestExchangeCacheAndNegativeCache(t *testing.T) {
	h := newRemoteHarness(t, nil)
	now := time.Unix(1_800_000_000, 0)
	var nowMu sync.Mutex
	h.rs.exchanger.now = func() time.Time { nowMu.Lock(); defer nowMu.Unlock(); return now }
	advance := func(d time.Duration) { nowMu.Lock(); now = now.Add(d); nowMu.Unlock() }

	good := subjectToken("cached")
	for i := 0; i < 3; i++ {
		if resp, body := h.post(t, "Bearer "+good, rpcBody("tools/list", nil)); resp.StatusCode != 200 {
			t.Fatalf("tools/list: %d %s", resp.StatusCode, body)
		}
	}
	if n := h.api.exchangeCount(); n != 1 {
		t.Fatalf("exchanges = %d, want 1 (cached)", n)
	}
	// 300 s tokens are usable until 30 s before expiry.
	advance(269 * time.Second)
	h.post(t, "Bearer "+good, rpcBody("tools/list", nil))
	if n := h.api.exchangeCount(); n != 1 {
		t.Fatalf("exchanges = %d before the margin", n)
	}
	advance(2 * time.Second)
	h.post(t, "Bearer "+good, rpcBody("tools/list", nil))
	if n := h.api.exchangeCount(); n != 2 {
		t.Fatalf("exchanges = %d after the margin, want 2", n)
	}

	dead := subjectToken("dead")
	h.api.mu.Lock()
	h.api.refuse[dead] = true
	h.api.mu.Unlock()
	for i := 0; i < 3; i++ {
		resp, _ := h.post(t, "Bearer "+dead, initializeBody())
		assertChallenge(t, resp, true)
	}
	if n := h.api.exchangeCount(); n != 3 {
		t.Fatalf("exchanges = %d, want 3 (refusal cached)", n)
	}
	advance(31 * time.Second)
	h.post(t, "Bearer "+dead, initializeBody())
	if n := h.api.exchangeCount(); n != 4 {
		t.Fatalf("exchanges = %d after the negative TTL, want 4", n)
	}
}

func TestShortLivedExchangeIsNotCached(t *testing.T) {
	h := newRemoteHarness(t, nil)
	h.api.expiresIn = 30
	sub := subjectToken("short")
	h.post(t, "Bearer "+sub, initializeBody())
	h.post(t, "Bearer "+sub, initializeBody())
	if n := h.api.exchangeCount(); n != 2 {
		t.Fatalf("exchanges = %d, want 2", n)
	}
}

func TestServerErrorsAreNotCached(t *testing.T) {
	h := newRemoteHarness(t, nil)
	h.api.exchangeFn = func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusInternalServerError)
		return true
	}
	sub := subjectToken("outage")
	for i := 0; i < 2; i++ {
		resp, body := h.post(t, "Bearer "+sub, initializeBody())
		assertUnavailable(t, resp, body)
	}
	if n := h.api.exchangeCount(); n != 2 {
		t.Fatalf("exchanges = %d, want 2 (5xx never cached)", n)
	}
	h.api.exchangeFn = nil
	if resp, body := h.post(t, "Bearer "+sub, initializeBody()); resp.StatusCode != 200 {
		t.Fatalf("after recovery: %d %s", resp.StatusCode, body)
	}
}

func TestExchangeFailureMapping(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   int
		log    string
	}{
		{"subject invalid", 400, `{"error":"invalid_request","error_description":"subject_token invalid"}`, 401, ""},
		{"other invalid_request", 400, `{"error":"invalid_request","error_description":"something else"}`, 503, "token exchange refused: HTTP 400 error=invalid_request"},
		{"invalid_client", 401, `{"error":"invalid_client","error_description":"client authentication failed"}`, 503, "token exchange refused: HTTP 401 error=invalid_client"},
		{"unauthorized_client", 400, `{"error":"unauthorized_client"}`, 503, "error=unauthorized_client"},
		{"unsupported_grant_type", 400, `{"error":"unsupported_grant_type"}`, 503, "error=unsupported_grant_type"},
		{"invalid_target", 400, `{"error":"invalid_target"}`, 503, "error=invalid_target"},
		{"invalid_scope", 400, `{"error":"invalid_scope"}`, 503, "error=invalid_scope"},
		{"rate limited", 429, `{"error":"temporarily_unavailable"}`, 503, "token exchange refused: HTTP 429 error=temporarily_unavailable"},
		{"server error", 500, `{"error":"server_error"}`, 503, "token exchange refused: HTTP 500 error=server_error"},
		{"unparseable", 502, `<html>bad gateway</html>`, 503, "token exchange refused: HTTP 502 error=unparseable"},
		{"200 not a token", 200, `{"access_token":"twk_abc","token_type":"Bearer","expires_in":300}`, 503, "token exchange refused: HTTP 200 error=invalid_response"},
		{"200 no expiry", 200, `{"access_token":"` + subjectToken("x") + `","token_type":"Bearer","expires_in":0}`, 503, "error=invalid_response"},
		{"200 wrong type", 200, `{"access_token":"` + subjectToken("x") + `","token_type":"mac","expires_in":300}`, 503, "error=invalid_response"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newRemoteHarness(t, nil)
			h.api.exchangeFn = func(w http.ResponseWriter, _ *http.Request) bool {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
				return true
			}
			sub := subjectToken(tc.name)
			resp, body := h.post(t, "Bearer "+sub, initializeBody())
			if tc.want == 401 {
				assertChallenge(t, resp, true)
			} else {
				assertUnavailable(t, resp, body)
			}
			logs := h.logs.String()
			if tc.log != "" && !strings.Contains(logs, tc.log) {
				t.Fatalf("log = %q, want %q", logs, tc.log)
			}
			if strings.Contains(logs, sub) || strings.Contains(logs, testClientSecret) {
				t.Fatalf("log leaks a credential: %s", logs)
			}
		})
	}
}

func TestExchangeWithNoAnswer(t *testing.T) {
	h := newRemoteHarness(t, nil)
	h.api.Close()
	resp, body := h.post(t, "Bearer "+subjectToken("gone"), initializeBody())
	assertUnavailable(t, resp, body)
	if !strings.Contains(h.logs.String(), "token exchange got no answer") {
		t.Fatalf("log = %q", h.logs.String())
	}
}

func TestExchangeUsesClientSecretBasic(t *testing.T) {
	h := newRemoteHarness(t, nil)
	var authHeader string
	h.api.exchangeFn = func(_ http.ResponseWriter, r *http.Request) bool {
		authHeader = r.Header.Get("Authorization")
		return false
	}
	h.post(t, "Bearer "+subjectToken("basic"), initializeBody())
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte(remoteClientID+":"+testClientSecret))
	if authHeader != want {
		t.Fatalf("Authorization = %q", authHeader)
	}
}

func TestMethodsOtherThanPost(t *testing.T) {
	h := newRemoteHarness(t, nil)
	sub := subjectToken("methods")
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		req, _ := http.NewRequest(method, h.srv.URL+"/mcp", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		assertChallenge(t, resp, false)

		req, _ = http.NewRequest(method, h.srv.URL+"/mcp", nil)
		req.Header.Set("Authorization", "Bearer "+sub)
		resp, err = http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s /mcp = %d, want 405", method, resp.StatusCode)
		}
	}
}

func TestRequestBodyLimit(t *testing.T) {
	h := newRemoteHarness(t, func(c *serveConfig) { c.maxAttachmentBytes = 3 })
	big := bytes.Repeat([]byte("x"), int(h.rs.cfg.requestBodyLimit())+1)
	resp, _ := h.post(t, "Bearer "+subjectToken("big"), big)
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", resp.StatusCode)
	}
}

// --- tool calls ---

func TestToolCallSendsExchangedTokenNeverTheSubject(t *testing.T) {
	h := newRemoteHarness(t, nil)
	h.api.handle("/api/v1/default/projects", func(w http.ResponseWriter, _ *http.Request) {
		writeData(t, w, []Project{{Key: "TF", Name: "Tracker"}})
	})
	sub := subjectToken("alice")
	result := h.callTool(t, sub, "list_projects", nil)
	if result.IsError || !strings.Contains(allText(result), "TF") {
		t.Fatalf("result = %s", allText(result))
	}
	calls := h.api.resourceCalls()
	if len(calls) != 1 {
		t.Fatalf("calls = %+v", calls)
	}
	for _, c := range calls {
		if strings.Contains(c.Auth, sub) || strings.Contains(c.Body, sub) {
			t.Fatalf("the subject token reached %s %s", c.Method, c.Path)
		}
		if h.api.subjectOf(c.Auth) != sub {
			t.Fatalf("%s carried a token not exchanged for this subject", c.Path)
		}
	}
}

func TestMidCallUnauthorizedReexchangesAndRetriesWithBody(t *testing.T) {
	h := newRemoteHarness(t, nil)
	sub := subjectToken("retry")
	// The first exchanged token is refused by the API mid-call.
	h.api.exchangeFn = func(_ http.ResponseWriter, _ *http.Request) bool {
		return false
	}
	resp, _ := h.post(t, "Bearer "+sub, initializeBody())
	if resp.StatusCode != 200 {
		t.Fatalf("initialize = %d", resp.StatusCode)
	}
	h.api.mu.Lock()
	for tok := range h.api.issued {
		h.api.rejected[tok] = true
	}
	h.api.mu.Unlock()
	h.api.handle("POST /api/v1/default/projects/TF/items", func(w http.ResponseWriter, _ *http.Request) {
		writeData(t, w, WorkItem{DisplayID: "TF-9", Title: "Retried"})
	})

	result := h.callTool(t, sub, "create_work_item", map[string]any{"project": "TF", "title": "Retried"})
	if result.IsError {
		t.Fatalf("result = %s", allText(result))
	}
	if n := h.api.exchangeCount(); n != 2 {
		t.Fatalf("exchanges = %d, want 2", n)
	}
	calls := h.api.resourceCalls()
	if len(calls) != 2 || calls[0].Auth == calls[1].Auth || calls[0].Body != calls[1].Body || !strings.Contains(calls[1].Body, "Retried") {
		t.Fatalf("calls = %+v", calls)
	}
}

func TestMidCallRefusedReexchangeIs401(t *testing.T) {
	h := newRemoteHarness(t, nil)
	sub := subjectToken("revoked")
	h.post(t, "Bearer "+sub, initializeBody())
	h.api.mu.Lock()
	for tok := range h.api.issued {
		h.api.rejected[tok] = true
	}
	h.api.refuse[sub] = true
	h.api.mu.Unlock()
	h.api.handle("/api/v1/default/projects", func(w http.ResponseWriter, _ *http.Request) { writeData(t, w, []Project{}) })

	resp, body := h.post(t, "Bearer "+sub, toolCallBody("list_projects", nil))
	assertChallenge(t, resp, true)
	if strings.Contains(string(body), "jsonrpc") {
		t.Fatalf("JSON-RPC reply not discarded: %s", body)
	}
}

func TestMidCallReexchangeOutageIs503(t *testing.T) {
	h := newRemoteHarness(t, nil)
	sub := subjectToken("outage-mid")
	h.post(t, "Bearer "+sub, initializeBody())
	h.api.mu.Lock()
	for tok := range h.api.issued {
		h.api.rejected[tok] = true
	}
	h.api.mu.Unlock()
	h.api.exchangeFn = func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusBadGateway)
		return true
	}
	resp, body := h.post(t, "Bearer "+sub, toolCallBody("list_projects", nil))
	assertUnavailable(t, resp, body)
}

func TestRetryRefusedAgainIs503(t *testing.T) {
	h := newRemoteHarness(t, nil)
	sub := subjectToken("refused-twice")
	h.post(t, "Bearer "+sub, initializeBody())
	h.api.mu.Lock()
	for tok := range h.api.issued {
		h.api.rejected[tok] = true
	}
	h.api.mu.Unlock()
	// Every token issued from now on is refused by the resource routes too.
	h.api.exchangeFn = func(w http.ResponseWriter, r *http.Request) bool {
		rec := httptest.NewRecorder()
		h.api.exchangeFn = nil
		h.api.serveToken(rec, r)
		var tok struct {
			AccessToken string `json:"access_token"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &tok)
		h.api.mu.Lock()
		h.api.rejected[tok.AccessToken] = true
		h.api.exchanges-- // serveToken counted it again
		h.api.mu.Unlock()
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
		return true
	}
	resp, body := h.post(t, "Bearer "+sub, toolCallBody("list_projects", nil))
	assertUnavailable(t, resp, body)
	if n := len(h.api.resourceCalls()); n != 2 {
		t.Fatalf("API calls = %d, want the call and one retry", n)
	}
}

// A tool error never names the API as the container reaches it.
func TestToolErrorsHideTheInternalAPIURL(t *testing.T) {
	h := newRemoteHarness(t, nil)
	dropConnection := func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}
	truncatedBody := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"data":`)
		w.(http.Flusher).Flush()
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}
	apiHost := strings.TrimPrefix(h.api.URL, "http://")
	for name, handler := range map[string]http.HandlerFunc{"dropped connection": dropConnection, "truncated body": truncatedBody} {
		t.Run(name, func(t *testing.T) {
			h.api.handle("/api/v1/acme/projects", handler)
			result := h.callTool(t, subjectToken("alice"), "list_projects", map[string]any{"namespace": "acme"})
			text := allText(result)
			if !result.IsError || !strings.Contains(text, "Taskwondo is not reachable right now; try again") {
				t.Fatalf("result = %q", text)
			}
			if strings.Contains(text, apiHost) || strings.Contains(text, "127.0.0.1") || strings.Contains(text, "http://") {
				t.Fatalf("tool error reveals the internal API: %q", text)
			}
		})
	}
	if !strings.Contains(h.logs.String(), apiHost) {
		t.Fatalf("the operator log lacks the detail: %s", h.logs.String())
	}
}

// In stdio mode the URL is the user's own, and the detail is kept.
func TestStdioTransportErrorsKeepTheDetail(t *testing.T) {
	c := newClientWithSource(context.Background(), "http://127.0.0.1:1", staticToken{value: "twk_x"}, "")
	_, err := c.GetMe()
	if err == nil || !strings.Contains(err.Error(), "request failed") || !strings.Contains(err.Error(), "127.0.0.1:1") {
		t.Fatalf("err = %v", err)
	}
}

func TestToolMiddlewareRefusesCallsWithoutCredential(t *testing.T) {
	api := newFakeAPI(t)
	t.Setenv("TASKWONDO_URL", api.URL)
	t.Setenv("TASKWONDO_API_KEY", "twk_must_not_be_used")
	s := newMCPServer(modeServe, nil, nil)
	result := callTool(t, s, context.Background(), "list_projects", nil)
	if !result.IsError || !strings.Contains(allText(result), "Not authenticated") {
		t.Fatalf("result = %s", allText(result))
	}
	if len(api.seen()) != 0 {
		t.Fatalf("served with another credential: %v", api.paths())
	}
}

func TestServeToolSurface(t *testing.T) {
	tools, _ := serverTools(modeServe)
	names := map[string]mcp.Tool{}
	for _, st := range tools {
		names[st.Tool.Name] = st.Tool
		if _, ok := st.Tool.InputSchema.Properties["file_path"]; ok {
			t.Errorf("serve-mode tool %s has a file_path property", st.Tool.Name)
		}
	}
	for _, absent := range []string{"login", "logout", "set_namespace"} {
		if _, ok := names[absent]; ok {
			t.Errorf("serve mode registers %s", absent)
		}
	}
	for _, present := range []string{"whoami", "list_namespaces", "upload_attachment", "download_attachment", "list_projects"} {
		if _, ok := names[present]; !ok {
			t.Errorf("serve mode lacks %s", present)
		}
	}
	up := names["upload_attachment"].InputSchema
	for _, p := range []string{"filename", "content_base64", "content_type", "comment", "namespace"} {
		if _, ok := up.Properties[p]; !ok {
			t.Errorf("upload_attachment lacks %s", p)
		}
	}
	stdioTools, _ := serverTools(modeStdio)
	if len(stdioTools)-len(tools) != 3 {
		t.Errorf("stdio has %d tools, serve %d; want exactly login, logout and set_namespace fewer", len(stdioTools), len(tools))
	}
}

func TestToolsListOverHTTPHasNoFilePath(t *testing.T) {
	h := newRemoteHarness(t, nil)
	resp, body := h.post(t, "Bearer "+subjectToken("lister"), rpcBody("tools/list", nil))
	if resp.StatusCode != 200 {
		t.Fatalf("tools/list = %d %s", resp.StatusCode, body)
	}
	if strings.Contains(string(body), "file_path") || strings.Contains(string(body), `"login"`) || strings.Contains(string(body), `"set_namespace"`) {
		t.Fatalf("tools/list exposes a stdio-only tool or argument")
	}
}

func TestWhoamiRemoteNamesTheConnector(t *testing.T) {
	h := newRemoteHarness(t, nil)
	h.api.handle("/api/v1/auth/me", func(w http.ResponseWriter, _ *http.Request) {
		writeData(t, w, map[string]any{
			"id": "u1", "email": "alice@example.com", "display_name": "Alice", "global_role": "user",
			"oauth_client": map[string]string{"client_id": "tc_1", "client_name": "Claude"},
		})
	})
	text := allText(h.callTool(t, subjectToken("alice"), "whoami", nil))
	if !strings.Contains(text, "Alice (alice@example.com)") || !strings.Contains(text, "OAuth connection (Claude)") ||
		!strings.Contains(text, "https://taskwondo.example.com") {
		t.Fatalf("whoami = %q", text)
	}
}

func TestAmbiguousNamespaceOverHTTP(t *testing.T) {
	h := newRemoteHarness(t, nil)
	n := 141
	h.api.handle("/api/v1/search", func(w http.ResponseWriter, _ *http.Request) {
		writeData(t, w, map[string]any{"fts": map[string]any{"results": []SearchResult{
			{ProjectKey: "TF", ItemNumber: &n, NamespaceSlug: "acme"},
			{ProjectKey: "TF", ItemNumber: &n, NamespaceSlug: "personal"},
		}}})
	})
	text := allText(h.callTool(t, subjectToken("amb"), "get_work_item", map[string]any{"display_id": "TF-141"}))
	want := "TF-141 exists in namespaces `acme` and `personal`; call the tool again with `namespace` set to one of them."
	if text != want {
		t.Fatalf("text = %q", text)
	}
}

// --- attachments ---

func TestRemoteUploadInlineAndCap(t *testing.T) {
	h := newRemoteHarness(t, func(c *serveConfig) { c.maxAttachmentBytes = 1 << 20 })
	var gotName, gotType string
	var gotContent []byte
	h.api.handle("POST /api/v1/acme/projects/TF/items/3/attachments", func(w http.ResponseWriter, r *http.Request) {
		_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		mr := multipart.NewReader(r.Body, params["boundary"])
		for {
			p, err := mr.NextPart()
			if err != nil {
				break
			}
			if p.FormName() == "file" {
				gotName, gotType = p.FileName(), p.Header.Get("Content-Type")
				gotContent, _ = io.ReadAll(p)
			}
		}
		writeData(t, w, Attachment{ID: "att-1", Filename: gotName, ContentType: gotType, SizeBytes: int64(len(gotContent))})
	})
	sub := subjectToken("uploader")
	content := []byte("%PDF-1.7 hello")
	result := h.callTool(t, sub, "upload_attachment", map[string]any{
		"display_id": "TF-3", "namespace": "acme", "filename": "report.pdf",
		"content_base64": base64.StdEncoding.EncodeToString(content), "content_type": "application/pdf",
	})
	if result.IsError {
		t.Fatalf("upload: %s", allText(result))
	}
	if gotName != "report.pdf" || gotType != "application/pdf" || !bytes.Equal(gotContent, content) {
		t.Fatalf("API got %q %q %q", gotName, gotType, gotContent)
	}

	big := make([]byte, 1<<20+1)
	result = h.callTool(t, sub, "upload_attachment", map[string]any{
		"display_id": "TF-3", "namespace": "acme", "filename": "big.bin",
		"content_base64": base64.StdEncoding.EncodeToString(big),
	})
	if !result.IsError || allText(result) != "File is larger than 1 MiB; upload it in the web app." {
		t.Fatalf("over cap: %s", allText(result))
	}
	result = h.callTool(t, sub, "upload_attachment", map[string]any{
		"display_id": "TF-3", "namespace": "acme", "filename": "x", "content_base64": "%%%not base64",
	})
	if !result.IsError {
		t.Fatal("invalid base64 accepted")
	}
}

func TestRemoteDownloadInline(t *testing.T) {
	h := newRemoteHarness(t, func(c *serveConfig) { c.maxAttachmentBytes = 64 })
	attachments := []Attachment{
		{ID: "txt", Filename: "notes.md", ContentType: "text/markdown; charset=utf-8", SizeBytes: 11},
		{ID: "json", Filename: "data.json", ContentType: "application/json", SizeBytes: 7},
		{ID: "png", Filename: "img.png", ContentType: "image/png", SizeBytes: 4},
		{ID: "huge", Filename: "huge.zip", ContentType: "application/zip", SizeBytes: 65},
		{ID: "liar", Filename: "liar.bin", ContentType: "application/octet-stream", SizeBytes: 1},
	}
	h.api.handle("/api/v1/default/projects/TF/items/5/attachments", func(w http.ResponseWriter, _ *http.Request) {
		writeData(t, w, attachments)
	})
	files := map[string][]byte{
		"txt": []byte("hello world"), "json": []byte(`{"a":1}`), "png": {0x89, 'P', 'N', 'G'},
		"huge": bytes.Repeat([]byte("z"), 65), "liar": bytes.Repeat([]byte("y"), 100),
	}
	for id, content := range files {
		content := content
		h.api.handle("/api/v1/default/projects/TF/items/5/attachments/"+id, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(content)
		})
	}
	sub := subjectToken("downloader")
	call := func(id string) *mcp.CallToolResult {
		return h.callTool(t, sub, "download_attachment", map[string]any{"display_id": "TF-5", "namespace": "default", "attachment_id": id})
	}

	r := call("txt")
	if len(r.Content) != 2 || r.Content[1].(mcp.TextContent).Text != "hello world" {
		t.Fatalf("text download = %+v", r.Content)
	}
	r = call("json")
	if r.Content[1].(mcp.TextContent).Text != `{"a":1}` {
		t.Fatalf("json download = %+v", r.Content)
	}
	r = call("png")
	res, ok := r.Content[1].(mcp.EmbeddedResource)
	if !ok {
		t.Fatalf("binary download content = %T", r.Content[1])
	}
	blob, ok := res.Resource.(mcp.BlobResourceContents)
	if !ok || blob.MIMEType != "image/png" || blob.Blob != base64.StdEncoding.EncodeToString(files["png"]) {
		t.Fatalf("blob = %+v", res.Resource)
	}
	for _, id := range []string{"huge", "liar"} {
		text := allText(call(id))
		if !strings.Contains(text, "larger than the 0 MiB") && !strings.Contains(text, "larger than") {
			t.Fatalf("%s: %q", id, text)
		}
		if !strings.Contains(text, "https://taskwondo.example.com/d/projects/TF/items/5") {
			t.Fatalf("%s: no web link in %q", id, text)
		}
	}
}

// --- isolation between users ---

func TestConcurrentUsersNeverShareTokenOrNamespace(t *testing.T) {
	h := newRemoteHarness(t, nil)
	for _, ns := range []string{"acme", "beta"} {
		ns := ns
		h.api.handle("/api/v1/"+ns+"/projects", func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(time.Millisecond)
			writeData(t, w, []Project{{Key: strings.ToUpper(ns)}})
		})
	}
	users := map[string]string{subjectToken("alice"): "acme", subjectToken("bob"): "beta"}

	var wg sync.WaitGroup
	errs := make(chan string, 100)
	for i := 0; i < 20; i++ {
		for sub, ns := range users {
			wg.Add(1)
			go func(sub, ns string) {
				defer wg.Done()
				resp, body := h.post(t, "Bearer "+sub, toolCallBody("list_projects", map[string]any{"namespace": ns}))
				if resp.StatusCode != 200 {
					errs <- fmt.Sprintf("HTTP %d", resp.StatusCode)
					return
				}
				if !strings.Contains(string(body), strings.ToUpper(ns)) {
					errs <- "wrong projects for " + ns
				}
			}(sub, ns)
		}
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
	calls := h.api.resourceCalls()
	if len(calls) != 40 {
		t.Fatalf("calls = %d", len(calls))
	}
	for _, c := range calls {
		sub := h.api.subjectOf(c.Auth)
		want := "/api/v1/" + users[sub] + "/projects"
		if sub == "" || c.Path != want {
			t.Fatalf("call %s carried the token of another user (subject namespace %q)", c.Path, users[sub])
		}
	}
}

// --- rate limit and client IP ---

func TestPerIPRateLimit(t *testing.T) {
	h := newRemoteHarness(t, func(c *serveConfig) { c.rateLimit = 60; c.rateBurst = 2 })
	for i := 0; i < 2; i++ {
		resp, _ := h.post(t, "Bearer twk_malformed", initializeBody())
		if resp.StatusCode != 401 {
			t.Fatalf("request %d = %d", i, resp.StatusCode)
		}
	}
	resp, body := h.post(t, "Bearer "+subjectToken("x"), initializeBody())
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" ||
		!strings.Contains(string(body), "RATE_LIMIT_EXCEEDED") || resp.Header.Get("WWW-Authenticate") != "" {
		t.Fatalf("over limit: %d %v %s", resp.StatusCode, resp.Header, body)
	}
	assertCORS(t, resp)
	// Preflights are not counted.
	req, _ := http.NewRequest(http.MethodOptions, h.srv.URL+"/mcp", nil)
	r2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != http.StatusNoContent {
		t.Fatalf("preflight over limit = %d", r2.StatusCode)
	}
	// An untrusted peer's X-Forwarded-For is ignored.
	resp, _ = h.post(t, "Bearer twk_x", initializeBody(), "X-Forwarded-For", "203.0.113.9")
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("forged X-Forwarded-For bypassed the limit: %d", resp.StatusCode)
	}
}

// Many users behind one address are each charged to their own bucket, so a
// well-behaved mix is never throttled by the per-IP limit.
func TestOneIPManyUsersIsNotThrottled(t *testing.T) {
	h := newRemoteHarness(t, func(c *serveConfig) { c.rateLimit = 60; c.rateBurst = 2 })
	for round := 0; round < 2; round++ {
		for i := 0; i < 10; i++ {
			resp, body := h.post(t, "Bearer "+subjectToken(fmt.Sprintf("user-%d", i)), initializeBody())
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("round %d user %d = %d %s", round, i, resp.StatusCode, body)
			}
		}
	}
	// One user over its own budget is limited, without touching the others.
	resp, body := h.post(t, "Bearer "+subjectToken("user-0"), initializeBody())
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" ||
		!strings.Contains(string(body), "RATE_LIMIT_EXCEEDED") {
		t.Fatalf("user over its budget = %d %s", resp.StatusCode, body)
	}
	assertCORS(t, resp)
	if resp, _ := h.post(t, "Bearer "+subjectToken("user-new"), initializeBody()); resp.StatusCode != http.StatusOK {
		t.Fatalf("another user after one ran dry = %d", resp.StatusCode)
	}
}

// Requests that fail authentication are charged to the IP; once it is dry,
// even a valid bearer from it is refused before any exchange.
func TestBadBearerFloodSpendsTheIPBucket(t *testing.T) {
	h := newRemoteHarness(t, func(c *serveConfig) { c.rateLimit = 60; c.rateBurst = 3 })
	dead := subjectToken("dead")
	h.api.mu.Lock()
	h.api.refuse[dead] = true
	h.api.mu.Unlock()

	if resp, _ := h.post(t, "", initializeBody()); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no header = %d", resp.StatusCode)
	}
	if resp, _ := h.post(t, "Bearer twk_malformed", initializeBody()); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("malformed = %d", resp.StatusCode)
	}
	if resp, _ := h.post(t, "Bearer "+dead, initializeBody()); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("refused subject = %d", resp.StatusCode)
	}
	before := h.api.exchangeCount()
	for _, auth := range []string{"Bearer twk_malformed", "Bearer " + subjectToken("fresh-random"), "Bearer " + subjectToken("good")} {
		resp, _ := h.post(t, auth, initializeBody())
		if resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("%s after the flood = %d, want 429", auth, resp.StatusCode)
		}
	}
	if got := h.api.exchangeCount(); got != before {
		t.Fatalf("a dry IP still cost %d exchanges", got-before)
	}
}

// Authenticated requests do not spend the IP bucket.
func TestAuthenticatedRequestsDoNotSpendTheIPBucket(t *testing.T) {
	h := newRemoteHarness(t, func(c *serveConfig) { c.rateLimit = 60; c.rateBurst = 2 })
	for i := 0; i < 6; i++ {
		if resp, _ := h.post(t, "Bearer "+subjectToken(fmt.Sprintf("u%d", i)), initializeBody()); resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d = %d", i, resp.StatusCode)
		}
	}
	for i := 0; i < 2; i++ {
		if resp, _ := h.post(t, "Bearer twk_malformed", initializeBody()); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("bad bearer %d = %d, want the IP bucket still full", i, resp.StatusCode)
		}
	}
}

func TestPerIPRateLimitBehindTrustedProxy(t *testing.T) {
	h := newRemoteHarness(t, func(c *serveConfig) {
		c.rateLimit = 60
		c.rateBurst = 1
		c.trustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}
	})
	for _, ip := range []string{"203.0.113.1", "203.0.113.2"} {
		resp, _ := h.post(t, "Bearer twk_x", initializeBody(), "X-Forwarded-For", ip)
		if resp.StatusCode != 401 {
			t.Fatalf("%s first request = %d", ip, resp.StatusCode)
		}
	}
	resp, _ := h.post(t, "Bearer twk_x", initializeBody(), "X-Forwarded-For", "198.51.100.7, 203.0.113.1")
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("rightmost untrusted entry not used: %d", resp.StatusCode)
	}
}

func TestClientIP(t *testing.T) {
	trusted, _ := parseTrustedProxies(defaultTrustedProxies + ",10.0.0.0/8,192.168.0.0/16,fc00::/7")
	cases := []struct {
		name, peer, xff, xri string
		hops                 int
		want                 string
	}{
		{"untrusted peer ignores headers", "203.0.113.5:1234", "1.1.1.1", "2.2.2.2", 1, "203.0.113.5"},
		{"trusted peer, one hop", "172.18.0.3:5555", "198.51.100.1", "", 1, "198.51.100.1"},
		{"client-forged leftmost entry", "172.18.0.3:5555", "6.6.6.6, 198.51.100.1", "", 1, "198.51.100.1"},
		// A LAN client's own address is private, so it is "trusted" by range;
		// the hop count still takes what nginx saw, not what the client wrote.
		{"private client spoofing through nginx", "172.18.0.3:5555", "203.0.113.77, 192.168.1.50", "", 1, "192.168.1.50"},
		{"private client spoofing a private entry", "172.18.0.3:5555", "10.9.9.9, 192.168.1.50", "", 1, "192.168.1.50"},
		{"cdn in front of nginx", "172.18.0.3:5555", "6.6.6.6, 198.51.100.1, 104.16.0.9", "", 2, "198.51.100.1"},
		{"cdn, client sent nothing", "172.18.0.3:5555", "198.51.100.1, 104.16.0.9", "", 2, "198.51.100.1"},
		{"fewer entries than hops takes leftmost", "172.18.0.3:5555", "198.51.100.1", "", 3, "198.51.100.1"},
		{"garbage chosen entry falls back to peer", "172.18.0.3:5555", "198.51.100.1, garbage", "", 1, "172.18.0.3"},
		{"garbage elsewhere is ignored", "172.18.0.3:5555", "garbage, 198.51.100.1", "", 1, "198.51.100.1"},
		{"empty chosen entry falls back to peer", "172.18.0.3:5555", "198.51.100.1, ", "", 1, "172.18.0.3"},
		{"entry with port", "172.18.0.3:5555", "198.51.100.1:443", "", 1, "198.51.100.1"},
		{"ipv6 entry with port", "172.18.0.3:5555", "[2001:db8::1]:443", "", 1, "2001:db8::1"},
		{"ipv6 entry bare", "172.18.0.3:5555", "6.6.6.6, 2001:db8::7", "", 1, "2001:db8::7"},
		{"ipv6 trusted peer", "[::1]:5555", "2001:db8::9", "", 1, "2001:db8::9"},
		{"ipv6 untrusted peer", "[2001:db8::5]:5555", "198.51.100.1", "", 1, "2001:db8::5"},
		{"ipv4-mapped entry", "172.18.0.3:5555", "::ffff:198.51.100.3", "", 1, "198.51.100.3"},
		{"x-real-ip without xff", "172.18.0.3:5555", "", "198.51.100.4", 1, "198.51.100.4"},
		{"garbage x-real-ip", "172.18.0.3:5555", "", "nope", 1, "172.18.0.3"},
		{"x-real-ip ignored with xff", "172.18.0.3:5555", "198.51.100.1", "198.51.100.4", 1, "198.51.100.1"},
		{"trusted peer without headers", "172.18.0.3:5555", "", "", 1, "172.18.0.3"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
			r.RemoteAddr = tc.peer
			if tc.xff != "" {
				r.Header.Set("X-Forwarded-For", tc.xff)
			}
			if tc.xri != "" {
				r.Header.Set("X-Real-IP", tc.xri)
			}
			if got := clientIP(r, trusted, tc.hops).String(); got != tc.want {
				t.Fatalf("clientIP = %s, want %s", got, tc.want)
			}
		})
	}
	t.Run("several header lines are one list", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		r.RemoteAddr = "172.18.0.3:5555"
		r.Header.Add("X-Forwarded-For", "6.6.6.6")
		r.Header.Add("X-Forwarded-For", "198.51.100.1")
		if got := clientIP(r, trusted, 1).String(); got != "198.51.100.1" {
			t.Fatalf("clientIP = %s", got)
		}
	})
}

// A client on the LAN, whose own address is in a trusted range, cannot buy a
// fresh bucket per request by writing X-Forwarded-For through nginx.
func TestPrivateClientCannotSpoofThroughOneHop(t *testing.T) {
	h := newRemoteHarness(t, func(c *serveConfig) {
		c.rateLimit = 60
		c.rateBurst = 1
		c.trustedProxies, _ = parseTrustedProxies(defaultTrustedProxies + ",192.168.0.0/16")
	})
	// nginx appends the address it saw (192.168.1.50) to whatever the client sent.
	for i, forged := range []string{"203.0.113.1", "203.0.113.2"} {
		resp, _ := h.post(t, "Bearer twk_x", initializeBody(), "X-Forwarded-For", forged+", 192.168.1.50")
		want := http.StatusUnauthorized
		if i > 0 {
			want = http.StatusTooManyRequests
		}
		if resp.StatusCode != want {
			t.Fatalf("request %d = %d, want %d", i, resp.StatusCode, want)
		}
	}
}

func TestRateLimitKeyGroupsIPv6By64(t *testing.T) {
	a := rateLimitKey(netip.MustParseAddr("2001:db8:1:2::1"))
	b := rateLimitKey(netip.MustParseAddr("2001:db8:1:2:ffff::9"))
	c := rateLimitKey(netip.MustParseAddr("2001:db8:1:3::1"))
	if a != b || a == c {
		t.Fatalf("keys %q %q %q", a, b, c)
	}
	if rateLimitKey(netip.MustParseAddr("192.0.2.1")) != "192.0.2.1" || rateLimitKey(netip.Addr{}) != "unknown" {
		t.Fatal("ipv4 or invalid key")
	}
}

func TestRateLimiterRefillsAndSweeps(t *testing.T) {
	l := newRateLimiter(60, 1)
	now := time.Unix(0, 0)
	l.now = func() time.Time { return now }
	if ok, _ := l.allow("a"); !ok {
		t.Fatal("first request refused")
	}
	ok, wait := l.allow("a")
	if ok || wait <= 0 || retryAfterSeconds(wait) != "1" {
		t.Fatalf("second request: %v %v", ok, wait)
	}
	now = now.Add(2 * time.Minute)
	if ok, _ := l.allow("b"); !ok {
		t.Fatal("other key refused")
	}
	if _, exists := l.buckets["a"]; exists {
		t.Fatal("idle bucket not swept")
	}

	// refund gives a taken token back, never past the burst.
	c := newRateLimiter(60, 1)
	c.now = func() time.Time { return now }
	for i := 0; i < 3; i++ {
		if ok, _ := c.allow("k"); !ok {
			t.Fatalf("allow %d after a refund refused", i)
		}
		c.refund("k")
	}
	c.refund("k")
	if ok, _ := c.allow("k"); !ok {
		t.Fatal("first allow refused")
	}
	if ok, wait := c.allow("k"); ok || retryAfterSeconds(wait) != "1" {
		t.Fatalf("refund went past the burst: %v %v", ok, wait)
	}
}

// The limiter holds at most maxBuckets keys; a new key evicts the least
// recently seen one rather than sweeping, so a drained bucket in use stays.
func TestRateLimiterIsBounded(t *testing.T) {
	l := newRateLimiter(60, 1)
	l.maxBuckets = 3
	now := time.Unix(0, 0)
	l.now = func() time.Time { return now }
	l.lastSweep = now
	for _, k := range []string{"a", "b", "c"} {
		l.allow(k) // each bucket is now empty, so no sweep could drop it
	}
	l.allow("a") // a is now the most recently seen
	l.allow("d") // evicts b
	if len(l.buckets) != 3 || l.lru.Len() != 3 {
		t.Fatalf("buckets = %d, lru = %d", len(l.buckets), l.lru.Len())
	}
	if _, ok := l.buckets["b"]; ok {
		t.Fatal("the least recently seen bucket was not evicted")
	}
	for _, k := range []string{"a", "c", "d"} {
		if _, ok := l.buckets[k]; !ok {
			t.Fatalf("bucket %q evicted", k)
		}
	}
	// a kept its state: still empty.
	if ok, _ := l.allow("a"); ok {
		t.Fatal("a recently seen bucket lost its state")
	}
	for i := 0; i < 1000; i++ {
		l.allow(fmt.Sprintf("k%d", i))
	}
	if len(l.buckets) != 3 || l.lru.Len() != 3 {
		t.Fatalf("after a flood of keys: buckets = %d, lru = %d", len(l.buckets), l.lru.Len())
	}
}

// Concurrent bad bearers from one IP each reserve a token before their
// exchange, so they cannot spend more than the bucket holds.
func TestConcurrentBadBearersCannotOvershootTheIPBucket(t *testing.T) {
	const burst, n = 5, 20
	h := newRemoteHarness(t, func(c *serveConfig) { c.rateLimit = 1; c.rateBurst = burst })
	h.api.mu.Lock()
	h.api.exchangeFn = func(w http.ResponseWriter, _ *http.Request) bool {
		time.Sleep(200 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"invalid_request","error_description":"subject_token invalid"}`)
		return true
	}
	h.api.mu.Unlock()

	var wg sync.WaitGroup
	codes := make([]int, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			req, _ := http.NewRequest(http.MethodPost, h.srv.URL+"/mcp", bytes.NewReader(initializeBody()))
			req.Header.Set("Authorization", "Bearer "+subjectToken(fmt.Sprintf("bad-%d", i)))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			resp.Body.Close()
			codes[i] = resp.StatusCode
		}(i)
	}
	close(start)
	wg.Wait()
	counts := map[int]int{}
	for _, c := range codes {
		counts[c]++
	}
	if counts[http.StatusUnauthorized] != burst || counts[http.StatusTooManyRequests] != n-burst {
		t.Fatalf("status counts = %v, want %d x 401 and %d x 429", counts, burst, n-burst)
	}
	if got := h.api.exchangeCount(); got != burst {
		t.Fatalf("exchanges = %d, want %d", got, burst)
	}
}

func TestBufferedResponseDefaults(t *testing.T) {
	b := newBufferedResponse()
	b.Flush()
	rec := httptest.NewRecorder()
	b.copyTo(rec)
	if rec.Code != 200 {
		t.Fatalf("code = %d", rec.Code)
	}
}

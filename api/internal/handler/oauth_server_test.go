package handler

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/marcoshack/taskwondo/internal/middleware"
	"github.com/marcoshack/taskwondo/internal/model"
	"github.com/marcoshack/taskwondo/internal/service"
)

const (
	testOAuthIssuer   = "https://taskwondo.example.com"
	testRemoteSecret  = "test-remote-mcp-client-secret-0123456789abcdef"
	testRemoteSecret2 = "test-remote-mcp-client-secret-previous-9876543210"
	testLoopback      = "http://127.0.0.1:51234/callback"
	testConnectorCB   = "https://connector.example.com/api/mcp/auth_callback"
)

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

// oauthEnv wires the real OAuth service, auth service, handlers and Auth
// middleware over in-memory repositories, behind a router laid out like the
// API's, so every test sends the same HTTP request a client would.
type oauthEnv struct {
	t        *testing.T
	users    *mockUserRepo
	apiKeys  *mockAPIKeyRepo
	repo     *memOAuthRepo
	settings *mockSystemSettingRepo
	authSvc  *service.AuthService
	svc      *service.OAuthServerService
	cfg      service.OAuthServerConfig
	handler  http.Handler
	logs     *syncBuffer

	nowMu sync.Mutex
	now   time.Time

	projects *ProjectHandler

	user *model.User
	jwt  string

	jwtUsersMu sync.Mutex
	jwtUsers   map[string]uuid.UUID
}

type envOption func(*service.OAuthServerConfig)

func withRemoteMCP(secrets ...string) envOption {
	return func(c *service.OAuthServerConfig) {
		if len(secrets) == 0 {
			secrets = []string{testRemoteSecret}
		}
		c.ClientSecrets = secrets
		c.MCPResource = testOAuthIssuer + "/mcp"
	}
}

func withRegisterMaxPending(n int) envOption {
	return func(c *service.OAuthServerConfig) { c.RegisterMaxPending = n }
}

func withRegisterMaxPendingPerIP(n int) envOption {
	return func(c *service.OAuthServerConfig) { c.RegisterMaxPendingPerIP = n }
}

// testClientIPHeader sets the client address the test router's OAuth handler
// resolves (203.0.113.9 without it).
const testClientIPHeader = "X-Test-Client-IP"

func withServerOff() envOption {
	return func(c *service.OAuthServerConfig) { c.Enabled = false }
}

func withBudgets(rate, burst, fail, failBurst int) envOption {
	return func(c *service.OAuthServerConfig) {
		c.ExchangeRateLimit, c.ExchangeRateBurst, c.ExchangeFailureLimit, c.ExchangeFailureBurst = rate, burst, fail, failBurst
	}
}

func newOAuthEnv(t *testing.T, opts ...envOption) *oauthEnv {
	t.Helper()
	e := &oauthEnv{t: t, users: newMockUserRepo(), apiKeys: newMockAPIKeyRepo(), settings: newMockSystemSettingRepo(), logs: &syncBuffer{}}
	e.now = time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	e.repo = newMemOAuthRepo(e.users, e.clock)
	e.cfg = service.OAuthServerConfig{Enabled: true, Issuer: testOAuthIssuer}
	for _, o := range opts {
		o(&e.cfg)
	}
	e.authSvc = service.NewAuthService(e.users, e.apiKeys, newMockOAuthAccountRepo(), "test-secret-that-is-at-least-32!", time.Hour, nil)
	e.svc = service.NewOAuthServerService(e.repo, e.users, e.settings, e.cfg)
	e.svc.SetClock(e.clock)
	e.authSvc.SetOAuthRevoker(e.svc)
	e.projects = NewProjectHandler(service.NewProjectService(newMockProjectRepo(), newMockProjectMemberRepo(), e.users, newMockWorkflowRepo(),
		newMockTypeWorkflowRepo(), e.settings, newMockProjectInviteRepo(), noopInboxRepo{}, noopWatcherRepo{}, noopUserSettingRepo{}), testOAuthIssuer)
	e.user = e.addUser("ada@example.com")
	e.jwt = e.jwtFor(e.user)
	e.handler = e.buildRouter()
	return e
}

func (e *oauthEnv) clock() time.Time {
	e.nowMu.Lock()
	defer e.nowMu.Unlock()
	return e.now
}

func (e *oauthEnv) advance(d time.Duration) {
	e.nowMu.Lock()
	e.now = e.now.Add(d)
	e.nowMu.Unlock()
}

func (e *oauthEnv) addUser(email string) *model.User {
	u := &model.User{ID: uuid.New(), Email: email, DisplayName: "Ada", GlobalRole: model.RoleUser, IsActive: true, PasswordHash: ""}
	_ = e.users.Create(context.Background(), u)
	return u
}

func (e *oauthEnv) jwtFor(u *model.User) string {
	tok, err := e.authSvc.Refresh(context.Background(), &model.AuthInfo{UserID: u.ID})
	if err != nil {
		e.t.Fatalf("minting jwt: %v", err)
	}
	e.jwtUsersMu.Lock()
	if e.jwtUsers == nil {
		e.jwtUsers = map[string]uuid.UUID{}
	}
	e.jwtUsers[tok] = u.ID
	e.jwtUsersMu.Unlock()
	return tok
}

func (e *oauthEnv) apiKey(u *model.User, perm string) string {
	_, key, err := e.authSvc.CreateAPIKey(context.Background(), u.ID, "k", []string{perm}, nil)
	if err != nil {
		e.t.Fatalf("creating api key: %v", err)
	}
	return key
}

func okHandler(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }

func (e *oauthEnv) buildRouter() http.Handler {
	h := NewOAuthServerHandler(e.svc, func(r *http.Request) string {
		if ip := r.Header.Get(testClientIPHeader); ip != "" {
			return ip
		}
		return "203.0.113.9"
	})
	authH := NewAuthHandler(e.authSvc, nil, nil, nil, testOAuthIssuer)
	opts := middleware.AuthOptions{OAuth: e.svc}
	if e.cfg.Enabled {
		opts.ResourceMetadataURL = e.svc.ResourceMetadataURL()
	}
	authMW := middleware.AuthWith(e.authSvc, opts)
	logger := zerolog.New(e.logs).Level(zerolog.DebugLevel)

	r := chi.NewRouter()
	r.Use(middleware.Logging(logger))
	r.Use(middleware.CORS(testOAuthIssuer, middleware.OAuthPublicPaths...))
	r.With(authMW).Get("/metrics", okHandler)
	r.Get("/.well-known/oauth-authorization-server", h.Metadata)
	r.Get("/.well-known/oauth-protected-resource/api", h.ProtectedResourceMetadata)
	r.Route("/api/v1", func(r chi.Router) {
		r.Post("/oauth/token", h.Token)
		r.Post("/oauth/revoke", h.Revoke)
		r.Post("/oauth/register", h.Register)
		r.Group(func(r chi.Router) {
			r.Use(authMW)
			r.Get("/oauth/authorize/client", h.AuthorizeClient)
			r.Post("/oauth/authorize", h.Authorize)
			r.Get("/oauth/grants", h.ListGrants)
			r.Delete("/oauth/grants/{grantId}", h.RevokeGrant)
			r.Delete("/oauth/grants/{grantId}/sessions/{sessionId}", h.RevokeSession)
			r.Get("/auth/me", authH.Me)
			r.Post("/auth/refresh", authH.Refresh)
			r.Post("/auth/change-password", authH.ChangePassword)
			r.Get("/user/api-keys", authH.ListAPIKeys)
			r.Post("/user/api-keys", authH.CreateAPIKey)
			r.Patch("/user/api-keys/{keyId}", okHandler)
			r.Delete("/user/api-keys/{keyId}", okHandler)
			r.Get("/user/connected-accounts", okHandler)
			r.Delete("/user/connected-accounts/{accountId}", okHandler)
			r.Get("/admin/stats", okHandler)
			r.Post("/admin/users", okHandler)
			r.Get("/users", okHandler)
			r.Get("/{namespace}/projects/{projectKey}", e.projects.Get)
			r.Post("/{namespace}/projects/{projectKey}/items", okHandler)
		})
	})
	return r
}

type reqOpt func(*http.Request)

func bearer(tok string) reqOpt {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tok) }
}

func header(k, v string) reqOpt {
	return func(r *http.Request) { r.Header.Set(k, v) }
}

func (e *oauthEnv) do(method, target string, body io.Reader, opts ...reqOpt) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, body)
	for _, o := range opts {
		o(req)
	}
	w := httptest.NewRecorder()
	e.handler.ServeHTTP(w, req)
	return w
}

func (e *oauthEnv) postJSON(target string, v any, opts ...reqOpt) *httptest.ResponseRecorder {
	b, _ := json.Marshal(v)
	return e.do(http.MethodPost, target, bytes.NewReader(b), append(opts, header("Content-Type", "application/json"))...)
}

func (e *oauthEnv) postForm(target string, v url.Values, opts ...reqOpt) *httptest.ResponseRecorder {
	return e.do(http.MethodPost, target, strings.NewReader(v.Encode()),
		append(opts, header("Content-Type", "application/x-www-form-urlencoded"))...)
}

func decodeMap(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("decoding %q: %v", w.Body.String(), err)
	}
	return m
}

func errorKey(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	m := decodeMap(t, w)
	e, _ := m["error"].(map[string]any)
	k, _ := e["error_key"].(string)
	return k
}

func oauthError(t *testing.T, w *httptest.ResponseRecorder) (string, string) {
	t.Helper()
	m := decodeMap(t, w)
	code, _ := m["error"].(string)
	desc, _ := m["error_description"].(string)
	return code, desc
}

func newPKCE() (verifier, challenge string) {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	verifier = base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

type authzParams map[string]string

func (e *oauthEnv) authzParams(clientID, redirect, challenge string) authzParams {
	return authzParams{
		"client_id": clientID, "redirect_uri": redirect, "response_type": "code", "state": "xyz-state",
		"code_challenge": challenge, "code_challenge_method": "S256", "scope": "taskwondo",
	}
}

func (p authzParams) query() string {
	v := url.Values{}
	for k, val := range p {
		v.Set(k, val)
	}
	return v.Encode()
}

func (e *oauthEnv) consentInfo(p authzParams, opts ...reqOpt) *httptest.ResponseRecorder {
	if len(opts) == 0 {
		opts = []reqOpt{bearer(e.jwt)}
	}
	return e.do(http.MethodGet, "/api/v1/oauth/authorize/client?"+p.query(), nil, opts...)
}

func (e *oauthEnv) decide(p authzParams, decision string, opts ...reqOpt) *httptest.ResponseRecorder {
	if len(opts) == 0 {
		opts = []reqOpt{bearer(e.jwt)}
	}
	body := map[string]string{"decision": decision}
	// Like the consent page, send the id of the user the bearer belongs to
	// (a JWT minted by jwtFor); p may override it.
	probe := httptest.NewRequest(http.MethodGet, "/", nil)
	for _, o := range opts {
		o(probe)
	}
	e.jwtUsersMu.Lock()
	if id, ok := e.jwtUsers[strings.TrimPrefix(probe.Header.Get("Authorization"), "Bearer ")]; ok {
		body["user_id"] = id.String()
	}
	e.jwtUsersMu.Unlock()
	for k, v := range p {
		body[k] = v
	}
	return e.postJSON("/api/v1/oauth/authorize", body, opts...)
}

func redirectTo(t *testing.T, w *httptest.ResponseRecorder) *url.URL {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("authorize: %d %s", w.Code, w.Body.String())
	}
	data, _ := decodeMap(t, w)["data"].(map[string]any)
	to, _ := data["redirect_to"].(string)
	u, err := url.Parse(to)
	if err != nil || to == "" {
		t.Fatalf("redirect_to %q", to)
	}
	return u
}

// authorizeFor runs Allow for the env user and returns code and verifier.
func (e *oauthEnv) authorizeFor(clientID, redirect string, opts ...reqOpt) (string, string) {
	e.t.Helper()
	verifier, challenge := newPKCE()
	u := redirectTo(e.t, e.decide(e.authzParams(clientID, redirect, challenge), "allow", opts...))
	code := u.Query().Get("code")
	if code == "" {
		e.t.Fatalf("no code in %s", u)
	}
	return code, verifier
}

func (e *oauthEnv) redeem(clientID, code, verifier, redirect string, opts ...reqOpt) *httptest.ResponseRecorder {
	return e.postForm("/api/v1/oauth/token", url.Values{
		"grant_type": {"authorization_code"}, "client_id": {clientID}, "code": {code},
		"redirect_uri": {redirect}, "code_verifier": {verifier},
	}, append([]reqOpt{header("User-Agent", "taskwondo-mcp/1.2.3 (darwin)")}, opts...)...)
}

type tokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Expires int    `json:"expires_in"`
	Scope   string `json:"scope"`
	Type    string `json:"token_type"`
	Issued  string `json:"issued_token_type"`
}

func (e *oauthEnv) tokensFrom(w *httptest.ResponseRecorder) tokens {
	e.t.Helper()
	if w.Code != http.StatusOK {
		e.t.Fatalf("token endpoint: %d %s", w.Code, w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Pragma") != "no-cache" {
		e.t.Fatalf("token response cache headers: %v", w.Header())
	}
	var tk tokens
	_ = json.Unmarshal(w.Body.Bytes(), &tk)
	return tk
}

func (e *oauthEnv) signIn() tokens {
	e.t.Helper()
	code, verifier := e.authorizeFor(model.OAuthClientMCP, testLoopback)
	return e.tokensFrom(e.redeem(model.OAuthClientMCP, code, verifier, testLoopback))
}

func (e *oauthEnv) refresh(rt string, extra ...string) *httptest.ResponseRecorder {
	v := url.Values{"grant_type": {"refresh_token"}, "client_id": {model.OAuthClientMCP}, "refresh_token": {rt}}
	for i := 0; i+1 < len(extra); i += 2 {
		v.Set(extra[i], extra[i+1])
	}
	return e.postForm("/api/v1/oauth/token", v)
}

func (e *oauthEnv) me(tok string) *httptest.ResponseRecorder {
	return e.do(http.MethodGet, "/api/v1/auth/me", nil, bearer(tok))
}

// --- metadata ---

func TestOAuthMetadataDocuments(t *testing.T) {
	e := newOAuthEnv(t)
	w := e.do(http.MethodGet, "/.well-known/oauth-authorization-server", nil)
	if w.Code != 200 {
		t.Fatalf("AS metadata: %d", w.Code)
	}
	m := decodeMap(t, w)
	if m["issuer"] != testOAuthIssuer || m["authorization_endpoint"] != testOAuthIssuer+"/oauth/authorize" ||
		m["token_endpoint"] != testOAuthIssuer+"/api/v1/oauth/token" || m["revocation_endpoint"] != testOAuthIssuer+"/api/v1/oauth/revoke" ||
		m["authorization_response_iss_parameter_supported"] != true {
		t.Fatalf("AS metadata: %v", m)
	}
	if _, ok := m["registration_endpoint"]; ok {
		t.Fatal("registration_endpoint advertised with remote MCP off")
	}
	if got := m["token_endpoint_auth_methods_supported"].([]any); len(got) != 1 || got[0] != "none" {
		t.Fatalf("auth methods with remote off: %v", got)
	}
	if got := m["grant_types_supported"].([]any); len(got) != 2 {
		t.Fatalf("grant types with remote off: %v", got)
	}
	if w.Header().Get("Access-Control-Allow-Origin") != "*" || w.Header().Get("Access-Control-Allow-Credentials") != "" {
		t.Fatalf("metadata CORS: %v", w.Header())
	}

	w = e.do(http.MethodGet, "/.well-known/oauth-protected-resource/api", nil)
	m = decodeMap(t, w)
	if w.Code != 200 || m["resource"] != testOAuthIssuer+"/api" || m["resource_name"] != "Taskwondo API" ||
		m["authorization_servers"].([]any)[0] != testOAuthIssuer {
		t.Fatalf("PRM: %d %v", w.Code, m)
	}

	on := newOAuthEnv(t, withRemoteMCP())
	m = decodeMap(t, on.do(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	if m["registration_endpoint"] != testOAuthIssuer+"/api/v1/oauth/register" {
		t.Fatalf("registration_endpoint with remote on: %v", m["registration_endpoint"])
	}
	if got := m["token_endpoint_auth_methods_supported"].([]any); len(got) != 2 || got[1] != "client_secret_basic" {
		t.Fatalf("auth methods with remote on: %v", got)
	}
	if got := m["grant_types_supported"].([]any); len(got) != 3 || got[2] != model.OAuthGrantTokenExchange {
		t.Fatalf("grant types with remote on: %v", got)
	}

	off := newOAuthEnv(t, withServerOff())
	for _, p := range []string{"/.well-known/oauth-authorization-server", "/.well-known/oauth-protected-resource/api"} {
		if w := off.do(http.MethodGet, p, nil); w.Code != 404 {
			t.Fatalf("%s with server off: %d", p, w.Code)
		}
	}
}

func TestOAuthCORS(t *testing.T) {
	e := newOAuthEnv(t, withRemoteMCP())
	for _, p := range []string{"/api/v1/oauth/token", "/api/v1/oauth/revoke", "/api/v1/oauth/register", "/.well-known/oauth-authorization-server"} {
		w := e.do(http.MethodOptions, p, nil, header("Origin", "https://app.example.net"))
		if w.Code != 204 || w.Header().Get("Access-Control-Allow-Origin") != "*" ||
			!strings.Contains(w.Header().Get("Access-Control-Allow-Headers"), "MCP-Protocol-Version") ||
			w.Header().Get("Access-Control-Allow-Credentials") != "" {
			t.Fatalf("preflight %s: %d %v", p, w.Code, w.Header())
		}
	}
	w := e.do(http.MethodOptions, "/api/v1/oauth/grants", nil, header("Origin", "https://app.example.net"))
	if w.Header().Get("Access-Control-Allow-Origin") != testOAuthIssuer || w.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("grants CORS: %v", w.Header())
	}
}

// --- consent ---

func TestOAuthConsentInfoFirstParty(t *testing.T) {
	e := newOAuthEnv(t)
	_, challenge := newPKCE()
	w := e.consentInfo(e.authzParams(model.OAuthClientMCP, testLoopback, challenge))
	if w.Code != 200 {
		t.Fatalf("consent info: %d %s", w.Code, w.Body.String())
	}
	data := decodeMap(t, w)["data"].(map[string]any)
	if data["client_id"] != model.OAuthClientMCP || data["client_name"] != "Taskwondo MCP" || data["first_party"] != true ||
		data["resource"] != testOAuthIssuer+"/api" || data["redirect_host"] != "127.0.0.1:51234" || data["loopback"] != true ||
		data["scopes"].([]any)[0] != "taskwondo" {
		t.Fatalf("consent info: %v", data)
	}
	// [::1] matches too, any port; no side effects.
	if w := e.consentInfo(e.authzParams(model.OAuthClientMCP, "http://[::1]:9/callback", challenge)); w.Code != 200 ||
		decodeMap(t, w)["data"].(map[string]any)["redirect_host"] != "[::1]:9" {
		t.Fatalf("[::1]: %d %s", w.Code, w.Body.String())
	}
	if len(e.repo.grants) != 0 || len(e.repo.codes) != 0 {
		t.Fatal("consent info had side effects")
	}
}

func TestOAuthAuthorizeStep1NeverRedirects(t *testing.T) {
	e := newOAuthEnv(t)
	_, challenge := newPKCE()
	cases := []struct {
		name   string
		mutate func(authzParams) string // returns raw query override when non-empty
		key    string
	}{
		{"unknown client", func(p authzParams) string { p["client_id"] = "nope"; return "" }, "oauth_invalid_client"},
		{"missing client", func(p authzParams) string { delete(p, "client_id"); return "" }, "oauth_invalid_client"},
		{"localhost refused", func(p authzParams) string { p["redirect_uri"] = "http://localhost:51234/callback"; return "" }, "oauth_invalid_redirect_uri"},
		{"wrong path", func(p authzParams) string { p["redirect_uri"] = "http://127.0.0.1:51234/callback/x"; return "" }, "oauth_invalid_redirect_uri"},
		{"https loopback", func(p authzParams) string { p["redirect_uri"] = "https://127.0.0.1:51234/callback"; return "" }, "oauth_invalid_redirect_uri"},
		{"userinfo", func(p authzParams) string { p["redirect_uri"] = "http://u@127.0.0.1:9/callback"; return "" }, "oauth_invalid_redirect_uri"},
		{"fragment", func(p authzParams) string { p["redirect_uri"] = "http://127.0.0.1:9/callback#f"; return "" }, "oauth_invalid_redirect_uri"},
		{"userinfo and fragment", func(p authzParams) string { p["redirect_uri"] = "http://u@127.0.0.1:9/callback#f"; return "" }, "oauth_invalid_redirect_uri"},
		{"zero-width", func(p authzParams) string { p["redirect_uri"] = "http://127.0.0.1:9/call​back"; return "" }, "oauth_invalid_redirect_uri"},
		{"duplicated redirect_uri", func(p authzParams) string {
			return p.query() + "&redirect_uri=" + url.QueryEscape("http://127.0.0.1:1/callback")
		}, "oauth_invalid_redirect_uri"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := e.authzParams(model.OAuthClientMCP, testLoopback, challenge)
			raw := c.mutate(p)
			var w *httptest.ResponseRecorder
			if raw != "" {
				w = e.do(http.MethodGet, "/api/v1/oauth/authorize/client?"+raw, nil, bearer(e.jwt))
			} else {
				w = e.consentInfo(p)
			}
			if w.Code != 400 || errorKey(t, w) != c.key {
				t.Fatalf("GET: %d %s", w.Code, w.Body.String())
			}
			if raw == "" {
				w = e.decide(p, "allow")
				if w.Code != 400 || errorKey(t, w) != c.key {
					t.Fatalf("POST: %d %s", w.Code, w.Body.String())
				}
			}
		})
	}
}

func TestOAuthAuthorizeStep2RedirectsWithStateAndIss(t *testing.T) {
	e := newOAuthEnv(t)
	_, challenge := newPKCE()
	cases := []struct {
		name   string
		mutate func(authzParams)
		code   string
		state  bool
	}{
		{"response_type", func(p authzParams) { p["response_type"] = "token" }, "unsupported_response_type", true},
		{"no challenge", func(p authzParams) { delete(p, "code_challenge") }, "invalid_request", true},
		{"plain method", func(p authzParams) { p["code_challenge_method"] = "plain" }, "invalid_request", true},
		{"short challenge", func(p authzParams) { p["code_challenge"] = "abc" }, "invalid_request", true},
		{"challenge charset", func(p authzParams) { p["code_challenge"] = strings.Repeat("a", 42) + "+" }, "invalid_request", true},
		{"no state", func(p authzParams) { delete(p, "state") }, "invalid_request", false},
		{"state too long", func(p authzParams) { p["state"] = strings.Repeat("s", 1025) }, "invalid_request", false},
		{"bad scope", func(p authzParams) { p["scope"] = "taskwondo admin" }, "invalid_scope", true},
		{"mcp resource for first party", func(p authzParams) { p["resource"] = testOAuthIssuer + "/mcp" }, "invalid_target", true},
		{"foreign resource", func(p authzParams) { p["resource"] = "https://evil.example.com/api" }, "invalid_target", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := e.authzParams(model.OAuthClientMCP, testLoopback, challenge)
			c.mutate(p)
			w := e.consentInfo(p)
			data := decodeMap(t, w)["data"].(map[string]any)
			if w.Code != 200 || data["redirect_error"] != c.code {
				t.Fatalf("GET: %d %v", w.Code, data)
			}
			for _, u := range []*url.URL{mustURL(t, data["redirect_to"].(string)), redirectTo(t, e.decide(p, "allow"))} {
				q := u.Query()
				if q.Get("error") != c.code || q.Get("iss") != testOAuthIssuer || q.Get("code") != "" {
					t.Fatalf("redirect %s", u)
				}
				if c.state && q.Get("state") != "xyz-state" {
					t.Fatalf("state missing in %s", u)
				}
				if !strings.HasPrefix(u.String(), testLoopback+"?") {
					t.Fatalf("redirect target %s", u)
				}
			}
		})
	}
	// A valid resource naming the API explicitly is fine.
	p := e.authzParams(model.OAuthClientMCP, testLoopback, challenge)
	p["resource"] = testOAuthIssuer + "/api/"
	if data := decodeMap(t, e.consentInfo(p))["data"].(map[string]any); data["redirect_error"] != nil {
		t.Fatalf("explicit API resource: %v", data)
	}
}

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return u
}

func TestOAuthAuthorizeDenyAndAllow(t *testing.T) {
	e := newOAuthEnv(t)
	_, challenge := newPKCE()
	p := e.authzParams(model.OAuthClientMCP, testLoopback, challenge)
	u := redirectTo(t, e.decide(p, "deny"))
	if u.Query().Get("error") != "access_denied" || u.Query().Get("state") != "xyz-state" || u.Query().Get("iss") != testOAuthIssuer {
		t.Fatalf("deny redirect %s", u)
	}
	if len(e.repo.grants) != 0 {
		t.Fatal("deny created a grant")
	}
	u = redirectTo(t, e.decide(p, "allow"))
	if len(u.Query().Get("code")) != 64 || u.Query().Get("state") != "xyz-state" || u.Query().Get("iss") != testOAuthIssuer {
		t.Fatalf("allow redirect %s", u)
	}
	if w := e.decide(p, "maybe"); w.Code != 400 {
		t.Fatalf("bad decision: %d", w.Code)
	}
	// The code never reaches a log line.
	if strings.Contains(e.logs.String(), u.Query().Get("code")) {
		t.Fatal("authorization code logged")
	}
}

// The decision names the user the consent page showed: missing is a 400,
// another account (a sign-in elsewhere in another tab) is a 409 that issues
// nothing, for Allow and for Deny.
func TestOAuthAuthorizeDecisionBoundToShownUser(t *testing.T) {
	e := newOAuthEnv(t)
	_, challenge := newPKCE()
	p := e.authzParams(model.OAuthClientMCP, testLoopback, challenge)
	body := func(decision, userID string, omit bool) map[string]string {
		b := map[string]string{"decision": decision}
		for k, v := range p {
			b[k] = v
		}
		if !omit {
			b["user_id"] = userID
		}
		return b
	}
	for _, decision := range []string{"allow", "deny"} {
		for name, b := range map[string]map[string]string{
			"missing": body(decision, "", true), "empty": body(decision, "", false), "not an id": body(decision, "ada", false),
		} {
			w := e.postJSON("/api/v1/oauth/authorize", b, bearer(e.jwt))
			if w.Code != 400 || decodeMap(t, w)["error"].(map[string]any)["code"] != CodeValidationError || !strings.Contains(w.Body.String(), "user_id") {
				t.Fatalf("%s %s user_id: %d %s", decision, name, w.Code, w.Body.String())
			}
		}
		other := e.addUser(decision + "-other@example.com")
		w := e.postJSON("/api/v1/oauth/authorize", body(decision, other.ID.String(), false), bearer(e.jwt))
		if w.Code != 409 || errorKey(t, w) != "oauth_account_changed" || decodeMap(t, w)["error"].(map[string]any)["code"] != CodeConflict {
			t.Fatalf("%s for another user: %d %s", decision, w.Code, w.Body.String())
		}
		// The page showed Ada, but the browser now holds the other
		// account's session: still refused.
		w = e.postJSON("/api/v1/oauth/authorize", body(decision, e.user.ID.String(), false), bearer(e.jwtFor(other)))
		if w.Code != 409 || errorKey(t, w) != "oauth_account_changed" {
			t.Fatalf("%s with a switched session: %d %s", decision, w.Code, w.Body.String())
		}
	}
	if len(e.repo.grants) != 0 || len(e.repo.codes) != 0 {
		t.Fatal("a mismatched decision issued something")
	}
	// The matching id goes through.
	u := redirectTo(t, e.postJSON("/api/v1/oauth/authorize", body("allow", e.user.ID.String(), false), bearer(e.jwt)))
	if u.Query().Get("code") == "" {
		t.Fatalf("matching user_id: %s", u)
	}
}

// A step-2 error tells the page whether it may follow redirect_to by itself:
// first-party and loopback clients yes, a connector's off-site URI no.
func TestOAuthAuthorizeStep2ErrorDescribesTheRedirect(t *testing.T) {
	e := newOAuthEnv(t, withRemoteMCP())
	_, challenge := newPKCE()
	p := e.authzParams(model.OAuthClientMCP, testLoopback, challenge)
	p["response_type"] = "token"
	data := decodeMap(t, e.consentInfo(p))["data"].(map[string]any)
	if data["redirect_error"] != "unsupported_response_type" || data["first_party"] != true || data["loopback"] != true ||
		data["redirect_host"] != "127.0.0.1:51234" {
		t.Fatalf("first-party step-2 error: %v", data)
	}
	id := e.registerConnector("Conn")
	p = e.authzParams(id, testConnectorCB, challenge)
	p["response_type"] = "token"
	data = decodeMap(t, e.consentInfo(p))["data"].(map[string]any)
	if data["redirect_error"] != "unsupported_response_type" || data["first_party"] != false || data["loopback"] != false ||
		data["redirect_host"] != "connector.example.com" || !strings.HasPrefix(data["redirect_to"].(string), testConnectorCB+"?") {
		t.Fatalf("connector step-2 error: %v", data)
	}
}

func TestOAuthAuthorizeAppendsToExistingQuery(t *testing.T) {
	e := newOAuthEnv(t, withRemoteMCP())
	cb := "https://connector.example.com/cb?tenant=a%20b"
	w := e.postJSON("/api/v1/oauth/register", map[string]any{"client_name": "Conn", "redirect_uris": []string{cb}})
	id := decodeMap(t, w)["client_id"].(string)
	_, challenge := newPKCE()
	u := redirectTo(t, e.decide(e.authzParams(id, cb, challenge), "allow"))
	if !strings.HasPrefix(u.String(), cb+"&") || u.Query().Get("tenant") != "a b" || u.Query().Get("code") == "" {
		t.Fatalf("redirect %s", u)
	}
}

func TestOAuthConsentRoutesRequireWebSession(t *testing.T) {
	e := newOAuthEnv(t)
	key := e.apiKey(e.user, "write")
	_, challenge := newPKCE()
	p := e.authzParams(model.OAuthClientMCP, testLoopback, challenge)
	for _, w := range []*httptest.ResponseRecorder{e.consentInfo(p, bearer(key)), e.decide(p, "allow", bearer(key))} {
		if w.Code != 403 || errorKey(t, w) != "oauth_requires_web_session" {
			t.Fatalf("twk_ on consent: %d %s", w.Code, w.Body.String())
		}
	}
	tok := e.signIn()
	for _, w := range []*httptest.ResponseRecorder{e.consentInfo(p, bearer(tok.Access)), e.decide(p, "allow", bearer(tok.Access))} {
		if w.Code != 403 || errorKey(t, w) != "oauth_route_barred" {
			t.Fatalf("twko_ on consent: %d %s", w.Code, w.Body.String())
		}
	}
	gid := e.onlyGrantID()
	for _, b := range []string{key, tok.Access} {
		w := e.do(http.MethodDelete, "/api/v1/oauth/grants/"+gid, nil, bearer(b))
		if w.Code != 403 {
			t.Fatalf("grant delete with a key/token: %d", w.Code)
		}
	}
	if w := e.do(http.MethodDelete, "/api/v1/oauth/grants/"+gid+"/sessions/"+uuid.NewString(), nil, bearer(key)); w.Code != 403 || errorKey(t, w) != "oauth_requires_web_session" {
		t.Fatalf("session delete with twk_: %d %s", w.Code, w.Body.String())
	}
	// Listing: JWT and twk_ yes, twko_ no.
	if w := e.do(http.MethodGet, "/api/v1/oauth/grants", nil, bearer(key)); w.Code != 200 {
		t.Fatalf("list with twk_: %d", w.Code)
	}
	if w := e.do(http.MethodGet, "/api/v1/oauth/grants", nil, bearer(tok.Access)); w.Code != 403 || errorKey(t, w) != "oauth_requires_web_session" {
		t.Fatalf("list with twko_: %d %s", w.Code, w.Body.String())
	}
}

func TestOAuthConsentRefusesPasswordChangeAndInactiveUser(t *testing.T) {
	e := newOAuthEnv(t)
	_, challenge := newPKCE()
	p := e.authzParams(model.OAuthClientMCP, testLoopback, challenge)

	e.user.ForcePasswordChange = true
	for _, w := range []*httptest.ResponseRecorder{e.consentInfo(p), e.decide(p, "allow")} {
		if w.Code != 403 || errorKey(t, w) != "oauth_password_change_required" {
			t.Fatalf("forced password change: %d %s", w.Code, w.Body.String())
		}
	}
	e.user.ForcePasswordChange = false
	e.user.IsActive = false
	for _, w := range []*httptest.ResponseRecorder{e.consentInfo(p), e.decide(p, "allow")} {
		if w.Code != 403 || errorKey(t, w) != "oauth_account_disabled" {
			t.Fatalf("inactive user: %d %s", w.Code, w.Body.String())
		}
	}
	if len(e.repo.grants) != 0 {
		t.Fatal("refused consent created a grant")
	}
}

func TestOAuthServerOff(t *testing.T) {
	e := newOAuthEnv(t)
	tok := e.signIn()
	gid := e.onlyGrantID()

	off := newOAuthEnv(t, withServerOff())
	off.repo, off.users = e.repo, e.users
	off.svc = service.NewOAuthServerService(e.repo, e.users, nil, off.cfg)
	off.svc.SetClock(e.clock)
	off.jwt = e.jwt
	off.handler = off.buildRouter()

	_, challenge := newPKCE()
	p := off.authzParams(model.OAuthClientMCP, testLoopback, challenge)
	for _, w := range []*httptest.ResponseRecorder{off.consentInfo(p), off.decide(p, "allow")} {
		if w.Code != 404 || errorKey(t, w) != "oauth_server_disabled" {
			t.Fatalf("consent with server off: %d %s", w.Code, w.Body.String())
		}
	}
	for _, path := range []string{"/api/v1/oauth/token", "/api/v1/oauth/revoke"} {
		if w := off.postForm(path, url.Values{"grant_type": {"refresh_token"}, "token": {tok.Refresh}}); w.Code != 404 {
			t.Fatalf("%s with server off: %d", path, w.Code)
		}
	}
	// Every twko_ is refused, with a bare challenge.
	w := off.me(tok.Access)
	if w.Code != 401 || w.Header().Get("WWW-Authenticate") != `Bearer error="invalid_token"` {
		t.Fatalf("twko_ with server off: %d %q", w.Code, w.Header().Get("WWW-Authenticate"))
	}
	if w := off.do(http.MethodGet, "/api/v1/auth/me", nil); w.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Fatalf("bare challenge: %q", w.Header().Get("WWW-Authenticate"))
	}
	// Grants keep listing and revoking.
	if w := off.do(http.MethodGet, "/api/v1/oauth/grants", nil, bearer(off.jwt)); w.Code != 200 {
		t.Fatalf("list with server off: %d", w.Code)
	}
	if w := off.do(http.MethodDelete, "/api/v1/oauth/grants/"+gid, nil, bearer(off.jwt)); w.Code != 204 {
		t.Fatalf("revoke with server off: %d", w.Code)
	}
}

func (e *oauthEnv) onlyGrantID() string {
	e.t.Helper()
	w := e.do(http.MethodGet, "/api/v1/oauth/grants", nil, bearer(e.jwt))
	data := decodeMap(e.t, w)["data"].([]any)
	if len(data) != 1 {
		e.t.Fatalf("grants: %s", w.Body.String())
	}
	return data[0].(map[string]any)["id"].(string)
}

func TestOAuthConcurrentAllowOneGrant(t *testing.T) {
	e := newOAuthEnv(t)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, challenge := newPKCE()
			w := e.decide(e.authzParams(model.OAuthClientMCP, testLoopback, challenge), "allow")
			if w.Code != 200 {
				t.Errorf("allow: %d", w.Code)
			}
		}()
	}
	wg.Wait()
	if len(e.repo.grants) != 1 || len(e.repo.codes) != 10 {
		t.Fatalf("grants=%d codes=%d", len(e.repo.grants), len(e.repo.codes))
	}
}

// --- token endpoint: authorization_code ---

func TestOAuthCodeRedemption(t *testing.T) {
	e := newOAuthEnv(t)
	code, verifier := e.authorizeFor(model.OAuthClientMCP, testLoopback)
	tk := e.tokensFrom(e.redeem(model.OAuthClientMCP, code, verifier, testLoopback))
	if !strings.HasPrefix(tk.Access, "twko_") || len(tk.Access) != 69 || !strings.HasPrefix(tk.Refresh, "twkor_") ||
		tk.Expires != 3600 || tk.Scope != "taskwondo" || tk.Type != "Bearer" {
		t.Fatalf("tokens %+v", tk)
	}
	w := e.me(tk.Access)
	if w.Code != 200 {
		t.Fatalf("/auth/me with the token: %d %s", w.Code, w.Body.String())
	}
	oc := decodeMap(t, w)["data"].(map[string]any)["oauth_client"].(map[string]any)
	if oc["client_id"] != model.OAuthClientMCP || oc["client_name"] != "Taskwondo MCP" {
		t.Fatalf("oauth_client %v", oc)
	}
	if _, ok := decodeMap(t, e.me(e.jwt))["data"].(map[string]any)["oauth_client"]; ok {
		t.Fatal("oauth_client on a JWT principal")
	}
	// The request log names the app.
	if !strings.Contains(e.logs.String(), `"client_id":"taskwondo-mcp"`) {
		t.Fatalf("log line lacks client_id: %s", e.logs.String())
	}
	// Connected apps lists the session with its user agent.
	list := decodeMap(t, e.do(http.MethodGet, "/api/v1/oauth/grants", nil, bearer(e.jwt)))["data"].([]any)
	g := list[0].(map[string]any)
	sess := g["sessions"].([]any)
	if g["client_name"] != "Taskwondo MCP" || g["first_party"] != true || g["redirect_host"] != "" || len(sess) != 1 ||
		sess[0].(map[string]any)["user_agent"] != "taskwondo-mcp/1.2.3 (darwin)" {
		t.Fatalf("grants list %v", list)
	}
}

func TestOAuthCodeRefusals(t *testing.T) {
	e := newOAuthEnv(t)
	other := e.signIn()

	t.Run("expired", func(t *testing.T) {
		code, verifier := e.authorizeFor(model.OAuthClientMCP, testLoopback)
		e.advance(61 * time.Second)
		if c, _ := oauthError(t, e.redeem(model.OAuthClientMCP, code, verifier, testLoopback)); c != "invalid_grant" {
			t.Fatalf("expired: %s", c)
		}
	})
	t.Run("wrong verifier burns", func(t *testing.T) {
		code, verifier := e.authorizeFor(model.OAuthClientMCP, testLoopback)
		wrong, _ := newPKCE()
		if c, _ := oauthError(t, e.redeem(model.OAuthClientMCP, code, wrong, testLoopback)); c != "invalid_grant" {
			t.Fatalf("wrong verifier: %s", c)
		}
		if c, _ := oauthError(t, e.redeem(model.OAuthClientMCP, code, verifier, testLoopback)); c != "invalid_grant" {
			t.Fatalf("burned code retried: %s", c)
		}
	})
	t.Run("wrong redirect burns", func(t *testing.T) {
		code, verifier := e.authorizeFor(model.OAuthClientMCP, testLoopback)
		if c, _ := oauthError(t, e.redeem(model.OAuthClientMCP, code, verifier, "http://127.0.0.1:1/callback")); c != "invalid_grant" {
			t.Fatalf("wrong redirect: %s", c)
		}
		if c, _ := oauthError(t, e.redeem(model.OAuthClientMCP, code, verifier, testLoopback)); c != "invalid_grant" {
			t.Fatalf("burned code retried: %s", c)
		}
	})
	t.Run("malformed verifier is invalid_request and does not burn", func(t *testing.T) {
		code, verifier := e.authorizeFor(model.OAuthClientMCP, testLoopback)
		if c, _ := oauthError(t, e.redeem(model.OAuthClientMCP, code, "short", testLoopback)); c != "invalid_request" {
			t.Fatalf("short verifier: %s", c)
		}
		if c, _ := oauthError(t, e.redeem(model.OAuthClientMCP, code, strings.Repeat("a", 42)+"!", testLoopback)); c != "invalid_request" {
			t.Fatalf("bad charset verifier: %s", c)
		}
		e.tokensFrom(e.redeem(model.OAuthClientMCP, code, verifier, testLoopback))
	})
	t.Run("resource must match", func(t *testing.T) {
		code, verifier := e.authorizeFor(model.OAuthClientMCP, testLoopback)
		w := e.postForm("/api/v1/oauth/token", url.Values{
			"grant_type": {"authorization_code"}, "client_id": {model.OAuthClientMCP}, "code": {code},
			"redirect_uri": {testLoopback}, "code_verifier": {verifier}, "resource": {testOAuthIssuer + "/mcp"},
		})
		if c, _ := oauthError(t, w); c != "invalid_target" {
			t.Fatalf("resource mismatch: %s", c)
		}
		// Burned like every other failed check.
		if c, _ := oauthError(t, e.redeem(model.OAuthClientMCP, code, verifier, testLoopback)); c != "invalid_grant" {
			t.Fatalf("code retried after a resource mismatch: %s", c)
		}
	})
	t.Run("unparseable resource burns", func(t *testing.T) {
		code, verifier := e.authorizeFor(model.OAuthClientMCP, testLoopback)
		w := e.postForm("/api/v1/oauth/token", url.Values{
			"grant_type": {"authorization_code"}, "client_id": {model.OAuthClientMCP}, "code": {code},
			"redirect_uri": {testLoopback}, "code_verifier": {verifier}, "resource": {"not a url"},
		})
		if c, _ := oauthError(t, w); c != "invalid_target" {
			t.Fatalf("unparseable resource: %s", c)
		}
		if c, _ := oauthError(t, e.redeem(model.OAuthClientMCP, code, verifier, testLoopback)); c != "invalid_grant" {
			t.Fatalf("code retried after an unparseable resource: %s", c)
		}
	})
	t.Run("unknown code", func(t *testing.T) {
		_, verifier := newPKCE()
		if c, _ := oauthError(t, e.redeem(model.OAuthClientMCP, strings.Repeat("0", 64), verifier, testLoopback)); c != "invalid_grant" {
			t.Fatalf("unknown code: %s", c)
		}
	})
	t.Run("inactive user", func(t *testing.T) {
		code, verifier := e.authorizeFor(model.OAuthClientMCP, testLoopback)
		e.user.IsActive = false
		defer func() { e.user.IsActive = true }()
		if c, _ := oauthError(t, e.redeem(model.OAuthClientMCP, code, verifier, testLoopback)); c != "invalid_grant" {
			t.Fatalf("inactive: %s", c)
		}
	})
	if w := e.me(other.Access); w.Code != 200 {
		t.Fatalf("refusals touched another session: %d", w.Code)
	}
}

func TestOAuthCodeReuseRevokesItsSessionOnly(t *testing.T) {
	e := newOAuthEnv(t)
	other := e.signIn()
	code, verifier := e.authorizeFor(model.OAuthClientMCP, testLoopback)
	tk := e.tokensFrom(e.redeem(model.OAuthClientMCP, code, verifier, testLoopback))
	if c, _ := oauthError(t, e.redeem(model.OAuthClientMCP, code, verifier, testLoopback)); c != "invalid_grant" {
		t.Fatalf("reuse: %s", c)
	}
	if w := e.me(tk.Access); w.Code != 401 {
		t.Fatalf("session of a reused code still alive: %d", w.Code)
	}
	if w := e.me(other.Access); w.Code != 200 {
		t.Fatalf("reuse killed another session: %d", w.Code)
	}
}

func TestOAuthConcurrentDoubleRedemption(t *testing.T) {
	e := newOAuthEnv(t)
	code, verifier := e.authorizeFor(model.OAuthClientMCP, testLoopback)
	var wg sync.WaitGroup
	codes := make([]int, 2)
	bodies := make([]string, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			w := e.redeem(model.OAuthClientMCP, code, verifier, testLoopback)
			codes[i], bodies[i] = w.Code, w.Body.String()
		}(i)
	}
	wg.Wait()
	ok := 0
	for i := range codes {
		if codes[i] == 200 {
			ok++
		} else if !strings.Contains(bodies[i], "invalid_grant") {
			t.Fatalf("loser: %d %s", codes[i], bodies[i])
		}
	}
	if ok != 1 {
		t.Fatalf("%d successes", ok)
	}
}

// --- token endpoint: refresh_token ---

func TestOAuthRefreshRotation(t *testing.T) {
	e := newOAuthEnv(t)
	other := e.signIn()
	tk := e.signIn()

	e.advance(time.Hour)
	next := e.tokensFrom(e.refresh(tk.Refresh))
	if next.Refresh == tk.Refresh || next.Access == tk.Access {
		t.Fatal("refresh did not rotate")
	}
	if rt := e.repo.tokens[service.HashOAuthSecret(next.Refresh)]; !rt.ExpiresAt.Equal(e.clock().Add(30 * 24 * time.Hour)) {
		t.Fatalf("sliding expiry %v", rt.ExpiresAt)
	}
	// Grace window: refused, nothing revoked.
	e.advance(9 * time.Second)
	if c, _ := oauthError(t, e.refresh(tk.Refresh)); c != "invalid_grant" {
		t.Fatalf("within grace: %s", c)
	}
	if w := e.me(next.Access); w.Code != 200 {
		t.Fatalf("grace re-presentation revoked the session: %d", w.Code)
	}
	// Replay after the window revokes this session only.
	e.advance(2 * time.Second)
	if c, _ := oauthError(t, e.refresh(tk.Refresh)); c != "invalid_grant" {
		t.Fatalf("replay: %s", c)
	}
	if w := e.me(next.Access); w.Code != 401 {
		t.Fatalf("replay left the session alive: %d", w.Code)
	}
	if c, _ := oauthError(t, e.refresh(next.Refresh)); c != "invalid_grant" {
		t.Fatalf("refresh in revoked session: %s", c)
	}
	// The other device's session lives on (its access token has expired by
	// now; its refresh token still works).
	other2 := e.tokensFrom(e.refresh(other.Refresh))
	if w := e.me(other2.Access); w.Code != 200 {
		t.Fatalf("replay revoked another session: %d", w.Code)
	}
}

func TestOAuthRefreshRefusals(t *testing.T) {
	e := newOAuthEnv(t)
	tk := e.signIn()
	if c, _ := oauthError(t, e.refresh(tk.Refresh, "resource", testOAuthIssuer+"/mcp")); c != "invalid_target" {
		t.Fatalf("resource mismatch: %s", c)
	}
	if c, _ := oauthError(t, e.refresh(tk.Access)); c != "invalid_grant" {
		t.Fatalf("access token as refresh: %s", c)
	}
	if c, _ := oauthError(t, e.refresh("twkor_"+strings.Repeat("f", 64))); c != "invalid_grant" {
		t.Fatalf("unknown refresh: %s", c)
	}
	e.user.IsActive = false
	if c, _ := oauthError(t, e.refresh(tk.Refresh)); c != "invalid_grant" {
		t.Fatalf("inactive user: %s", c)
	}
	e.user.IsActive = true
	// 30 days idle: dead.
	e.advance(30*24*time.Hour + time.Minute)
	if c, _ := oauthError(t, e.refresh(tk.Refresh)); c != "invalid_grant" {
		t.Fatalf("30-day idle: %s", c)
	}
}

func TestOAuthTokenEndpointClientRules(t *testing.T) {
	e := newOAuthEnv(t)
	tk := e.signIn()
	// With remote MCP off, any Authorization header is invalid_client.
	w := e.postForm("/api/v1/oauth/token", url.Values{"grant_type": {"refresh_token"}, "client_id": {model.OAuthClientMCP}, "refresh_token": {tk.Refresh}},
		header("Authorization", "Bearer something"))
	if c, _ := oauthError(t, w); w.Code != 401 || c != "invalid_client" || w.Header().Get("WWW-Authenticate") != `Basic realm="taskwondo"` {
		t.Fatalf("Authorization on token endpoint: %d %s %v", w.Code, c, w.Header())
	}
	if c, _ := oauthError(t, e.postForm("/api/v1/oauth/token", url.Values{"grant_type": {"password"}, "client_id": {model.OAuthClientMCP}})); c != "unsupported_grant_type" {
		t.Fatalf("unknown grant: %s", c)
	}
	if c, _ := oauthError(t, e.postForm("/api/v1/oauth/token", url.Values{"grant_type": {model.OAuthGrantTokenExchange}, "client_id": {model.OAuthClientMCP}})); c != "unsupported_grant_type" {
		t.Fatalf("exchange with remote MCP off: %s", c)
	}
	on := newOAuthEnv(t, withRemoteMCP())
	if c, _ := oauthError(t, on.postForm("/api/v1/oauth/token", url.Values{"grant_type": {model.OAuthGrantTokenExchange}, "client_id": {model.OAuthClientMCP}})); c != "invalid_client" {
		t.Fatalf("exchange by a public client without basic: %s", c)
	}
	if c, _ := oauthError(t, e.postForm("/api/v1/oauth/token", url.Values{"grant_type": {"refresh_token"}, "client_id": {"nope"}})); c != "invalid_client" {
		t.Fatalf("unknown client: %s", c)
	}
	if c, _ := oauthError(t, e.postForm("/api/v1/oauth/token", url.Values{"grant_type": {"refresh_token"}})); c != "invalid_client" {
		t.Fatalf("no client: %s", c)
	}
	w = e.do(http.MethodPost, "/api/v1/oauth/token", strings.NewReader(`{}`), header("Content-Type", "application/json"))
	if c, _ := oauthError(t, w); c != "invalid_request" {
		t.Fatalf("json body: %s", c)
	}
	w = e.postForm("/api/v1/oauth/token", url.Values{"grant_type": {"refresh_token"}, "client_id": {model.OAuthClientMCP}, "refresh_token": {tk.Refresh, tk.Refresh}})
	if c, _ := oauthError(t, w); c != "invalid_request" {
		t.Fatalf("repeated parameter: %s", c)
	}
}

// --- revocation ---

func TestOAuthRevokeEndpoint(t *testing.T) {
	e := newOAuthEnv(t)
	a := e.signIn()
	b := e.signIn()

	revoke := func(tok string, extra ...string) *httptest.ResponseRecorder {
		v := url.Values{"token": {tok}}
		for i := 0; i+1 < len(extra); i += 2 {
			v.Set(extra[i], extra[i+1])
		}
		return e.postForm("/api/v1/oauth/revoke", v, header("Authorization", "Basic Zm9vOmJhcg=="))
	}
	if w := revoke(a.Access, "token_type_hint", "access_token"); w.Code != 200 {
		t.Fatalf("revoke access: %d", w.Code)
	}
	if w := e.me(a.Access); w.Code != 401 {
		t.Fatalf("revoked access still valid: %d", w.Code)
	}
	e.tokensFrom(e.refresh(a.Refresh)) // the session survives an access revoke
	if w := revoke(b.Refresh, "client_id", model.OAuthClientMCP); w.Code != 200 {
		t.Fatalf("revoke refresh: %d", w.Code)
	}
	if w := e.me(b.Access); w.Code != 401 {
		t.Fatalf("session revoke left access valid: %d", w.Code)
	}
	for _, tok := range []string{"twko_" + strings.Repeat("1", 64), "garbage", "twkor_" + strings.Repeat("2", 64)} {
		if w := revoke(tok); w.Code != 200 {
			t.Fatalf("unknown token %q: %d", tok, w.Code)
		}
	}
	if w := e.postForm("/api/v1/oauth/revoke", url.Values{}); w.Code != 400 {
		t.Fatalf("missing token: %d", w.Code)
	}
}

func TestOAuthConnectedAppsRevocation(t *testing.T) {
	e := newOAuthEnv(t)
	a := e.signIn()
	b := e.signIn()
	gid := e.onlyGrantID()
	list := decodeMap(t, e.do(http.MethodGet, "/api/v1/oauth/grants", nil, bearer(e.jwt)))["data"].([]any)
	sessions := list[0].(map[string]any)["sessions"].([]any)
	if len(sessions) != 2 {
		t.Fatalf("sessions %v", sessions)
	}
	first := sessions[0].(map[string]any)["id"].(string)
	if w := e.do(http.MethodDelete, "/api/v1/oauth/grants/"+gid+"/sessions/"+first, nil, bearer(e.jwt)); w.Code != 204 {
		t.Fatalf("sign out one: %d %s", w.Code, w.Body.String())
	}
	if w := e.do(http.MethodDelete, "/api/v1/oauth/grants/"+gid+"/sessions/"+first, nil, bearer(e.jwt)); w.Code != 404 || errorKey(t, w) != "oauth_session_not_found" {
		t.Fatalf("second sign out: %d %s", w.Code, w.Body.String())
	}
	alive := 0
	for _, tk := range []tokens{a, b} {
		if e.me(tk.Access).Code == 200 {
			alive++
		}
	}
	if alive != 1 {
		t.Fatalf("alive sessions after one sign-out: %d", alive)
	}
	if w := e.do(http.MethodDelete, "/api/v1/oauth/grants/"+gid, nil, bearer(e.jwt)); w.Code != 204 {
		t.Fatalf("revoke grant: %d", w.Code)
	}
	if e.me(a.Access).Code != 401 || e.me(b.Access).Code != 401 {
		t.Fatal("grant revoke left a session alive")
	}
	if w := e.do(http.MethodDelete, "/api/v1/oauth/grants/"+gid, nil, bearer(e.jwt)); w.Code != 404 || errorKey(t, w) != "oauth_grant_not_found" {
		t.Fatalf("second revoke: %d %s", w.Code, w.Body.String())
	}
	if w := e.do(http.MethodGet, "/api/v1/oauth/grants", nil, bearer(e.jwt)); len(decodeMap(t, w)["data"].([]any)) != 0 {
		t.Fatalf("revoked grant still listed: %s", w.Body.String())
	}
	// Another user's grant is a 404.
	e.signIn()
	gid = e.onlyGrantID()
	stranger := e.jwtFor(e.addUser("eve@example.com"))
	if w := e.do(http.MethodDelete, "/api/v1/oauth/grants/"+gid, nil, bearer(stranger)); w.Code != 404 {
		t.Fatalf("stranger revoke: %d", w.Code)
	}
	if w := e.do(http.MethodDelete, "/api/v1/oauth/grants/not-a-uuid", nil, bearer(e.jwt)); w.Code != 400 {
		t.Fatalf("bad id: %d", w.Code)
	}
}

func TestOAuthLastSessionRevokesGrant(t *testing.T) {
	e := newOAuthEnv(t)
	a := e.signIn()
	if w := e.postForm("/api/v1/oauth/revoke", url.Values{"token": {a.Refresh}}); w.Code != 200 {
		t.Fatalf("revoke: %d", w.Code)
	}
	if w := e.do(http.MethodGet, "/api/v1/oauth/grants", nil, bearer(e.jwt)); len(decodeMap(t, w)["data"].([]any)) != 0 {
		t.Fatalf("grant outlived its last session: %s", w.Body.String())
	}
}

// --- middleware: dispatch, challenge, bar, audience ---

func TestOAuthBearerDispatchAndChallenge(t *testing.T) {
	e := newOAuthEnv(t)
	tk := e.signIn()
	md := `resource_metadata="` + testOAuthIssuer + `/.well-known/oauth-protected-resource/api"`
	cases := []struct {
		name string
		opt  []reqOpt
		want string
	}{
		{"no header", nil, "Bearer " + md},
		{"basic scheme", []reqOpt{header("Authorization", "Basic abc")}, "Bearer " + md},
		{"refresh token as bearer", []reqOpt{bearer(tk.Refresh)}, "Bearer " + md + `, error="invalid_token"`},
		{"unknown twko_", []reqOpt{bearer("twko_" + strings.Repeat("a", 64))}, "Bearer " + md + `, error="invalid_token"`},
		{"malformed twko_", []reqOpt{bearer("twko_short")}, "Bearer " + md + `, error="invalid_token"`},
		{"bad twk_", []reqOpt{bearer("twk_nope")}, "Bearer " + md + `, error="invalid_token"`},
		{"bad jwt", []reqOpt{bearer("eyJ.bad.jwt")}, "Bearer " + md + `, error="invalid_token"`},
	}
	for _, c := range cases {
		w := e.do(http.MethodGet, "/api/v1/auth/me", nil, c.opt...)
		if w.Code != 401 || w.Header().Get("WWW-Authenticate") != c.want {
			t.Fatalf("%s: %d %q", c.name, w.Code, w.Header().Get("WWW-Authenticate"))
		}
		if decodeMap(t, w)["error"].(map[string]any)["code"] != "UNAUTHORIZED" {
			t.Fatalf("%s: body changed: %s", c.name, w.Body.String())
		}
	}
	// A refresh token is never looked up as an access token.
	if e.me(tk.Refresh).Code != 401 {
		t.Fatal("refresh token accepted as bearer")
	}
}

func TestOAuthRouteBarAtTheEntryPoint(t *testing.T) {
	e := newOAuthEnv(t)
	tk := e.signIn()
	key := e.apiKey(e.user, "write")
	barred := []struct{ method, path string }{
		{"POST", "/api/v1/user/api-keys"},
		{"PATCH", "/api/v1/user/api-keys/" + uuid.NewString()},
		{"DELETE", "/api/v1/user/api-keys/" + uuid.NewString()},
		{"POST", "/api/v1/auth/change-password"},
		{"POST", "/api/v1/auth/refresh"},
		{"GET", "/api/v1/oauth/authorize/client"},
		{"POST", "/api/v1/oauth/authorize"},
		{"DELETE", "/api/v1/oauth/grants/" + uuid.NewString()},
		{"DELETE", "/api/v1/user/connected-accounts/" + uuid.NewString()},
		{"GET", "/api/v1/admin/stats"},
		{"POST", "/api/v1/admin/users"},
		{"GET", "/metrics"},
		// Percent-encoded, doubled-slash and trailing-slash variants.
		{"GET", "/api/v1/%61dmin/stats"},
		{"POST", "/api/v1/user/api%2Dkeys"},
		{"GET", "/api/v1//admin/stats"},
		{"POST", "/api/v1/user/api-keys/"},
	}
	for i, b := range barred {
		w := e.do(b.method, b.path, strings.NewReader("{}"), bearer(tk.Access))
		if i >= 12 && w.Code == 404 {
			continue // a variant chi does not route is never served either
		}
		if w.Code != 403 || errorKey(t, w) != "oauth_route_barred" {
			t.Fatalf("%s %s with twko_: %d %s", b.method, b.path, w.Code, w.Body.String())
		}
	}
	// The same routes with a write twk_ key are not barred (metrics needs a
	// system key and the web-session routes refuse keys themselves).
	for _, b := range barred[:12] {
		w := e.do(b.method, b.path, strings.NewReader("{}"), bearer(key))
		if strings.Contains(w.Body.String(), "oauth_route_barred") {
			t.Fatalf("%s %s barred for twk_", b.method, b.path)
		}
	}
	for _, ok := range []struct{ method, path string }{
		{"GET", "/api/v1/user/api-keys"},
		{"GET", "/api/v1/user/connected-accounts"},
		{"GET", "/api/v1/users"},
		{"POST", "/api/v1/acme/projects/TF/items"},
	} {
		if w := e.do(ok.method, ok.path, strings.NewReader("{}"), bearer(tk.Access)); w.Code != 200 {
			t.Fatalf("%s %s with twko_: %d %s", ok.method, ok.path, w.Code, w.Body.String())
		}
	}
}

func TestOAuthInactiveUserTokenRefused(t *testing.T) {
	e := newOAuthEnv(t)
	tk := e.signIn()
	e.user.IsActive = false
	if w := e.me(tk.Access); w.Code != 401 {
		t.Fatalf("inactive user's token: %d", w.Code)
	}
	e.user.IsActive = true
	if w := e.me(tk.Access); w.Code != 200 {
		t.Fatalf("reactivated user's token: %d", w.Code)
	}
}

func TestOAuthAccessTokenExpiry(t *testing.T) {
	e := newOAuthEnv(t)
	tk := e.signIn()
	e.advance(time.Hour)
	if w := e.me(tk.Access); w.Code != 401 {
		t.Fatalf("expired access token: %d", w.Code)
	}
}

func TestOAuthLastUsedThrottled(t *testing.T) {
	e := newOAuthEnv(t)
	tk := e.signIn()
	base := e.repo.touches
	for i := 0; i < 5; i++ {
		e.me(tk.Access)
	}
	if got := e.repo.touches - base; got != 1 {
		t.Fatalf("touches within a minute = %d, want 1", got)
	}
	e.advance(61 * time.Second)
	e.me(tk.Access)
	if got := e.repo.touches - base; got != 2 {
		t.Fatalf("touches after a minute = %d, want 2", got)
	}
}

func TestOAuthStorageFailureIsNever401(t *testing.T) {
	e := newOAuthEnv(t, withRemoteMCP())
	tk := e.signIn()
	conn := e.connectorTokens(e.addUser("con@example.com"))
	e.repo.fail = errors.New("connection refused")
	defer func() { e.repo.fail = nil }()

	w := e.me(tk.Access)
	if w.Code != 503 || w.Header().Get("Retry-After") != "5" ||
		decodeMap(t, w)["error"].(map[string]any)["code"] != "SERVICE_UNAVAILABLE" {
		t.Fatalf("validation with storage down: %d %v %s", w.Code, w.Header(), w.Body.String())
	}
	for name, w := range map[string]*httptest.ResponseRecorder{
		"refresh":  e.refresh(tk.Refresh),
		"code":     e.redeem(model.OAuthClientMCP, strings.Repeat("a", 64), strings.Repeat("v", 43), testLoopback),
		"exchange": e.exchange(conn.Access),
		"revoke":   e.postForm("/api/v1/oauth/revoke", url.Values{"token": {tk.Refresh}}),
	} {
		c, d := oauthError(t, w)
		if w.Code != 503 || c != "temporarily_unavailable" || d == service.SubjectTokenInvalid || w.Header().Get("Retry-After") == "" {
			t.Fatalf("%s with storage down: %d %s %s", name, w.Code, c, d)
		}
	}
}

func TestOAuthTokensNeverLogged(t *testing.T) {
	e := newOAuthEnv(t, withRemoteMCP())
	tk := e.signIn()
	next := e.tokensFrom(e.refresh(tk.Refresh))
	e.refresh(tk.Refresh) // grace refusal
	e.me(next.Access)
	e.postForm("/api/v1/oauth/revoke", url.Values{"token": {next.Refresh}})
	conn := e.connectorTokens(e.user)
	child := e.tokensFrom(e.exchange(conn.Access))
	e.exchange("twko_" + strings.Repeat("e", 64))
	logs := e.logs.String()
	for _, secret := range []string{tk.Access, tk.Refresh, next.Access, next.Refresh, conn.Access, conn.Refresh, child.Access, testRemoteSecret} {
		if strings.Contains(logs, secret) {
			t.Fatalf("a token or secret reached the logs")
		}
	}
	if strings.Contains(logs, "twko_") || strings.Contains(logs, "twkor_") {
		t.Fatalf("a token prefix reached the logs: %s", logs)
	}
}

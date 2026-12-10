package handler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/marcoshack/taskwondo/internal/model"
	"github.com/marcoshack/taskwondo/internal/service"
)

func basicAuth(id, secret string) reqOpt {
	raw := url.QueryEscape(id) + ":" + url.QueryEscape(secret)
	return header("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(raw)))
}

func (e *oauthEnv) register(body any) *httptest.ResponseRecorder {
	return e.postJSON("/api/v1/oauth/register", body)
}

func (e *oauthEnv) registerConnector(name string) string {
	e.t.Helper()
	w := e.register(map[string]any{"client_name": name, "redirect_uris": []string{testConnectorCB}})
	if w.Code != 201 {
		e.t.Fatalf("register: %d %s", w.Code, w.Body.String())
	}
	return decodeMap(e.t, w)["client_id"].(string)
}

// connectorTokens registers a connector and signs user in to it.
func (e *oauthEnv) connectorTokens(user *model.User) tokens {
	e.t.Helper()
	id := e.registerConnector("Claude")
	code, verifier := e.authorizeFor(id, testConnectorCB, bearer(e.jwtFor(user)))
	return e.tokensFrom(e.redeem(id, code, verifier, testConnectorCB))
}

func (e *oauthEnv) exchange(subject string, extra ...string) *httptest.ResponseRecorder {
	v := url.Values{
		"grant_type":         {model.OAuthGrantTokenExchange},
		"subject_token":      {subject},
		"subject_token_type": {model.OAuthTokenTypeAccessToken},
	}
	for i := 0; i+1 < len(extra); i += 2 {
		v.Set(extra[i], extra[i+1])
	}
	return e.postForm("/api/v1/oauth/token", v, basicAuth(model.OAuthClientMCPRemote, testRemoteSecret))
}

func expectSubjectInvalid(t *testing.T, name string, w *httptest.ResponseRecorder) {
	t.Helper()
	c, d := oauthError(t, w)
	if w.Code != 400 || c != "invalid_request" || d != service.SubjectTokenInvalid {
		t.Fatalf("%s: %d %s %q", name, w.Code, c, d)
	}
}

// --- registration ---

func TestOAuthRegister(t *testing.T) {
	e := newOAuthEnv(t, withRemoteMCP())
	w := e.register(map[string]any{
		"client_name": "Claude", "redirect_uris": []string{testConnectorCB},
		"token_endpoint_auth_method": "client_secret_post", "grant_types": []string{"client_credentials"},
	})
	if w.Code != 201 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("register: %d %s", w.Code, w.Body.String())
	}
	m := decodeMap(t, w)
	id := m["client_id"].(string)
	if !strings.HasPrefix(id, "tc_") || len(id) != 35 || m["token_endpoint_auth_method"] != "none" ||
		m["client_name"] != "Claude" || m["client_id_issued_at"] == nil ||
		m["grant_types"].([]any)[0] != "authorization_code" || m["response_types"].([]any)[0] != "code" {
		t.Fatalf("registration response %v", m)
	}
	c := e.repo.clients[id]
	if c.FirstParty || c.ClientType != "public" || c.AllowedResources[0] != "mcp" || *c.RegisteredByIP != "203.0.113.9" {
		t.Fatalf("registered row %+v", c)
	}

	off := newOAuthEnv(t)
	if w := off.register(map[string]any{"redirect_uris": []string{testConnectorCB}}); w.Code != 404 {
		t.Fatalf("register with remote off: %d", w.Code)
	}
}

func TestOAuthRegisterRedirectRules(t *testing.T) {
	e := newOAuthEnv(t, withRemoteMCP())
	bad := [][]string{
		{},
		{"http://connector.example.com/cb"}, // plain http, not loopback
		{"https://connector.example.com/cb#frag"}, // fragment
		{"https://user@connector.example.com/cb"}, // userinfo
		{"/relative"}, // not absolute
		{"https://xn--e1afmkfd.example/cb", "ftp://x/cb"}, // one bad among good
		{"https://сonnector.example.com/cb"},              // Cyrillic homograph
		{"https://connector.example.com​/cb"},             // zero-width
		{"https://Connector.example.com/cb"},              // not lowercase
		{"https://connector.example.com./cb"},             // trailing dot
		{"https://connector.example.com/" + strings.Repeat("a", 2048)},
		{"https://a.example/1", "https://a.example/2", "https://a.example/3", "https://a.example/4", "https://a.example/5",
			"https://a.example/6", "https://a.example/7", "https://a.example/8", "https://a.example/9", "https://a.example/10", "https://a.example/11"},
	}
	for _, uris := range bad {
		w := e.register(map[string]any{"client_name": "x", "redirect_uris": uris})
		if c, _ := oauthError(t, w); w.Code != 400 || c != "invalid_redirect_uri" {
			t.Fatalf("%v: %d %s", uris, w.Code, w.Body.String())
		}
	}
	for _, uris := range [][]string{
		{"http://localhost:8080/cb"}, {"http://127.0.0.5/cb"}, {"http://[::1]:7/cb"}, {"https://xn--e1afmkfd.example/cb"},
	} {
		if w := e.register(map[string]any{"redirect_uris": uris}); w.Code != 201 {
			t.Fatalf("%v: %d %s", uris, w.Code, w.Body.String())
		}
	}
	for _, body := range []string{"{", `{"redirect_uris": "https://x.example/cb"}`, `{"client_name": 5, "redirect_uris": ["https://x.example/cb"]}`} {
		w := e.do(http.MethodPost, "/api/v1/oauth/register", strings.NewReader(body), header("Content-Type", "application/json"))
		if c, _ := oauthError(t, w); w.Code != 400 || c != "invalid_client_metadata" {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body.String())
		}
	}
}

// A client's redirect URIs total at most 4096 bytes.
func TestOAuthRegisterRedirectBytes(t *testing.T) {
	e := newOAuthEnv(t, withRemoteMCP())
	uri := func(i int) string {
		return "https://connector.example.com/" + strings.Repeat(string(rune('a'+i)), 1500)
	}
	w := e.register(map[string]any{"redirect_uris": []string{uri(0), uri(1), uri(2)}})
	if c, d := oauthError(t, w); w.Code != 400 || c != "invalid_redirect_uri" || !strings.Contains(d, "4096") {
		t.Fatalf("over 4096 bytes: %d %s", w.Code, w.Body.String())
	}
	// Duplicates count once.
	if w := e.register(map[string]any{"redirect_uris": []string{uri(0), uri(1), uri(0), uri(1)}}); w.Code != 201 {
		t.Fatalf("under 4096 bytes: %d %s", w.Code, w.Body.String())
	}
}

// Never-consented dynamic clients are capped globally; a consent or the
// passing of their 24 hours frees room.
func TestOAuthRegisterPendingCap(t *testing.T) {
	e := newOAuthEnv(t, withRemoteMCP(), withRegisterMaxPending(2))
	first := e.registerConnector("One")
	e.registerConnector("Two")
	w := e.register(map[string]any{"client_name": "Three", "redirect_uris": []string{testConnectorCB}})
	if c, _ := oauthError(t, w); w.Code != 503 || c != "temporarily_unavailable" || w.Header().Get("Retry-After") == "" ||
		w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("over the cap: %d %s %v", w.Code, w.Body.String(), w.Header())
	}
	if n := len(e.repo.clients); n != 4 { // two first-party + two dynamic
		t.Fatalf("refused registration stored a client: %d clients", n)
	}
	// A consented client no longer counts.
	e.authorizeFor(first, testConnectorCB)
	e.registerConnector("Three")
	if w := e.register(map[string]any{"redirect_uris": []string{testConnectorCB}}); w.Code != 503 {
		t.Fatalf("cap after one consent: %d", w.Code)
	}
	// Past 24 hours they are cleanup's, not the cap's.
	e.advance(24*time.Hour + time.Second)
	e.registerConnector("Four")
}

// One address cannot hold more than its share of never-consented clients, so
// it cannot fill the global cap and lock everyone else out.
func TestOAuthRegisterPendingCapPerIP(t *testing.T) {
	e := newOAuthEnv(t, withRemoteMCP(), withRegisterMaxPendingPerIP(2), withRegisterMaxPending(4))
	const other = "198.51.100.7"
	registerFrom := func(ip string) *httptest.ResponseRecorder {
		return e.postJSON("/api/v1/oauth/register",
			map[string]any{"client_name": "x", "redirect_uris": []string{testConnectorCB}}, header(testClientIPHeader, ip))
	}
	first := e.registerConnector("One")
	e.registerConnector("Two")
	w := e.register(map[string]any{"client_name": "Three", "redirect_uris": []string{testConnectorCB}})
	if c, _ := oauthError(t, w); w.Code != 503 || c != "temporarily_unavailable" || w.Header().Get("Retry-After") == "" ||
		w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("over the per-address cap: %d %s %v", w.Code, w.Body.String(), w.Header())
	}
	if !strings.Contains(e.logs.String(), "too many never-consented clients from one address") {
		t.Fatalf("per-address refusal not logged: %s", e.logs.String())
	}
	if n := len(e.repo.clients); n != 4 { // two first-party + two dynamic
		t.Fatalf("refused registration stored a client: %d clients", n)
	}
	// Another address still registers; the global cap (4) is not reached.
	if w := registerFrom(other); w.Code != 201 {
		t.Fatalf("another address: %d %s", w.Code, w.Body.String())
	}
	// A consent frees the address's room.
	e.authorizeFor(first, testConnectorCB)
	e.registerConnector("Three")
	if w := e.register(map[string]any{"redirect_uris": []string{testConnectorCB}}); w.Code != 503 {
		t.Fatalf("per-address cap after one consent: %d", w.Code)
	}
	// Past 24 hours the address's clients no longer count.
	e.advance(24*time.Hour + time.Second)
	e.registerConnector("Four")
	// The global cap still applies across addresses: 4 pending now.
	for _, ip := range []string{other, other, "192.0.2.1"} {
		if w := registerFrom(ip); w.Code != 201 {
			t.Fatalf("from %s: %d %s", ip, w.Code, w.Body.String())
		}
	}
	if w := registerFrom("192.0.2.2"); w.Code != 503 {
		t.Fatalf("global cap with every address under its own: %d", w.Code)
	}
}

func TestOAuthRegisterCountFailureIsRetryable(t *testing.T) {
	e := newOAuthEnv(t, withRemoteMCP())
	e.repo.fail = errors.New("db down")
	w := e.register(map[string]any{"redirect_uris": []string{testConnectorCB}})
	if c, _ := oauthError(t, w); w.Code != 503 || c != "temporarily_unavailable" {
		t.Fatalf("storage failure: %d %s", w.Code, w.Body.String())
	}
}

func TestOAuthRegisterNames(t *testing.T) {
	e := newOAuthEnv(t, withRemoteMCP())
	brand, _ := json.Marshal("Acme Tasks")
	e.settings.settings["brand_name"] = &model.SystemSetting{Key: "brand_name", Value: brand}
	cases := map[string]string{
		"":                          "MCP client",
		"   ":                       "MCP client",
		"Taskwondo":                 "MCP client",
		"taskwondo-mcp":             "MCP client",
		"Taskwondo MCP":             "MCP client",
		"Official TASKWONDO helper": "MCP client",
		"Task​wondo":                "MCP client", // zero-width stripped first
		"Task‮wondo":                "MCP client", // bidi override stripped first
		"my acme tasks bot":         "MCP client", // instance brand
		"  ChatGPT  ":               "ChatGPT",
		"Cla\u0007ude":              "Claude",
		strings.Repeat("é", 150):    strings.Repeat("é", 100),
	}
	for in, want := range cases {
		w := e.register(map[string]any{"client_name": in, "redirect_uris": []string{testConnectorCB}})
		if got := decodeMap(t, w)["client_name"]; got != want {
			t.Fatalf("name %q registered as %q, want %q", in, got, want)
		}
	}
	// Absent name.
	w := e.register(map[string]any{"redirect_uris": []string{testConnectorCB}})
	if got := decodeMap(t, w)["client_name"]; got != "MCP client" {
		t.Fatalf("absent name: %v", got)
	}
	// A short brand is not used for matching.
	short, _ := json.Marshal("AB")
	e.settings.settings["brand_name"] = &model.SystemSetting{Key: "brand_name", Value: short}
	if got := decodeMap(t, e.register(map[string]any{"client_name": "ABC tool", "redirect_uris": []string{testConnectorCB}}))["client_name"]; got != "ABC tool" {
		t.Fatalf("short brand matched: %v", got)
	}
}

// --- consent for connectors ---

func TestOAuthConnectorConsent(t *testing.T) {
	e := newOAuthEnv(t, withRemoteMCP())
	id := e.registerConnector("Claude")
	_, challenge := newPKCE()
	p := e.authzParams(id, testConnectorCB, challenge)
	p["scope"] = "offline_access taskwondo profile"
	w := e.consentInfo(p)
	data := decodeMap(t, w)["data"].(map[string]any)
	if w.Code != 200 || data["first_party"] != false || data["resource"] != testOAuthIssuer+"/mcp" ||
		data["redirect_host"] != "connector.example.com" || data["loopback"] != false ||
		len(data["scopes"].([]any)) != 1 || data["scopes"].([]any)[0] != "taskwondo" {
		t.Fatalf("connector consent: %d %v", w.Code, data)
	}
	p["scope"] = "offline_access"
	if data := decodeMap(t, e.consentInfo(p))["data"].(map[string]any); data["redirect_error"] != nil {
		t.Fatalf("unknown-only scope refused: %v", data)
	}
	p["resource"] = testOAuthIssuer + "/api"
	if data := decodeMap(t, e.consentInfo(p))["data"].(map[string]any); data["redirect_error"] != "invalid_target" {
		t.Fatalf("API resource for a connector: %v", data)
	}
	// Grants list shows the connector's redirect host.
	e.connectorTokens(e.user)
	list := decodeMap(t, e.do(http.MethodGet, "/api/v1/oauth/grants", nil, bearer(e.jwt)))["data"].([]any)
	if g := list[0].(map[string]any); g["redirect_host"] != "connector.example.com" || g["first_party"] != false {
		t.Fatalf("connector grant listing %v", g)
	}

	// With remote MCP off, a connector cannot be sent through consent.
	off := newOAuthEnv(t)
	off.repo.clients[id] = e.repo.clients[id]
	p = off.authzParams(id, testConnectorCB, challenge)
	if data := decodeMap(t, off.consentInfo(p))["data"].(map[string]any); data["redirect_error"] != "invalid_target" {
		t.Fatalf("connector with remote off: %v", data)
	}
}

func TestOAuthConnectorTokenRefusedByAPI(t *testing.T) {
	e := newOAuthEnv(t, withRemoteMCP())
	conn := e.connectorTokens(e.user)
	for i := 0; i < 3; i++ {
		w := e.me(conn.Access)
		want := `Bearer resource_metadata="` + testOAuthIssuer + `/.well-known/oauth-protected-resource/api", error="invalid_token", error_description="token not issued for this resource"`
		if w.Code != 401 || w.Header().Get("WWW-Authenticate") != want {
			t.Fatalf("connector token at the API: %d %q", w.Code, w.Header().Get("WWW-Authenticate"))
		}
	}
	if n := strings.Count(e.logs.String(), "oauth token refused: not issued for this resource"); n != 1 {
		t.Fatalf("audience refusal logged %d times within a minute, want 1", n)
	}
	e.advance(61 * time.Second)
	e.me(conn.Access)
	if n := strings.Count(e.logs.String(), "oauth token refused: not issued for this resource"); n != 2 {
		t.Fatalf("audience refusal logged %d times after a minute, want 2", n)
	}
	if !strings.Contains(e.logs.String(), `"clientName":"Claude"`) {
		t.Fatal("audience log lacks clientName")
	}
}

// One client's code, refresh token or revocation cannot be used by another.
func TestOAuthCrossClient(t *testing.T) {
	e := newOAuthEnv(t, withRemoteMCP())
	a := e.registerConnector("Connector A")
	b := e.registerConnector("Connector B")
	refresh := func(clientID, rt string) *httptest.ResponseRecorder {
		return e.postForm("/api/v1/oauth/token", url.Values{"grant_type": {"refresh_token"}, "client_id": {clientID}, "refresh_token": {rt}})
	}
	revoke := func(tok, clientID string) *httptest.ResponseRecorder {
		return e.postForm("/api/v1/oauth/revoke", url.Values{"token": {tok}, "client_id": {clientID}})
	}

	// A's code with B's client_id: invalid_grant, and the code is burned.
	code, verifier := e.authorizeFor(a, testConnectorCB)
	if w := e.redeem(b, code, verifier, testConnectorCB); w.Code != 400 {
		t.Fatalf("A's code as B: %d %s", w.Code, w.Body.String())
	} else if c, _ := oauthError(t, w); c != "invalid_grant" {
		t.Fatalf("A's code as B: %s", c)
	}
	if c, _ := oauthError(t, e.redeem(a, code, verifier, testConnectorCB)); c != "invalid_grant" {
		t.Fatalf("A's code after B tried it: %s", c)
	}

	// A's refresh token with B's client_id: invalid_grant, A's session lives.
	code, verifier = e.authorizeFor(a, testConnectorCB)
	tokA := e.tokensFrom(e.redeem(a, code, verifier, testConnectorCB))
	if c, _ := oauthError(t, refresh(b, tokA.Refresh)); c != "invalid_grant" {
		t.Fatalf("A's refresh as B: %s", c)
	}
	e.tokensFrom(e.exchange(tokA.Access)) // A's access token still works
	tokA = e.tokensFrom(refresh(a, tokA.Refresh))

	// Revocation naming another client is a silent no-op.
	if w := revoke(tokA.Refresh, b); w.Code != 200 {
		t.Fatalf("revoke A's refresh as B: %d", w.Code)
	}
	if w := revoke(tokA.Access, b); w.Code != 200 {
		t.Fatalf("revoke A's access as B: %d", w.Code)
	}
	e.tokensFrom(e.exchange(tokA.Access))
	tokA = e.tokensFrom(refresh(a, tokA.Refresh))
	first := e.signIn()
	if w := revoke(first.Access, a); w.Code != 200 {
		t.Fatalf("revoke a first-party token as A: %d", w.Code)
	}
	if w := e.me(first.Access); w.Code != 200 {
		t.Fatalf("first-party token after a foreign revoke: %d", w.Code)
	}
	// The owner's revocation works.
	if w := revoke(tokA.Refresh, a); w.Code != 200 {
		t.Fatalf("revoke as A: %d", w.Code)
	}
	if c, _ := oauthError(t, refresh(a, tokA.Refresh)); c != "invalid_grant" {
		t.Fatalf("refresh after the owner revoked: %s", c)
	}
}

// --- client_secret_basic ---

func TestOAuthClientSecretBasic(t *testing.T) {
	e := newOAuthEnv(t, withRemoteMCP())
	conn := e.connectorTokens(e.user)
	ok := e.exchange(conn.Access)
	if ok.Code != 200 {
		t.Fatalf("exchange: %d %s", ok.Code, ok.Body.String())
	}

	form := url.Values{"grant_type": {model.OAuthGrantTokenExchange}, "subject_token": {conn.Access},
		"subject_token_type": {model.OAuthTokenTypeAccessToken}}
	tokenWith := func(opts ...reqOpt) *httptest.ResponseRecorder {
		return e.postForm("/api/v1/oauth/token", form, opts...)
	}
	cases := map[string]*httptest.ResponseRecorder{
		"wrong secret":     tokenWith(basicAuth(model.OAuthClientMCPRemote, testRemoteSecret+"x")),
		"missing secret":   tokenWith(),
		"empty secret":     tokenWith(basicAuth(model.OAuthClientMCPRemote, "")),
		"public w/ secret": tokenWith(basicAuth(model.OAuthClientMCP, "anything")),
		"unknown client":   tokenWith(basicAuth("tc_nobody", "secret")),
		"malformed basic":  tokenWith(header("Authorization", "Basic !!!")),
		"no colon":         tokenWith(header("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("abc")))),
		"bearer scheme":    tokenWith(header("Authorization", "Bearer "+testRemoteSecret)),
	}
	formMismatch := url.Values{"client_id": {model.OAuthClientMCP}}
	for k, v := range form {
		formMismatch[k] = v
	}
	cases["form client differs"] = e.postForm("/api/v1/oauth/token", formMismatch, basicAuth(model.OAuthClientMCPRemote, testRemoteSecret))
	for name, w := range cases {
		c, d := oauthError(t, w)
		if w.Code != 401 || c != "invalid_client" || d != "client authentication failed" || w.Header().Get("WWW-Authenticate") != `Basic realm="taskwondo"` {
			t.Fatalf("%s: %d %s %q %v", name, w.Code, c, d, w.Header())
		}
	}

	// A public client with an empty password is the none method.
	code, verifier := e.authorizeFor(model.OAuthClientMCP, testLoopback)
	w := e.postForm("/api/v1/oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {testLoopback}, "code_verifier": {verifier}}, basicAuth(model.OAuthClientMCP, ""))
	tk := e.tokensFrom(w)

	// The confidential client may only exchange.
	for name, v := range map[string]url.Values{
		"code":    {"grant_type": {"authorization_code"}, "code": {strings.Repeat("a", 64)}, "redirect_uri": {testLoopback}, "code_verifier": {verifier}},
		"refresh": {"grant_type": {"refresh_token"}, "refresh_token": {tk.Refresh}},
	} {
		w := e.postForm("/api/v1/oauth/token", v, basicAuth(model.OAuthClientMCPRemote, testRemoteSecret))
		if c, _ := oauthError(t, w); w.Code != 400 || c != "unauthorized_client" {
			t.Fatalf("confidential %s: %d %s", name, w.Code, c)
		}
	}
	// Revoke ignores Authorization entirely.
	if w := e.postForm("/api/v1/oauth/revoke", url.Values{"token": {"garbage"}}, basicAuth(model.OAuthClientMCPRemote, "wrong")); w.Code != 200 {
		t.Fatalf("revoke with bad basic: %d", w.Code)
	}
}

func TestOAuthSecretRotationWindow(t *testing.T) {
	e := newOAuthEnv(t, withRemoteMCP(testRemoteSecret2, testRemoteSecret))
	conn := e.connectorTokens(e.user)
	for _, s := range []string{testRemoteSecret, testRemoteSecret2} {
		w := e.postForm("/api/v1/oauth/token", url.Values{"grant_type": {model.OAuthGrantTokenExchange},
			"subject_token": {conn.Access}, "subject_token_type": {model.OAuthTokenTypeAccessToken}}, basicAuth(model.OAuthClientMCPRemote, s))
		if w.Code != 200 {
			t.Fatalf("secret during rotation: %d %s", w.Code, w.Body.String())
		}
	}
	single := newOAuthEnv(t, withRemoteMCP(testRemoteSecret2))
	if single.svc.VerifiesBasic("Basic " + base64.StdEncoding.EncodeToString([]byte(model.OAuthClientMCPRemote+":"+testRemoteSecret))) {
		t.Fatal("retired secret still verifies")
	}
}

// --- token exchange ---

func TestOAuthExchange(t *testing.T) {
	e := newOAuthEnv(t, withRemoteMCP())
	conn := e.connectorTokens(e.user)
	child := e.tokensFrom(e.exchange(conn.Access))
	if !strings.HasPrefix(child.Access, "twko_") || child.Refresh != "" || child.Issued != model.OAuthTokenTypeAccessToken ||
		child.Type != "Bearer" || child.Expires != 300 || child.Scope != "taskwondo" {
		t.Fatalf("exchange response %+v", child)
	}
	w := e.me(child.Access)
	if w.Code != 200 {
		t.Fatalf("child at the API: %d %s", w.Code, w.Body.String())
	}
	if oc := decodeMap(t, w)["data"].(map[string]any)["oauth_client"].(map[string]any); oc["client_name"] != "Claude" {
		t.Fatalf("child oauth_client %v", oc)
	}
	logs := e.logs.String()
	if !strings.Contains(logs, `"actor":"taskwondo-mcp-remote"`) || !strings.Contains(logs, `"client_id":"tc_`) {
		t.Fatalf("log line lacks actor/client_id: %s", logs)
	}
	// The deny-list applies to exchanged tokens unchanged.
	if w := e.do(http.MethodGet, "/api/v1/admin/stats", nil, bearer(child.Access)); w.Code != 403 || errorKey(t, w) != "oauth_route_barred" {
		t.Fatalf("child on a barred route: %d", w.Code)
	}
	// Explicit resource and audience naming the API are accepted; a narrower scope too.
	e.tokensFrom(e.exchange(conn.Access, "resource", testOAuthIssuer+"/api", "audience", testOAuthIssuer+"/api", "scope", "taskwondo",
		"requested_token_type", model.OAuthTokenTypeAccessToken))

	// The child never outlives its subject.
	e.advance(OAuthTestAccessTTL - 2*time.Minute)
	short := e.tokensFrom(e.exchange(conn.Access))
	if short.Expires != 120 {
		t.Fatalf("child expiry capped by subject: %d", short.Expires)
	}
}

const OAuthTestAccessTTL = time.Hour

// An instance admin acting through a connector acts as a regular user: the
// exchanged token cannot read a project the admin is not a member of, while
// the admin's first-party token and user API key can, as before.
func TestOAuthConnectorTokenCarriesNoAdminPower(t *testing.T) {
	e := newOAuthEnv(t, withRemoteMCP())
	owner := e.addUser("owner@example.com")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/default/projects", strings.NewReader(`{"name":"Secret","key":"SEC"}`))
	req = req.WithContext(model.ContextWithAuthInfo(req.Context(), &model.AuthInfo{UserID: owner.ID, Email: owner.Email, GlobalRole: model.RoleUser}))
	cw := httptest.NewRecorder()
	e.projects.Create(cw, req)
	if cw.Code != http.StatusCreated {
		t.Fatalf("creating project: %d %s", cw.Code, cw.Body.String())
	}

	admin := e.addUser("admin@example.com")
	admin.GlobalRole = model.RoleAdmin
	adminJWT := e.jwtFor(admin)
	get := func(tok string) int {
		return e.do(http.MethodGet, "/api/v1/default/projects/SEC", nil, bearer(tok)).Code
	}

	conn := e.connectorTokens(admin)
	child := e.tokensFrom(e.exchange(conn.Access))
	if code := get(child.Access); code != http.StatusNotFound {
		t.Fatalf("admin's connector-derived token read a foreign project: %d", code)
	}

	code, verifier := e.authorizeFor(model.OAuthClientMCP, testLoopback, bearer(adminJWT))
	first := e.tokensFrom(e.redeem(model.OAuthClientMCP, code, verifier, testLoopback))
	if code := get(first.Access); code != http.StatusOK {
		t.Fatalf("admin's first-party token: %d", code)
	}
	if code := get(e.apiKey(admin, "write")); code != http.StatusOK {
		t.Fatalf("admin's twk_ key: %d", code)
	}
	if code := get(adminJWT); code != http.StatusOK {
		t.Fatalf("admin's web session: %d", code)
	}
	// /auth/me reports the role each principal acts with.
	role := func(tok string) string {
		w := e.me(tok)
		if w.Code != http.StatusOK {
			t.Fatalf("/auth/me: %d %s", w.Code, w.Body.String())
		}
		return decodeMap(t, w)["data"].(map[string]any)["global_role"].(string)
	}
	// The connector's own token is for the MCP resource; the exchanged
	// token is how a connector reaches /auth/me.
	if r := role(child.Access); r != model.RoleUser {
		t.Fatalf("/auth/me for the admin's exchanged token: global_role %q", r)
	}
	for name, tok := range map[string]string{"first-party": first.Access, "web session": adminJWT} {
		if r := role(tok); r != model.RoleAdmin {
			t.Fatalf("/auth/me for the admin's %s: global_role %q", name, r)
		}
	}
	// A regular member reaches it through a connector as usual.
	ownerChild := e.tokensFrom(e.exchange(e.connectorTokens(owner).Access))
	if code := get(ownerChild.Access); code != http.StatusOK {
		t.Fatalf("member's connector-derived token: %d", code)
	}
}

func TestOAuthExchangeRefusals(t *testing.T) {
	e := newOAuthEnv(t, withRemoteMCP())
	conn := e.connectorTokens(e.user)
	first := e.signIn()
	child := e.tokensFrom(e.exchange(conn.Access))

	expectSubjectInvalid(t, "unknown", e.exchange("twko_"+strings.Repeat("c", 64)))
	expectSubjectInvalid(t, "malformed", e.exchange("twk_abc"))
	expectSubjectInvalid(t, "refresh token", e.exchange(conn.Refresh))
	expectSubjectInvalid(t, "API-resource token", e.exchange(first.Access))
	expectSubjectInvalid(t, "exchanged token", e.exchange(child.Access))

	for name, extra := range map[string][]string{
		"resource": {"resource", testOAuthIssuer + "/mcp"},
		"audience": {"audience", "https://elsewhere.example.com"},
	} {
		if c, _ := oauthError(t, e.exchange(conn.Access, extra...)); c != "invalid_target" {
			t.Fatalf("%s: %s", name, c)
		}
	}
	if c, _ := oauthError(t, e.exchange(conn.Access, "scope", "taskwondo admin")); c != "invalid_scope" {
		t.Fatalf("wider scope: %s", c)
	}
	// A scope that is present but empty after trimming asks for nothing.
	for _, empty := range []string{"", " ", "\t \t"} {
		if c, _ := oauthError(t, e.exchange(conn.Access, "scope", empty)); c != "invalid_scope" {
			t.Fatalf("empty scope %q: %s", empty, c)
		}
	}
	for name, extra := range map[string][]string{
		"actor token":          {"actor_token", conn.Access},
		"actor token type":     {"actor_token_type", model.OAuthTokenTypeAccessToken},
		"subject type":         {"subject_token_type", "urn:ietf:params:oauth:token-type:jwt"},
		"requested token type": {"requested_token_type", "urn:ietf:params:oauth:token-type:refresh_token"},
	} {
		c, d := oauthError(t, e.exchange(conn.Access, extra...))
		if c != "invalid_request" || d == service.SubjectTokenInvalid {
			t.Fatalf("%s: %s %q", name, c, d)
		}
	}

	// Inactive user.
	e.user.IsActive = false
	expectSubjectInvalid(t, "inactive user", e.exchange(conn.Access))
	e.user.IsActive = true

	// Expired subject.
	e.advance(time.Hour)
	expectSubjectInvalid(t, "expired", e.exchange(conn.Access))

	// With remote MCP off the grant type is unknown.
	off := newOAuthEnv(t)
	w := off.postForm("/api/v1/oauth/token", url.Values{"grant_type": {model.OAuthGrantTokenExchange}, "client_id": {model.OAuthClientMCP}})
	if c, _ := oauthError(t, w); c != "unsupported_grant_type" {
		t.Fatalf("exchange with remote off: %s", c)
	}
}

// Every revocation path reaches the exchanged child on its next request.
func TestOAuthChildDiesWithEachRevocationPath(t *testing.T) {
	paths := map[string]func(e *oauthEnv, conn tokens){
		"RFC 7009 access revoke": func(e *oauthEnv, conn tokens) {
			e.postForm("/api/v1/oauth/revoke", url.Values{"token": {conn.Access}})
		},
		"refresh revoke (session)": func(e *oauthEnv, conn tokens) {
			e.postForm("/api/v1/oauth/revoke", url.Values{"token": {conn.Refresh}})
		},
		"sign out in Connected apps": func(e *oauthEnv, conn tokens) {
			g := decodeMap(e.t, e.do(http.MethodGet, "/api/v1/oauth/grants", nil, bearer(e.jwt)))["data"].([]any)[0].(map[string]any)
			sid := g["sessions"].([]any)[0].(map[string]any)["id"].(string)
			e.do(http.MethodDelete, "/api/v1/oauth/grants/"+g["id"].(string)+"/sessions/"+sid, nil, bearer(e.jwt))
		},
		"revoke grant": func(e *oauthEnv, conn tokens) {
			e.do(http.MethodDelete, "/api/v1/oauth/grants/"+e.onlyGrantID(), nil, bearer(e.jwt))
		},
		"password change": func(e *oauthEnv, conn tokens) {
			e.postJSON("/api/v1/auth/change-password", map[string]string{"new_password": "a-new-password"}, bearer(e.jwt))
		},
	}
	for name, revoke := range paths {
		t.Run(name, func(t *testing.T) {
			e := newOAuthEnv(t, withRemoteMCP())
			conn := e.connectorTokens(e.user)
			child := e.tokensFrom(e.exchange(conn.Access))
			if e.me(child.Access).Code != 200 {
				t.Fatal("child refused before revocation")
			}
			revoke(e, conn)
			if w := e.me(child.Access); w.Code != 401 {
				t.Fatalf("child survives: %d", w.Code)
			}
			expectSubjectInvalid(t, "exchange after revocation", e.exchange(conn.Access))
		})
	}
}

func TestOAuthExchangeBudgets(t *testing.T) {
	e := newOAuthEnv(t, withRemoteMCP(), withBudgets(1, 2, 1, 2))
	conn := e.connectorTokens(e.user)
	other := e.connectorTokens(e.addUser("bob@example.com"))

	// Refused subjects are never charged and never 429.
	for i := 0; i < 10; i++ {
		expectSubjectInvalid(t, "flood", e.exchange("twko_"+strings.Repeat("d", 64)))
	}
	// Per-grant success budget: burst 2.
	e.tokensFrom(e.exchange(conn.Access))
	e.tokensFrom(e.exchange(conn.Access))
	w := e.exchange(conn.Access)
	if c, _ := oauthError(t, w); w.Code != 429 || c != "temporarily_unavailable" || w.Header().Get("Retry-After") == "" {
		t.Fatalf("per-grant budget: %d %s", w.Code, w.Body.String())
	}
	// Another grant has its own budget.
	e.tokensFrom(e.exchange(other.Access))

	// Failure budget: burst 2 of other refusals, then 429.
	for i := 0; i < 2; i++ {
		if c, _ := oauthError(t, e.exchange(other.Access, "scope", "admin")); c != "invalid_scope" {
			t.Fatalf("failure %d: %s", i, c)
		}
	}
	w = e.exchange(other.Access, "scope", "admin")
	if c, _ := oauthError(t, w); w.Code != 429 || c != "temporarily_unavailable" {
		t.Fatalf("failure budget: %d %s", w.Code, w.Body.String())
	}
	// A refused subject is still answered as such while the failure budget is spent.
	expectSubjectInvalid(t, "subject during spent failure budget", e.exchange("twko_"+strings.Repeat("d", 64)))
}

// --- keys cannot become browser sessions ---

func TestRefreshAndChangePasswordRequireWebSession(t *testing.T) {
	e := newOAuthEnv(t)
	key := e.apiKey(e.user, "write")
	for _, c := range []struct {
		path string
		body map[string]string
	}{
		{"/api/v1/auth/refresh", map[string]string{}},
		// The env user has no password: the passwordless case that would
		// otherwise let a key set the first password.
		{"/api/v1/auth/change-password", map[string]string{"new_password": "a-new-password"}},
	} {
		w := e.postJSON(c.path, c.body, bearer(key))
		if w.Code != 403 || errorKey(t, w) != "requires_web_session" {
			t.Fatalf("%s with twk_: %d %s", c.path, w.Code, w.Body.String())
		}
	}
	if e.user.PasswordHash != "" {
		t.Fatal("a key set the account's password")
	}
	if w := e.postJSON("/api/v1/auth/refresh", map[string]string{}, bearer(e.jwt)); w.Code != 200 {
		t.Fatalf("refresh with JWT: %d", w.Code)
	}
}

// --- credential resets revoke OAuth access ---

func TestPasswordChangeRevokesOAuth(t *testing.T) {
	e := newOAuthEnv(t)
	tk := e.signIn()
	w := e.postJSON("/api/v1/auth/change-password", map[string]string{"new_password": "a-new-password"}, bearer(e.jwt))
	if w.Code != 200 {
		t.Fatalf("change password: %d %s", w.Code, w.Body.String())
	}
	if e.me(tk.Access).Code != 401 {
		t.Fatal("password change left an OAuth session alive")
	}
	if c, _ := oauthError(t, e.refresh(tk.Refresh)); c != "invalid_grant" {
		t.Fatalf("refresh after password change: %s", c)
	}
}

func TestPasswordChangeFailsClosedWhenRevocationFails(t *testing.T) {
	e := newOAuthEnv(t)
	e.repo.fail = errors.New("db down")
	w := e.postJSON("/api/v1/auth/change-password", map[string]string{"new_password": "a-new-password"}, bearer(e.jwt))
	if w.Code != 500 {
		t.Fatalf("change password with revocation failing: %d", w.Code)
	}
	if e.user.PasswordHash != "" {
		t.Fatal("password changed although OAuth revocation failed")
	}
}

func TestPasswordResetRevokesOAuth(t *testing.T) {
	e := newOAuthEnv(t)
	tk := e.signIn()
	resets := newHandlerMockPasswordResetRepo()
	e.authSvc.SetPasswordReset(resets)
	raw := "reset-token-raw-value"
	sum := sha256.Sum256([]byte(raw))
	_ = resets.Create(context.Background(), &model.PasswordResetToken{
		ID: uuid.New(), Email: e.user.Email, TokenHash: hex.EncodeToString(sum[:]), ExpiresAt: time.Now().Add(time.Hour),
	})
	authH := NewAuthHandler(e.authSvc, nil, nil, nil, testOAuthIssuer)
	body, _ := json.Marshal(map[string]string{"token": raw, "password": "a-new-password"})
	w := httptest.NewRecorder()
	authH.ResetPassword(w, httptest.NewRequest(http.MethodPost, "/api/v1/auth/reset-password", bytes.NewReader(body)))
	if w.Code != 200 {
		t.Fatalf("reset: %d %s", w.Code, w.Body.String())
	}
	if e.me(tk.Access).Code != 401 {
		t.Fatal("password reset left an OAuth session alive")
	}
}

type recordingRevoker struct {
	users []uuid.UUID
	err   error
}

func (r *recordingRevoker) RevokeAllForUser(_ context.Context, id uuid.UUID) error {
	r.users = append(r.users, id)
	return r.err
}

func TestAdminPasswordResetRevokesOAuth(t *testing.T) {
	h, userRepo, _, _ := adminTestSetup(t)
	rev := &recordingRevoker{}
	h.admin.SetOAuthRevoker(rev)
	user := addTestUser(userRepo, model.RoleUser, true)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/users/"+user.ID.String()+"/reset-password", nil)
	req = req.WithContext(withChiParam(adminCtx(uuid.New()), "userId", user.ID.String()))
	w := httptest.NewRecorder()
	h.ResetUserPassword(w, req)
	if w.Code != 200 || len(rev.users) != 1 || rev.users[0] != user.ID {
		t.Fatalf("admin reset: %d revoked=%v", w.Code, rev.users)
	}

	rev.err = errors.New("db down")
	before := userRepo.byID[user.ID].PasswordHash
	w = httptest.NewRecorder()
	h.ResetUserPassword(w, req)
	if w.Code != 500 || userRepo.byID[user.ID].PasswordHash != before {
		t.Fatalf("admin reset with revocation failing: %d", w.Code)
	}
}

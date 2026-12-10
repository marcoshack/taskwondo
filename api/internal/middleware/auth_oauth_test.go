package middleware

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/marcoshack/taskwondo/internal/model"
)

type stubOAuth struct {
	info *model.AuthInfo
	err  error
	seen []string
}

func (s *stubOAuth) ValidateOAuthAccessToken(_ context.Context, tok string) (*model.AuthInfo, error) {
	s.seen = append(s.seen, tok)
	return s.info, s.err
}

const metaURL = "https://taskwondo.example.com/.well-known/oauth-protected-resource/api"

func runAuth(t *testing.T, opts AuthOptions, a Authenticator, method, path, token string) *httptest.ResponseRecorder {
	t.Helper()
	h := AuthWith(a, opts)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	req := httptest.NewRequest(method, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestAuthDispatchOrder(t *testing.T) {
	oauth := &stubOAuth{info: &model.AuthInfo{KeyType: model.KeyTypeOAuth, ClientID: "taskwondo-mcp", Permissions: []string{"write"}}}
	a := &mockAuthenticator{
		jwtInfo:    &model.AuthInfo{},
		apiKeyInfo: &model.AuthInfo{KeyType: model.KeyTypeUser},
		sysKeyInfo: &model.AuthInfo{KeyType: model.KeyTypeSystem, Permissions: []string{"metrics:r"}},
	}
	opts := AuthOptions{OAuth: oauth, ResourceMetadataURL: metaURL}

	// twkor_ is refused before anything looks it up.
	w := runAuth(t, opts, a, "GET", "/api/v1/users", "twkor_"+strings.Repeat("a", 64))
	if w.Code != 401 || len(oauth.seen) != 0 {
		t.Fatalf("twkor_: %d, oauth lookups %d", w.Code, len(oauth.seen))
	}
	if got := w.Header().Get("WWW-Authenticate"); got != `Bearer resource_metadata="`+metaURL+`", error="invalid_token"` {
		t.Fatalf("challenge %q", got)
	}
	if w := runAuth(t, opts, a, "GET", "/api/v1/users", "twko_x"); w.Code != 200 || len(oauth.seen) != 1 {
		t.Fatalf("twko_: %d", w.Code)
	}
	if w := runAuth(t, opts, a, "GET", "/metrics", "twks_x"); w.Code != 200 {
		t.Fatalf("twks_: %d", w.Code)
	}
	if w := runAuth(t, opts, a, "GET", "/api/v1/users", "twk_x"); w.Code != 200 || len(oauth.seen) != 1 {
		t.Fatalf("twk_: %d", w.Code)
	}
	// Without an OAuth validator, twko_ is a 401 with the bare challenge.
	w = runAuth(t, AuthOptions{}, a, "GET", "/api/v1/users", "twko_x")
	if w.Code != 401 || w.Header().Get("WWW-Authenticate") != `Bearer error="invalid_token"` {
		t.Fatalf("twko_ without validator: %d %q", w.Code, w.Header().Get("WWW-Authenticate"))
	}
	if w := runAuth(t, AuthOptions{}, a, "GET", "/api/v1/users", ""); w.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Fatalf("bare challenge %q", w.Header().Get("WWW-Authenticate"))
	}
}

func TestAuthOAuthErrors(t *testing.T) {
	a := &mockAuthenticator{}
	w := runAuth(t, AuthOptions{OAuth: &stubOAuth{err: model.ErrOAuthWrongResource}, ResourceMetadataURL: metaURL}, a, "GET", "/x", "twko_x")
	if w.Code != 401 || !strings.HasSuffix(w.Header().Get("WWW-Authenticate"), `error="invalid_token", error_description="token not issued for this resource"`) {
		t.Fatalf("audience: %d %q", w.Code, w.Header().Get("WWW-Authenticate"))
	}
	w = runAuth(t, AuthOptions{OAuth: &stubOAuth{err: model.ErrUnauthorized}}, a, "GET", "/x", "twko_x")
	if w.Code != 401 {
		t.Fatalf("unauthorized: %d", w.Code)
	}
	w = runAuth(t, AuthOptions{OAuth: &stubOAuth{err: errors.New("db down")}, ResourceMetadataURL: metaURL}, a, "GET", "/x", "twko_x")
	var body map[string]map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if w.Code != 503 || w.Header().Get("Retry-After") != "5" || body["error"]["code"] != "SERVICE_UNAVAILABLE" || w.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("storage error: %d %v %s", w.Code, w.Header(), w.Body.String())
	}
	// An OAuth principal without write cannot write (defensive: tokens carry write today).
	w = runAuth(t, AuthOptions{OAuth: &stubOAuth{info: &model.AuthInfo{KeyType: model.KeyTypeOAuth, Permissions: []string{"read"}}}}, a, "POST", "/api/v1/x", "twko_x")
	if w.Code != 403 {
		t.Fatalf("read-only principal write: %d", w.Code)
	}
}

func TestOAuthRouteBarred(t *testing.T) {
	barred := []struct{ method, path, raw string }{
		{"POST", "/api/v1/user/api-keys", ""},
		{"PATCH", "/api/v1/user/api-keys/1", ""},
		{"DELETE", "/api/v1/user/api-keys/1", ""},
		{"POST", "/api/v1/auth/change-password", ""},
		{"POST", "/api/v1/auth/refresh", ""},
		{"GET", "/api/v1/oauth/authorize/client", ""},
		{"POST", "/api/v1/oauth/authorize", ""},
		{"DELETE", "/api/v1/oauth/grants/1", ""},
		{"DELETE", "/api/v1/oauth/grants/1/sessions/2", ""},
		{"DELETE", "/api/v1/user/connected-accounts/1", ""},
		{"GET", "/api/v1/admin", ""},
		{"GET", "/api/v1/admin/users", ""},
		{"PUT", "/api/v1/admin/settings/x", ""},
		{"GET", "/metrics", ""},
		{"GET", "/api/v1//admin/users", ""},
		{"GET", "/api/v1/./admin/users", ""},
		{"GET", "/api/v1/x/../admin/users", ""},
		{"GET", "/API/V1/ADMIN/users", ""},
		{"POST", "/api/v1/user/api-keys/", ""},
		{"GET", "/api/v1/admin/users", "/api/v1/%61dmin/users"},
		{"GET", "/api/v1/x", "/api/v1/%zz"},
		{"post", "/api/v1/user/api-keys", ""},
	}
	for _, b := range barred {
		if !OAuthRouteBarred(b.method, b.path, b.raw) {
			t.Errorf("%s %s (%s) not barred", b.method, b.path, b.raw)
		}
	}
	allowed := []struct{ method, path string }{
		{"GET", "/api/v1/user/api-keys"},
		{"GET", "/api/v1/oauth/grants"},
		{"GET", "/api/v1/user/connected-accounts"},
		{"GET", "/api/v1/auth/me"},
		{"POST", "/api/v1/auth/logout"},
		{"GET", "/api/v1/administrators/projects"},
		{"POST", "/api/v1/acme/projects/TF/items"},
		{"GET", "/api/v1/metrics"},
	}
	for _, a := range allowed {
		if OAuthRouteBarred(a.method, a.path, "") {
			t.Errorf("%s %s barred", a.method, a.path)
		}
	}
}

func TestAuthRecordsOAuthPrincipalInRequestLog(t *testing.T) {
	var buf bytes.Buffer
	logger := zerolog.New(&buf)
	oauth := &stubOAuth{info: &model.AuthInfo{KeyType: model.KeyTypeOAuth, ClientID: "tc_abc", Actor: "taskwondo-mcp-remote", Permissions: []string{"write"}}}
	h := Logging(logger)(AuthWith(&mockAuthenticator{}, AuthOptions{OAuth: oauth})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})))
	req := httptest.NewRequest("GET", "/api/v1/users?secret=twko_should_not_log", nil)
	req.Header.Set("Authorization", "Bearer twko_"+strings.Repeat("b", 64))
	h.ServeHTTP(httptest.NewRecorder(), req)
	line := buf.String()
	if !strings.Contains(line, `"client_id":"tc_abc"`) || !strings.Contains(line, `"actor":"taskwondo-mcp-remote"`) {
		t.Fatalf("log line %s", line)
	}
	if strings.Contains(line, "twko_") {
		t.Fatalf("token or query in log line: %s", line)
	}
	buf.Reset()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/v1/users", nil))
	if strings.Contains(buf.String(), "client_id") {
		t.Fatalf("client_id on an unauthenticated request: %s", buf.String())
	}
}

func TestCORSPublicPaths(t *testing.T) {
	h := CORS("https://taskwondo.example.com", OAuthPublicPaths...)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/api/v1/oauth/token", nil))
	if w.Header().Get("Access-Control-Allow-Origin") != "*" || w.Header().Get("Access-Control-Allow-Credentials") != "" ||
		w.Header().Get("Access-Control-Allow-Methods") != "GET, POST, OPTIONS" {
		t.Fatalf("public: %v", w.Header())
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/oauth/grants", nil))
	if w.Header().Get("Access-Control-Allow-Origin") != "https://taskwondo.example.com" || w.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("private: %v", w.Header())
	}
}

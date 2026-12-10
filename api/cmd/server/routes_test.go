package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/rs/zerolog"

	"github.com/marcoshack/taskwondo/internal/middleware"
	"github.com/marcoshack/taskwondo/internal/model"
)

type stubAuthenticator struct{}

func (stubAuthenticator) ValidateJWT(string) (*model.AuthInfo, error) {
	return &model.AuthInfo{}, nil
}

func (stubAuthenticator) ValidateAPIKey(context.Context, string) (*model.AuthInfo, error) {
	return &model.AuthInfo{KeyType: model.KeyTypeUser, Permissions: []string{model.PermissionWrite}}, nil
}

func (stubAuthenticator) ValidateSystemAPIKey(context.Context, string) (*model.AuthInfo, error) {
	return nil, model.ErrUnauthorized
}

func (stubAuthenticator) ValidateOAuthAccessToken(context.Context, string) (*model.AuthInfo, error) {
	return &model.AuthInfo{KeyType: model.KeyTypeOAuth, ClientID: model.OAuthClientMCP, Permissions: []string{model.PermissionWrite}}, nil
}

func passthrough(next http.Handler) http.Handler { return next }

// authMarker records that a request went through the Auth middleware, so the
// walk can tell authenticated routes from public ones.
const authMarkerHeader = "X-Test-Authenticated"

func testRouter() *chi.Mux {
	a := stubAuthenticator{}
	auth := middleware.AuthWith(a, middleware.AuthOptions{OAuth: a, ResourceMetadataURL: "https://taskwondo.example.com/.well-known/oauth-protected-resource/api"})
	marked := func(next http.Handler) http.Handler {
		return auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(authMarkerHeader, "1")
			next.ServeHTTP(w, r)
		}))
	}
	return newRouter(routerDeps{
		logger:            zerolog.Nop(),
		corsOrigin:        "https://taskwondo.example.com",
		authMW:            marked,
		authLimiter:       passthrough,
		oauthLimiter:      passthrough,
		registerLimiter:   passthrough,
		namespaceMW:       passthrough,
		excludeCustomerMW: passthrough,
		metricsHandler:    http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
	})
}

// routeClass is the reviewed classification of every route the API serves.
// public: no Auth middleware. oauth: authenticated and reachable with an
// OAuth token. barred: authenticated and refused to OAuth tokens
// (docs/specs/oauth.md, "What an OAuth token may do"). A new route fails
// TestEveryRouteIsClassified until it is added here, deliberately: each
// entry is an exact method and pattern, so a new route under an existing
// prefix is not classified by accident either.
var routeClass = map[string]string{
	"GET /healthz": "public",
	"GET /readyz":  "public",
	"GET /metrics": "barred",
	"GET /.well-known/oauth-authorization-server":   "public",
	"GET /.well-known/oauth-protected-resource/api": "public",
	"POST /api/v1/auth/login":                       "public",
	"POST /api/v1/auth/register":                    "public",
	"POST /api/v1/auth/verify-email":                "public",
	"POST /api/v1/auth/forgot-password":             "public",
	"POST /api/v1/auth/reset-password":              "public",
	"GET /api/v1/auth/providers":                    "public",
	"GET /api/v1/auth/{provider}":                   "public",
	"POST /api/v1/auth/{provider}/callback":         "public",
	"POST /api/v1/oauth/token":                      "public",
	"POST /api/v1/oauth/revoke":                     "public",
	"POST /api/v1/oauth/register":                   "public",
	"GET /api/v1/settings/public":                   "public",
	"GET /api/v1/invites/{code}":                    "public",
	"GET /api/v1/users/{userId}/avatar":             "public",

	"GET /api/v1/oauth/authorize/client":                         "barred",
	"POST /api/v1/oauth/authorize":                               "barred",
	"GET /api/v1/oauth/grants":                                   "oauth", // the handler refuses OAuth tokens itself
	"DELETE /api/v1/oauth/grants/{grantId}":                      "barred",
	"DELETE /api/v1/oauth/grants/{grantId}/sessions/{sessionId}": "barred",

	"POST /api/v1/auth/refresh":         "barred",
	"POST /api/v1/auth/logout":          "oauth",
	"GET /api/v1/auth/me":               "oauth",
	"POST /api/v1/auth/change-password": "barred",

	"PATCH /api/v1/user/profile": "oauth",
	"POST /api/v1/user/avatar":   "oauth",
	"DELETE /api/v1/user/avatar": "oauth",

	"GET /api/v1/user/api-keys":            "oauth",
	"POST /api/v1/user/api-keys":           "barred",
	"PATCH /api/v1/user/api-keys/{keyId}":  "barred",
	"DELETE /api/v1/user/api-keys/{keyId}": "barred",

	"GET /api/v1/user/connected-accounts":                "oauth",
	"DELETE /api/v1/user/connected-accounts/{accountId}": "barred",

	"GET /api/v1/user/preferences/":          "oauth",
	"GET /api/v1/user/preferences/{key}/":    "oauth",
	"PUT /api/v1/user/preferences/{key}/":    "oauth",
	"DELETE /api/v1/user/preferences/{key}/": "oauth",

	"GET /api/v1/user/inbox/":                  "oauth",
	"POST /api/v1/user/inbox/":                 "oauth",
	"GET /api/v1/user/inbox/count":             "oauth",
	"DELETE /api/v1/user/inbox/completed":      "oauth",
	"DELETE /api/v1/user/inbox/{inboxItemId}/": "oauth",
	"PATCH /api/v1/user/inbox/{inboxItemId}/":  "oauth",

	"GET /api/v1/user/watchlist":         "oauth",
	"GET /api/v1/users":                  "oauth",
	"GET /api/v1/users/search":           "oauth",
	"POST /api/v1/invites/{code}/accept": "oauth",
	"GET /api/v1/search":                 "oauth",

	// Instance administration: barred, every method.
	"GET /api/v1/admin/api-keys/":                              "barred",
	"POST /api/v1/admin/api-keys/":                             "barred",
	"DELETE /api/v1/admin/api-keys/{keyId}":                    "barred",
	"PATCH /api/v1/admin/api-keys/{keyId}":                     "barred",
	"GET /api/v1/admin/namespaces":                             "barred",
	"GET /api/v1/admin/projects":                               "barred",
	"GET /api/v1/admin/settings/":                              "barred",
	"GET /api/v1/admin/settings/oauth_config/{provider}/":      "barred",
	"PUT /api/v1/admin/settings/oauth_config/{provider}/":      "barred",
	"GET /api/v1/admin/settings/smtp_config/":                  "barred",
	"PUT /api/v1/admin/settings/smtp_config/":                  "barred",
	"POST /api/v1/admin/settings/smtp_config/test":             "barred",
	"DELETE /api/v1/admin/settings/{key}/":                     "barred",
	"GET /api/v1/admin/settings/{key}/":                        "barred",
	"PUT /api/v1/admin/settings/{key}/":                        "barred",
	"GET /api/v1/admin/stats":                                  "barred",
	"GET /api/v1/admin/users/":                                 "barred",
	"POST /api/v1/admin/users/":                                "barred",
	"PATCH /api/v1/admin/users/{userId}/":                      "barred",
	"GET /api/v1/admin/users/{userId}/projects/":               "barred",
	"POST /api/v1/admin/users/{userId}/projects/":              "barred",
	"DELETE /api/v1/admin/users/{userId}/projects/{projectId}": "barred",
	"PATCH /api/v1/admin/users/{userId}/projects/{projectId}":  "barred",
	"POST /api/v1/admin/users/{userId}/reset-password":         "barred",
	"GET /api/v1/admin/workflows/":                             "barred",
	"POST /api/v1/admin/workflows/":                            "barred",
	"GET /api/v1/admin/workflows/statuses":                     "barred",
	"DELETE /api/v1/admin/workflows/{workflowId}/":             "barred",
	"GET /api/v1/admin/workflows/{workflowId}/":                "barred",
	"PATCH /api/v1/admin/workflows/{workflowId}/":              "barred",
	"GET /api/v1/admin/workflows/{workflowId}/transitions":     "barred",

	// Namespaces.
	"GET /api/v1/namespaces/":                                      "oauth",
	"POST /api/v1/namespaces/":                                     "oauth",
	"DELETE /api/v1/namespaces/{slug}/":                            "oauth",
	"GET /api/v1/namespaces/{slug}/":                               "oauth",
	"PATCH /api/v1/namespaces/{slug}/":                             "oauth",
	"GET /api/v1/namespaces/{slug}/invites/":                       "oauth",
	"POST /api/v1/namespaces/{slug}/invites/":                      "oauth",
	"DELETE /api/v1/namespaces/{slug}/invites/{inviteId}":          "oauth",
	"GET /api/v1/namespaces/{slug}/members/":                       "oauth",
	"POST /api/v1/namespaces/{slug}/members/":                      "oauth",
	"DELETE /api/v1/namespaces/{slug}/members/{userId}":            "oauth",
	"PUT /api/v1/namespaces/{slug}/members/{userId}":               "oauth",
	"POST /api/v1/namespaces/{slug}/projects/{projectKey}/migrate": "oauth",

	// Projects and everything in them.
	"GET /api/v1/projects":                                                                           "oauth",
	"GET /api/v1/{namespace}/projects/":                                                              "oauth",
	"POST /api/v1/{namespace}/projects/":                                                             "oauth",
	"DELETE /api/v1/{namespace}/projects/{projectKey}/":                                              "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/":                                                 "oauth",
	"PATCH /api/v1/{namespace}/projects/{projectKey}/":                                               "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/escalation-lists/":                                "oauth",
	"POST /api/v1/{namespace}/projects/{projectKey}/escalation-lists/":                               "oauth",
	"DELETE /api/v1/{namespace}/projects/{projectKey}/escalation-lists/mappings/{type}":              "oauth",
	"PUT /api/v1/{namespace}/projects/{projectKey}/escalation-lists/mappings/{type}":                 "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/escalation-lists/mappings":                        "oauth",
	"DELETE /api/v1/{namespace}/projects/{projectKey}/escalation-lists/{listId}/":                    "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/escalation-lists/{listId}/":                       "oauth",
	"PUT /api/v1/{namespace}/projects/{projectKey}/escalation-lists/{listId}/":                       "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/invites/":                                         "oauth",
	"POST /api/v1/{namespace}/projects/{projectKey}/invites/":                                        "oauth",
	"DELETE /api/v1/{namespace}/projects/{projectKey}/invites/{inviteId}":                            "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/items/":                                           "oauth",
	"POST /api/v1/{namespace}/projects/{projectKey}/items/":                                          "oauth",
	"DELETE /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/":                           "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/":                              "oauth",
	"PATCH /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/":                            "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/attachments/":                  "oauth",
	"POST /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/attachments/":                 "oauth",
	"DELETE /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/attachments/{attachmentId}": "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/attachments/{attachmentId}":    "oauth",
	"PATCH /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/attachments/{attachmentId}":  "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/comments/":                     "oauth",
	"POST /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/comments/":                    "oauth",
	"DELETE /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/comments/{commentId}":       "oauth",
	"PATCH /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/comments/{commentId}":        "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/description-revisions/":        "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/description-revisions/{revId}": "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/events":                        "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/relations/":                    "oauth",
	"POST /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/relations/":                   "oauth",
	"DELETE /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/relations/{relationId}":     "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/time-entries/":                 "oauth",
	"POST /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/time-entries/":                "oauth",
	"DELETE /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/time-entries/{timeEntryId}": "oauth",
	"PATCH /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/time-entries/{timeEntryId}":  "oauth",
	"POST /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/watch":                        "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/watchers/":                     "oauth",
	"POST /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/watchers/":                    "oauth",
	"DELETE /api/v1/{namespace}/projects/{projectKey}/items/{itemNumber}/watchers/{userId}":          "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/members/":                                         "oauth",
	"POST /api/v1/{namespace}/projects/{projectKey}/members/":                                        "oauth",
	"DELETE /api/v1/{namespace}/projects/{projectKey}/members/{userId}":                              "oauth",
	"PATCH /api/v1/{namespace}/projects/{projectKey}/members/{userId}":                               "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/milestones/":                                      "oauth",
	"POST /api/v1/{namespace}/projects/{projectKey}/milestones/":                                     "oauth",
	"DELETE /api/v1/{namespace}/projects/{projectKey}/milestones/{milestoneId}/":                     "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/milestones/{milestoneId}/":                        "oauth",
	"PATCH /api/v1/{namespace}/projects/{projectKey}/milestones/{milestoneId}/":                      "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/milestones/{milestoneId}/stats":                   "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/queues/":                                          "oauth",
	"POST /api/v1/{namespace}/projects/{projectKey}/queues/":                                         "oauth",
	"DELETE /api/v1/{namespace}/projects/{projectKey}/queues/{queueId}/":                             "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/queues/{queueId}/":                                "oauth",
	"PATCH /api/v1/{namespace}/projects/{projectKey}/queues/{queueId}/":                              "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/queues/{queueId}/categories/":                     "oauth",
	"POST /api/v1/{namespace}/projects/{projectKey}/queues/{queueId}/categories/":                    "oauth",
	"DELETE /api/v1/{namespace}/projects/{projectKey}/queues/{queueId}/categories/{categoryId}/":     "oauth",
	"PATCH /api/v1/{namespace}/projects/{projectKey}/queues/{queueId}/categories/{categoryId}/":      "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/queues/{queueId}/teams/":                          "oauth",
	"POST /api/v1/{namespace}/projects/{projectKey}/queues/{queueId}/teams/":                         "oauth",
	"DELETE /api/v1/{namespace}/projects/{projectKey}/queues/{queueId}/teams/{teamId}":               "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/saved-searches/":                                  "oauth",
	"POST /api/v1/{namespace}/projects/{projectKey}/saved-searches/":                                 "oauth",
	"DELETE /api/v1/{namespace}/projects/{projectKey}/saved-searches/{searchId}/":                    "oauth",
	"PATCH /api/v1/{namespace}/projects/{projectKey}/saved-searches/{searchId}/":                     "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/sla-targets/":                                     "oauth",
	"PUT /api/v1/{namespace}/projects/{projectKey}/sla-targets/":                                     "oauth",
	"DELETE /api/v1/{namespace}/projects/{projectKey}/sla-targets/{targetId}":                        "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/stats/timeline":                                   "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/teams/":                                           "oauth",
	"POST /api/v1/{namespace}/projects/{projectKey}/teams/":                                          "oauth",
	"DELETE /api/v1/{namespace}/projects/{projectKey}/teams/{teamId}/":                               "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/teams/{teamId}/":                                  "oauth",
	"PATCH /api/v1/{namespace}/projects/{projectKey}/teams/{teamId}/":                                "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/teams/{teamId}/members/":                          "oauth",
	"POST /api/v1/{namespace}/projects/{projectKey}/teams/{teamId}/members/":                         "oauth",
	"DELETE /api/v1/{namespace}/projects/{projectKey}/teams/{teamId}/members/{userId}":               "oauth",
	"DELETE /api/v1/{namespace}/projects/{projectKey}/teams/{teamId}/oncall/":                        "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/teams/{teamId}/oncall/":                           "oauth",
	"PATCH /api/v1/{namespace}/projects/{projectKey}/teams/{teamId}/oncall/":                         "oauth",
	"POST /api/v1/{namespace}/projects/{projectKey}/teams/{teamId}/oncall/":                          "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/teams/{teamId}/oncall/history":                    "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/teams/{teamId}/oncall/overrides/":                 "oauth",
	"POST /api/v1/{namespace}/projects/{projectKey}/teams/{teamId}/oncall/overrides/":                "oauth",
	"DELETE /api/v1/{namespace}/projects/{projectKey}/teams/{teamId}/oncall/overrides/{overrideId}/": "oauth",
	"PATCH /api/v1/{namespace}/projects/{projectKey}/teams/{teamId}/oncall/overrides/{overrideId}/":  "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/type-workflows/":                                  "oauth",
	"PUT /api/v1/{namespace}/projects/{projectKey}/type-workflows/{type}":                            "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/user-settings/":                                   "oauth",
	"DELETE /api/v1/{namespace}/projects/{projectKey}/user-settings/{key}/":                          "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/user-settings/{key}/":                             "oauth",
	"PUT /api/v1/{namespace}/projects/{projectKey}/user-settings/{key}/":                             "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/workflows/":                                       "oauth",
	"POST /api/v1/{namespace}/projects/{projectKey}/workflows/":                                      "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/workflows/statuses":                               "oauth",
	"DELETE /api/v1/{namespace}/projects/{projectKey}/workflows/{workflowId}/":                       "oauth",
	"GET /api/v1/{namespace}/projects/{projectKey}/workflows/{workflowId}/":                          "oauth",
	"PATCH /api/v1/{namespace}/projects/{projectKey}/workflows/{workflowId}/":                        "oauth",

	// Customer portal.
	"GET /api/v1/portal/{namespace}/projects/{projectKey}/queues":                                             "oauth",
	"GET /api/v1/portal/{namespace}/projects/{projectKey}/tickets/":                                           "oauth",
	"POST /api/v1/portal/{namespace}/projects/{projectKey}/tickets/":                                          "oauth",
	"GET /api/v1/portal/{namespace}/projects/{projectKey}/tickets/{itemNumber}/":                              "oauth",
	"PATCH /api/v1/portal/{namespace}/projects/{projectKey}/tickets/{itemNumber}/":                            "oauth",
	"GET /api/v1/portal/{namespace}/projects/{projectKey}/tickets/{itemNumber}/attachments/":                  "oauth",
	"POST /api/v1/portal/{namespace}/projects/{projectKey}/tickets/{itemNumber}/attachments/":                 "oauth",
	"DELETE /api/v1/portal/{namespace}/projects/{projectKey}/tickets/{itemNumber}/attachments/{attachmentId}": "oauth",
	"GET /api/v1/portal/{namespace}/projects/{projectKey}/tickets/{itemNumber}/attachments/{attachmentId}":    "oauth",
	"PATCH /api/v1/portal/{namespace}/projects/{projectKey}/tickets/{itemNumber}/attachments/{attachmentId}":  "oauth",
	"GET /api/v1/portal/{namespace}/projects/{projectKey}/tickets/{itemNumber}/comments":                      "oauth",
	"POST /api/v1/portal/{namespace}/projects/{projectKey}/tickets/{itemNumber}/comments":                     "oauth",
	"GET /api/v1/portal/{namespace}/projects/{projectKey}/tickets/{itemNumber}/events":                        "oauth",
}

type walkedRoute struct{ method, pattern string }

func walkRoutes(t *testing.T, r *chi.Mux) []walkedRoute {
	t.Helper()
	var out []walkedRoute
	err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		out = append(out, walkedRoute{method, strings.ReplaceAll(route, "/*/", "/")})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].pattern+out[i].method < out[j].pattern+out[j].method })
	return out
}

var paramRe = regexp.MustCompile(`\{[^}]+\}`)

func concrete(pattern string) string {
	return paramRe.ReplaceAllString(pattern, "x1")
}

func send(r http.Handler, method, path, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func barredResponse(w *httptest.ResponseRecorder) bool {
	if w.Code != http.StatusForbidden {
		return false
	}
	var body struct {
		Error struct {
			Key string `json:"error_key"`
		} `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return body.Error.Key == "oauth_route_barred"
}

func TestEveryRouteIsClassified(t *testing.T) {
	r := testRouter()
	routes := walkRoutes(t, r)
	if len(routes) < 100 {
		t.Fatalf("walked only %d routes", len(routes))
	}
	seen := map[string]bool{}
	for _, rt := range routes {
		key := rt.method + " " + rt.pattern
		seen[key] = true
		class, ok := routeClass[key]
		if !ok {
			t.Errorf("route %s is not classified: add it to routeClass as public, oauth or barred", key)
			continue
		}
		path := concrete(rt.pattern)
		oauth := send(r, rt.method, path, "twko_"+strings.Repeat("a", 64))
		authenticated := oauth.Header().Get(authMarkerHeader) == "1" || barredResponse(oauth) || oauth.Code == http.StatusUnauthorized
		switch class {
		case "public":
			if authenticated {
				t.Errorf("%s classified public but goes through Auth", key)
			}
		case "barred":
			if !barredResponse(oauth) {
				t.Errorf("%s classified barred but an OAuth token got %d %s", key, oauth.Code, oauth.Body.String())
			}
			// A write user key is not stopped by the bar.
			if key != "GET /metrics" && barredResponse(send(r, rt.method, path, "twk_key")) {
				t.Errorf("%s bars a twk_ key", key)
			}
		case "oauth":
			if barredResponse(oauth) {
				t.Errorf("%s classified oauth-reachable but is barred", key)
			}
			if oauth.Header().Get(authMarkerHeader) != "1" {
				t.Errorf("%s classified oauth-reachable but did not pass Auth (%d)", key, oauth.Code)
			}
		}
	}
	for key := range routeClass {
		if !seen[key] {
			t.Errorf("routeClass lists %s, which the router no longer serves", key)
		}
	}
}

// Path variants of barred routes are refused or not routed, never served.
func TestBarredPathVariantsNeverServed(t *testing.T) {
	r := testRouter()
	tok := "twko_" + strings.Repeat("a", 64)
	for _, v := range []struct{ method, path string }{
		{"GET", "/api/v1//admin/users/"},
		{"GET", "/api/v1/admin/users/"},
		{"GET", "/api/v1/%61dmin/users/"},
		{"GET", "/api/v1/admin/%75sers/"},
		{"POST", "/api/v1/user/api-keys/"},
		{"POST", "/api/v1/user//api-keys"},
		{"POST", "/api/v1/user/api%2Dkeys"},
		{"POST", "/api/v1/user/api%2dkeys"},
		{"POST", "/api/v1/auth/refresh/"},
		{"POST", "/api/v1/auth/%72efresh"},
		{"DELETE", "/api/v1/oauth/grants/x1/"},
		{"GET", "/metrics/"},
		{"GET", "//metrics"},
	} {
		w := send(r, v.method, v.path, tok)
		if w.Header().Get(authMarkerHeader) == "1" {
			t.Errorf("%s %s served to an OAuth token: %d", v.method, v.path, w.Code)
		}
		if !barredResponse(w) && w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s: %d %s", v.method, v.path, w.Code, w.Body.String())
		}
	}
}

func TestOAuthLimiter(t *testing.T) {
	ips := middleware.NewClientIPResolver(nil, 1)
	verified := func(h string) bool { return h == "Basic good" }
	lim := newOAuthLimiter(1, 2, ips, verified)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	do := func(remote, auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/v1/oauth/token", nil)
		req.RemoteAddr = remote
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		lim.ServeHTTP(w, req)
		return w
	}
	for i := 0; i < 2; i++ {
		if w := do("198.51.100.1:1", ""); w.Code != 200 {
			t.Fatalf("burst %d: %d", i, w.Code)
		}
	}
	w := do("198.51.100.1:1", "")
	if w.Code != 429 || w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), `"temporarily_unavailable"`) {
		t.Fatalf("over the limit: %d %s", w.Code, w.Body.String())
	}
	// A failing Basic header is charged; a verified one is not.
	if w := do("198.51.100.1:1", "Basic bad"); w.Code != 429 {
		t.Fatalf("unverified basic skipped the limiter: %d", w.Code)
	}
	for i := 0; i < 5; i++ {
		if w := do("198.51.100.1:1", "Basic good"); w.Code != 200 {
			t.Fatalf("verified basic charged: %d", w.Code)
		}
	}
	// IPv6 clients share their /64.
	if do("[2001:db8::1]:1", "").Code != 200 || do("[2001:db8::2]:1", "").Code != 200 || do("[2001:db8::3]:1", "").Code != 429 {
		t.Fatal("IPv6 /64 not shared")
	}
	// The register limiter has no skip.
	reg := newOAuthLimiter(1, 1, ips, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	req := httptest.NewRequest("POST", "/api/v1/oauth/register", nil)
	req.Header.Set("Authorization", "Basic good")
	rec := httptest.NewRecorder()
	reg.ServeHTTP(rec, req)
	rec = httptest.NewRecorder()
	reg.ServeHTTP(rec, req)
	if rec.Code != 429 {
		t.Fatalf("register limiter: %d", rec.Code)
	}
}

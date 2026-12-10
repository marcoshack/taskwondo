package handler

import (
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/marcoshack/taskwondo/internal/model"
	"github.com/marcoshack/taskwondo/internal/oauthurl"
	"github.com/marcoshack/taskwondo/internal/service"
)

// OAuthServerHandler serves the OAuth authorization server's routes: the
// metadata documents, the consent routes the web app calls, the protocol
// routes (token, revoke, register) and Connected apps.
type OAuthServerHandler struct {
	svc      *service.OAuthServerService
	clientIP func(*http.Request) string
}

// NewOAuthServerHandler creates the handler. clientIP resolves the caller's
// address as the OAuth limiter keys it (an IPv6 client as its /64): it is
// recorded on dynamic registrations and caps them per address.
func NewOAuthServerHandler(svc *service.OAuthServerService, clientIP func(*http.Request) string) *OAuthServerHandler {
	return &OAuthServerHandler{svc: svc, clientIP: clientIP}
}

func noStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
}

func writeOAuthJSON(w http.ResponseWriter, status int, v any) {
	noStore(w)
	writeJSON(w, status, v)
}

// writeOAuthProtocolError writes an RFC 6749 section 5.2 error. A storage
// failure is a retryable 503, never an error a client reads as "signed out".
func writeOAuthProtocolError(w http.ResponseWriter, r *http.Request, err error) {
	var oe *service.OAuthError
	if errors.As(err, &oe) {
		if oe.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(oe.RetryAfter))
		}
		if oe.BasicChallenge {
			w.Header().Set("WWW-Authenticate", `Basic realm="taskwondo"`)
		}
		body := map[string]string{"error": oe.Code}
		if oe.Description != "" {
			body["error_description"] = oe.Description
		}
		writeOAuthJSON(w, oe.Status, body)
		return
	}
	log.Ctx(r.Context()).Error().Err(err).Msg("oauth protocol request failed")
	w.Header().Set("Retry-After", "5")
	writeOAuthJSON(w, http.StatusServiceUnavailable, map[string]string{
		"error":             "temporarily_unavailable",
		"error_description": "the server is temporarily unavailable",
	})
}

// --- metadata ---

// Metadata serves the RFC 8414 authorization-server metadata.
func (h *OAuthServerHandler) Metadata(w http.ResponseWriter, r *http.Request) {
	if !h.svc.Enabled() {
		writeError(w, http.StatusNotFound, CodeNotFound, "not found")
		return
	}
	iss := h.svc.Issuer()
	grantTypes := []string{model.OAuthGrantAuthorizationCode, model.OAuthGrantRefreshToken}
	authMethods := []string{"none"}
	doc := map[string]any{
		"issuer":                                         iss,
		"authorization_endpoint":                         iss + "/oauth/authorize",
		"token_endpoint":                                 iss + "/api/v1/oauth/token",
		"revocation_endpoint":                            iss + "/api/v1/oauth/revoke",
		"response_types_supported":                       []string{"code"},
		"code_challenge_methods_supported":               []string{"S256"},
		"revocation_endpoint_auth_methods_supported":     []string{"none"},
		"scopes_supported":                               []string{model.OAuthScope},
		"authorization_response_iss_parameter_supported": true,
	}
	if h.svc.RemoteMCPEnabled() {
		grantTypes = append(grantTypes, model.OAuthGrantTokenExchange)
		authMethods = append(authMethods, "client_secret_basic")
		doc["registration_endpoint"] = iss + "/api/v1/oauth/register"
	}
	doc["grant_types_supported"] = grantTypes
	doc["token_endpoint_auth_methods_supported"] = authMethods
	writeOAuthJSON(w, http.StatusOK, doc)
}

// ProtectedResourceMetadata serves the API resource's RFC 9728 metadata.
func (h *OAuthServerHandler) ProtectedResourceMetadata(w http.ResponseWriter, r *http.Request) {
	if !h.svc.Enabled() {
		writeError(w, http.StatusNotFound, CodeNotFound, "not found")
		return
	}
	writeOAuthJSON(w, http.StatusOK, map[string]any{
		"resource":                 h.svc.APIResource(),
		"authorization_servers":    []string{h.svc.Issuer()},
		"scopes_supported":         []string{model.OAuthScope},
		"bearer_methods_supported": []string{"header"},
		"resource_name":            "Taskwondo API",
	})
}

// --- consent ---

func duplicatedParams(v url.Values) []string {
	var out []string
	for k, vals := range v {
		if len(vals) > 1 {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func authorizeRequestFrom(v url.Values) service.AuthorizeRequest {
	return service.AuthorizeRequest{
		ClientID:            v.Get("client_id"),
		RedirectURI:         v.Get("redirect_uri"),
		ResponseType:        v.Get("response_type"),
		State:               v.Get("state"),
		CodeChallenge:       v.Get("code_challenge"),
		CodeChallengeMethod: v.Get("code_challenge_method"),
		Scope:               v.Get("scope"),
		Resource:            v.Get("resource"),
		Duplicated:          duplicatedParams(v),
	}
}

func writeConsentError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, model.ErrNotFound):
		writeErrorFromService(w, http.StatusNotFound, CodeNotFound, err)
	case errors.Is(err, model.ErrForbidden):
		writeErrorFromService(w, http.StatusForbidden, CodeForbidden, err)
	case errors.Is(err, model.ErrValidation):
		writeErrorFromService(w, http.StatusBadRequest, CodeValidationError, err)
	case errors.Is(err, model.ErrConflict):
		writeErrorFromService(w, http.StatusConflict, CodeConflict, err)
	default:
		log.Ctx(r.Context()).Error().Err(err).Msg("oauth consent request failed")
		writeError(w, http.StatusInternalServerError, CodeInternalError, "internal server error")
	}
}

// AuthorizeClient handles GET /api/v1/oauth/authorize/client: the consent
// page's information, validated without side effects.
func (h *OAuthServerHandler) AuthorizeClient(w http.ResponseWriter, r *http.Request) {
	info := model.AuthInfoFromContext(r.Context())
	check, err := h.svc.AuthorizeInfo(r.Context(), info, authorizeRequestFrom(r.URL.Query()))
	if err != nil {
		writeConsentError(w, r, err)
		return
	}
	noStore(w)
	if check.RedirectError != "" {
		// first_party, loopback and redirect_host let the page decide
		// whether to follow redirect_to by itself (first-party and loopback
		// clients) or to show the error and let the user choose to return
		// to a connector's host (RFC 9700 section 4.11.2).
		writeData(w, http.StatusOK, map[string]any{
			"redirect_error": check.RedirectError,
			"redirect_to":    check.RedirectTo,
			"first_party":    check.Client.FirstParty,
			"loopback":       check.Loopback,
			"redirect_host":  check.RedirectHost,
		})
		return
	}
	writeData(w, http.StatusOK, map[string]any{
		"client_id":     check.Client.ID,
		"client_name":   check.Client.ClientName,
		"first_party":   check.Client.FirstParty,
		"scopes":        strings.Fields(check.Scope),
		"resource":      check.Resource,
		"redirect_host": check.RedirectHost,
		"loopback":      check.Loopback,
	})
}

type authorizeDecisionRequest struct {
	ClientID            string `json:"client_id"`
	RedirectURI         string `json:"redirect_uri"`
	ResponseType        string `json:"response_type"`
	State               string `json:"state"`
	CodeChallenge       string `json:"code_challenge"`
	CodeChallengeMethod string `json:"code_challenge_method"`
	Scope               string `json:"scope"`
	Resource            string `json:"resource"`
	UserID              string `json:"user_id"`
	Decision            string `json:"decision"`
}

// Authorize handles POST /api/v1/oauth/authorize: the user's Allow or Deny.
// The response carries the code in redirect_to; the request logger logs only
// the path, so it never reaches a log line.
func (h *OAuthServerHandler) Authorize(w http.ResponseWriter, r *http.Request) {
	info := model.AuthInfoFromContext(r.Context())
	var req authorizeDecisionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, CodeValidationError, "invalid request body")
		return
	}
	if req.Decision != "allow" && req.Decision != "deny" {
		writeError(w, http.StatusBadRequest, CodeValidationError, "decision must be allow or deny")
		return
	}
	redirectTo, err := h.svc.Authorize(r.Context(), info, service.AuthorizeRequest{
		ClientID:            req.ClientID,
		RedirectURI:         req.RedirectURI,
		ResponseType:        req.ResponseType,
		State:               req.State,
		CodeChallenge:       req.CodeChallenge,
		CodeChallengeMethod: req.CodeChallengeMethod,
		Scope:               req.Scope,
		Resource:            req.Resource,
		UserID:              req.UserID,
	}, req.Decision == "allow")
	if err != nil {
		writeConsentError(w, r, err)
		return
	}
	noStore(w)
	writeData(w, http.StatusOK, map[string]string{"redirect_to": redirectTo})
}

// --- protocol routes ---

func isFormRequest(r *http.Request) bool {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && mt == "application/x-www-form-urlencoded"
}

// Token handles POST /api/v1/oauth/token. Tokens, codes, verifiers and
// secrets are never logged.
func (h *OAuthServerHandler) Token(w http.ResponseWriter, r *http.Request) {
	if !h.svc.Enabled() {
		writeError(w, http.StatusNotFound, CodeNotFound, "not found")
		return
	}
	if !isFormRequest(r) {
		writeOAuthProtocolError(w, r, &service.OAuthError{Status: 400, Code: "invalid_request", Description: "body must be application/x-www-form-urlencoded"})
		return
	}
	if err := r.ParseForm(); err != nil {
		writeOAuthProtocolError(w, r, &service.OAuthError{Status: 400, Code: "invalid_request", Description: "malformed form body"})
		return
	}
	f := r.PostForm
	resp, err := h.svc.Token(r.Context(), service.TokenRequest{
		AuthorizationHeader: r.Header.Get("Authorization"),
		GrantType:           f.Get("grant_type"),
		ClientID:            f.Get("client_id"),
		Code:                f.Get("code"),
		RedirectURI:         f.Get("redirect_uri"),
		CodeVerifier:        f.Get("code_verifier"),
		Resource:            f.Get("resource"),
		RefreshToken:        f.Get("refresh_token"),
		SubjectToken:        f.Get("subject_token"),
		SubjectTokenType:    f.Get("subject_token_type"),
		Audience:            f.Get("audience"),
		Scope:               f.Get("scope"),
		ScopeSet:            f.Has("scope"),
		RequestedTokenType:  f.Get("requested_token_type"),
		ActorToken:          f.Get("actor_token"),
		ActorTokenType:      f.Get("actor_token_type"),
		UserAgent:           r.UserAgent(),
		Duplicated:          duplicatedParams(f),
	})
	if err != nil {
		writeOAuthProtocolError(w, r, err)
		return
	}
	writeOAuthJSON(w, http.StatusOK, resp)
}

// Revoke handles POST /api/v1/oauth/revoke (RFC 7009). It ignores any
// Authorization header and answers 200 whether or not the token existed.
func (h *OAuthServerHandler) Revoke(w http.ResponseWriter, r *http.Request) {
	if !h.svc.Enabled() {
		writeError(w, http.StatusNotFound, CodeNotFound, "not found")
		return
	}
	if !isFormRequest(r) {
		writeOAuthProtocolError(w, r, &service.OAuthError{Status: 400, Code: "invalid_request", Description: "body must be application/x-www-form-urlencoded"})
		return
	}
	if err := r.ParseForm(); err != nil || r.PostForm.Get("token") == "" {
		writeOAuthProtocolError(w, r, &service.OAuthError{Status: 400, Code: "invalid_request", Description: "token is required"})
		return
	}
	if err := h.svc.Revoke(r.Context(), r.PostForm.Get("token"), r.PostForm.Get("client_id")); err != nil {
		writeOAuthProtocolError(w, r, err)
		return
	}
	noStore(w)
	w.WriteHeader(http.StatusOK)
}

type registerRequestBody struct {
	ClientName   *string  `json:"client_name"`
	RedirectURIs []string `json:"redirect_uris"`
}

// Register handles POST /api/v1/oauth/register (RFC 7591), open only while
// remote MCP is on.
func (h *OAuthServerHandler) Register(w http.ResponseWriter, r *http.Request) {
	if !h.svc.RemoteMCPEnabled() {
		writeError(w, http.StatusNotFound, CodeNotFound, "not found")
		return
	}
	var body registerRequestBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeOAuthJSON(w, http.StatusBadRequest, map[string]string{
			"error": "invalid_client_metadata", "error_description": "body is not valid client metadata",
		})
		return
	}
	name := ""
	if body.ClientName != nil {
		name = *body.ClientName
	}
	ip := ""
	if h.clientIP != nil {
		ip = h.clientIP(r)
	}
	client, err := h.svc.Register(r.Context(), service.RegisterRequest{ClientName: name, RedirectURIs: body.RedirectURIs}, ip)
	if err != nil {
		writeOAuthProtocolError(w, r, err)
		return
	}
	writeOAuthJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  client.ID,
		"client_id_issued_at":        client.CreatedAt.Unix(),
		"client_name":                client.ClientName,
		"redirect_uris":              client.RedirectURIs,
		"grant_types":                client.AllowedGrantTypes,
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
}

// --- Connected apps ---

type oauthSessionResponse struct {
	ID         uuid.UUID  `json:"id"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	UserAgent  string     `json:"user_agent"`
}

type oauthGrantResponse struct {
	ID           uuid.UUID              `json:"id"`
	ClientID     string                 `json:"client_id"`
	ClientName   string                 `json:"client_name"`
	FirstParty   bool                   `json:"first_party"`
	RedirectHost string                 `json:"redirect_host"`
	Scope        string                 `json:"scope"`
	CreatedAt    time.Time              `json:"created_at"`
	LastUsedAt   *time.Time             `json:"last_used_at"`
	Sessions     []oauthSessionResponse `json:"sessions"`
}

// redirectHosts lists the distinct hosts of a dynamic client's redirect URIs
// (comma-separated), the part of a connector's identity it cannot fake.
func redirectHosts(c *model.OAuthClient) string {
	if c.FirstParty {
		return ""
	}
	var hosts []string
	for _, raw := range c.RedirectURIs {
		ru, err := oauthurl.ParseRedirectURI(raw)
		if err != nil {
			continue
		}
		dup := false
		for _, h := range hosts {
			if h == ru.Host {
				dup = true
			}
		}
		if !dup {
			hosts = append(hosts, ru.Host)
		}
	}
	return strings.Join(hosts, ", ")
}

func requireWebSession(w http.ResponseWriter, info *model.AuthInfo) bool {
	if info == nil || !info.IsWebSession() {
		writeErrorKeyed(w, http.StatusForbidden, CodeForbidden, "oauth_requires_web_session", "this action requires a web session", nil)
		return false
	}
	return true
}

// ListGrants handles GET /api/v1/oauth/grants (web session or user API key).
func (h *OAuthServerHandler) ListGrants(w http.ResponseWriter, r *http.Request) {
	info := model.AuthInfoFromContext(r.Context())
	if info == nil || (info.KeyType != "" && info.KeyType != model.KeyTypeUser) {
		writeErrorKeyed(w, http.StatusForbidden, CodeForbidden, "oauth_requires_web_session", "this action requires a web session", nil)
		return
	}
	views, err := h.svc.ListGrants(r.Context(), info.UserID)
	if err != nil {
		log.Ctx(r.Context()).Error().Err(err).Msg("failed to list oauth grants")
		writeError(w, http.StatusInternalServerError, CodeInternalError, "internal server error")
		return
	}
	out := make([]oauthGrantResponse, 0, len(views))
	for i := range views {
		v := &views[i]
		g := oauthGrantResponse{
			ID:           v.Grant.ID,
			ClientID:     v.Client.ID,
			ClientName:   v.Client.ClientName,
			FirstParty:   v.Client.FirstParty,
			RedirectHost: redirectHosts(&v.Client),
			Scope:        v.Grant.Scope,
			CreatedAt:    v.Grant.CreatedAt,
			LastUsedAt:   v.Grant.LastUsedAt,
			Sessions:     make([]oauthSessionResponse, 0, len(v.Sessions)),
		}
		for _, s := range v.Sessions {
			g.Sessions = append(g.Sessions, oauthSessionResponse{
				ID: s.ID, CreatedAt: s.CreatedAt, LastUsedAt: s.LastUsedAt, UserAgent: s.UserAgent,
			})
		}
		out = append(out, g)
	}
	writeData(w, http.StatusOK, out)
}

// RevokeGrant handles DELETE /api/v1/oauth/grants/{grantId} (web session only).
func (h *OAuthServerHandler) RevokeGrant(w http.ResponseWriter, r *http.Request) {
	info := model.AuthInfoFromContext(r.Context())
	if !requireWebSession(w, info) {
		return
	}
	grantID, ok := parseUUIDParam(w, r, "grantId", "invalid grant id")
	if !ok {
		return
	}
	if err := h.svc.RevokeGrant(r.Context(), info.UserID, grantID); err != nil {
		writeConsentError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// RevokeSession handles DELETE /api/v1/oauth/grants/{grantId}/sessions/{sessionId}
// (web session only).
func (h *OAuthServerHandler) RevokeSession(w http.ResponseWriter, r *http.Request) {
	info := model.AuthInfoFromContext(r.Context())
	if !requireWebSession(w, info) {
		return
	}
	grantID, ok := parseUUIDParam(w, r, "grantId", "invalid grant id")
	if !ok {
		return
	}
	sessionID, ok := parseUUIDParam(w, r, "sessionId", "invalid session id")
	if !ok {
		return
	}
	if err := h.svc.RevokeSession(r.Context(), info.UserID, grantID, sessionID); err != nil {
		writeConsentError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

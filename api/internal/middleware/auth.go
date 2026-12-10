package middleware

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	pathpkg "path"
	"strings"

	"github.com/marcoshack/taskwondo/internal/model"
)

// Authenticator validates authentication tokens.
type Authenticator interface {
	ValidateJWT(tokenString string) (*model.AuthInfo, error)
	ValidateAPIKey(ctx context.Context, key string) (*model.AuthInfo, error)
	ValidateSystemAPIKey(ctx context.Context, key string) (*model.AuthInfo, error)
}

// OAuthValidator validates twko_ access tokens. It returns
// model.ErrUnauthorized for a token that is not a live API token,
// model.ErrOAuthWrongResource for one bound to another resource, and any other
// error for a storage failure (answered 503, never 401).
type OAuthValidator interface {
	ValidateOAuthAccessToken(ctx context.Context, token string) (*model.AuthInfo, error)
}

// AuthOptions configures the OAuth side of Auth.
type AuthOptions struct {
	// OAuth validates twko_ tokens; nil refuses every one.
	OAuth OAuthValidator
	// ResourceMetadataURL is the API's protected-resource metadata URL,
	// advertised in the WWW-Authenticate challenge. Empty (the authorization
	// server is off) sends a bare Bearer challenge.
	ResourceMetadataURL string
}

// Auth extracts and validates authentication from the Authorization header,
// without OAuth support. See AuthWith.
func Auth(authenticator Authenticator) func(http.Handler) http.Handler {
	return AuthWith(authenticator, AuthOptions{})
}

// AuthWith extracts and validates authentication from the Authorization
// header. Prefixes are dispatched in a fixed order so a later prefix can never
// shadow another: twks_ (system key), twkor_ (an OAuth refresh token, always
// refused as a bearer), twko_ (OAuth access token), twk_ (user key), then JWT.
// Every 401 carries a WWW-Authenticate challenge; OAuth tokens are refused on
// the routes OAuthRouteBarred lists.
func AuthWith(authenticator Authenticator, opts AuthOptions) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authHeader := r.Header.Get("Authorization")
			if authHeader == "" {
				writeUnauthorized(w, opts, false, "", "missing authorization header")
				return
			}

			if !strings.HasPrefix(authHeader, "Bearer ") {
				writeUnauthorized(w, opts, false, "", "invalid authorization header format")
				return
			}

			token := strings.TrimPrefix(authHeader, "Bearer ")
			if token == "" {
				writeUnauthorized(w, opts, false, "", "missing token")
				return
			}

			var authInfo *model.AuthInfo
			var err error

			switch {
			case strings.HasPrefix(token, "twks_"):
				// System API key
				authInfo, err = authenticator.ValidateSystemAPIKey(r.Context(), token)
				if err != nil {
					writeUnauthorized(w, opts, true, "", "invalid or expired token")
					return
				}

				// Check resource-level permission
				resource := resourceFromPath(r.URL.Path)
				if resource == "" {
					writeAuthError(w, http.StatusForbidden, "system key not authorized for this resource")
					return
				}
				if !authInfo.HasResourcePermission(resource, r.Method) {
					writeAuthError(w, http.StatusForbidden, "system key does not have sufficient permissions for this resource")
					return
				}
			case strings.HasPrefix(token, "twkor_"):
				// A refresh token is never a bearer credential.
				writeUnauthorized(w, opts, true, "", "invalid or expired token")
				return
			case strings.HasPrefix(token, "twko_"):
				if opts.OAuth == nil {
					writeUnauthorized(w, opts, true, "", "invalid or expired token")
					return
				}
				authInfo, err = opts.OAuth.ValidateOAuthAccessToken(r.Context(), token)
				switch {
				case errors.Is(err, model.ErrOAuthWrongResource):
					writeUnauthorized(w, opts, true, "token not issued for this resource", "token not issued for this resource")
					return
				case errors.Is(err, model.ErrUnauthorized):
					writeUnauthorized(w, opts, true, "", "invalid or expired token")
					return
				case err != nil:
					writeServiceUnavailable(w)
					return
				}
				recordOAuthPrincipal(r.Context(), authInfo.ClientID, authInfo.Actor)
				if OAuthRouteBarred(r.Method, r.URL.Path, r.URL.RawPath) {
					writeRouteBarred(w)
					return
				}
				if !authInfo.HasPermission(r.Method) {
					writeAuthError(w, http.StatusForbidden, "token does not have sufficient permissions")
					return
				}
			case strings.HasPrefix(token, "twk_"):
				authInfo, err = authenticator.ValidateAPIKey(r.Context(), token)
				if err != nil {
					writeUnauthorized(w, opts, true, "", "invalid or expired token")
					return
				}
				if !authInfo.HasPermission(r.Method) {
					writeAuthError(w, http.StatusForbidden, "api key does not have sufficient permissions")
					return
				}
			default:
				authInfo, err = authenticator.ValidateJWT(token)
				if err != nil {
					writeUnauthorized(w, opts, true, "", "invalid or expired token")
					return
				}
			}

			ctx := model.ContextWithAuthInfo(r.Context(), authInfo)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// OAuthRouteBarred reports whether an OAuth token may not call method on the
// path (docs/specs/oauth.md, "What an OAuth token may do"). It is a deny-list
// on purpose. The decoded path and, when present, the decoded raw path are
// both checked after cleaning (so //, dot segments, a trailing slash or a
// percent-encoded segment cannot slip past); an undecodable raw path is
// refused outright.
func OAuthRouteBarred(method, path, rawPath string) bool {
	candidates := []string{path}
	if rawPath != "" {
		decoded, err := url.PathUnescape(rawPath)
		if err != nil {
			return true
		}
		candidates = append(candidates, decoded, rawPath)
	}
	m := strings.ToUpper(method)
	for _, c := range candidates {
		if barredPath(m, strings.ToLower(pathpkg.Clean("/"+c))) {
			return true
		}
	}
	return false
}

func underPrefix(p, prefix string) bool {
	return p == prefix || strings.HasPrefix(p, prefix+"/")
}

func isRead(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}

func barredPath(method, p string) bool {
	switch {
	case underPrefix(p, "/metrics"):
		return true
	case underPrefix(p, "/api/v1/admin"):
		return true
	case underPrefix(p, "/api/v1/oauth/authorize"):
		return true
	case underPrefix(p, "/api/v1/oauth/grants"):
		return !isRead(method)
	case underPrefix(p, "/api/v1/user/api-keys"):
		return !isRead(method)
	case p == "/api/v1/auth/change-password", p == "/api/v1/auth/refresh":
		return true
	case strings.HasPrefix(p, "/api/v1/user/connected-accounts/"):
		return !isRead(method)
	}
	return false
}

// resourceFromPath maps an API request path to a resource constant for system
// key authorization. Matches are strict on path shape:
//   - /metrics[...]          → ResourceMetrics
//   - /api/v1/{ns}/projects/{key}/items[/...] → ResourceItems
//
// Earlier versions of this function scanned every path segment for the literal
// "items", which would have treated a namespace slug or project key of "items"
// as a work-item route. The explicit index checks below prevent that.
func resourceFromPath(path string) string {
	if strings.HasPrefix(path, "/metrics") {
		return model.ResourceMetrics
	}

	parts := strings.Split(strings.Trim(path, "/"), "/")
	// Expected layout: ["api", "v1", "{ns}", "projects", "{key}", "items", ...]
	if len(parts) >= 6 &&
		parts[0] == "api" && parts[1] == "v1" &&
		parts[3] == "projects" && parts[5] == "items" {
		return model.ResourceItems
	}

	return ""
}

// BearerChallenge builds the WWW-Authenticate value for a 401. With a metadata
// URL it names it (RFC 9728); otherwise it is a bare Bearer challenge, so a
// server with OAuth off never points at a document that would 404.
func BearerChallenge(metadataURL string, bearerPresented bool, description string) string {
	var params []string
	if metadataURL != "" {
		params = append(params, `resource_metadata="`+metadataURL+`"`)
	}
	if bearerPresented {
		params = append(params, `error="invalid_token"`)
		if description != "" {
			params = append(params, `error_description="`+description+`"`)
		}
	}
	if len(params) == 0 {
		return "Bearer"
	}
	return "Bearer " + strings.Join(params, ", ")
}

func writeUnauthorized(w http.ResponseWriter, opts AuthOptions, bearerPresented bool, description, message string) {
	w.Header().Set("WWW-Authenticate", BearerChallenge(opts.ResourceMetadataURL, bearerPresented, description))
	writeAuthError(w, http.StatusUnauthorized, message)
}

func writeServiceUnavailable(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", "5")
	w.WriteHeader(http.StatusServiceUnavailable)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"error": map[string]interface{}{
			"code":    "SERVICE_UNAVAILABLE",
			"message": "authentication is temporarily unavailable, try again shortly",
		},
	})
}

func writeRouteBarred(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"error": map[string]interface{}{
			"code":      "FORBIDDEN",
			"error_key": "oauth_route_barred",
			"message":   "OAuth tokens may not call this route",
		},
	})
}

func writeAuthError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"error": map[string]interface{}{
			"code":    "UNAUTHORIZED",
			"message": message,
		},
	})
}

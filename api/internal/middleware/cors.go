package middleware

import (
	"net/http"
)

// OAuthPublicPaths are the OAuth protocol routes any origin may call, so a
// browser-based MCP client on its own origin can discover the server,
// register, redeem codes and revoke tokens. No cookies are involved there, so
// the wildcard grants nothing a token does not.
var OAuthPublicPaths = []string{
	"/.well-known/oauth-authorization-server",
	"/.well-known/oauth-protected-resource/api",
	"/api/v1/oauth/register",
	"/api/v1/oauth/token",
	"/api/v1/oauth/revoke",
}

// CORS adds CORS headers. Every route answers allowedOrigin (the BASE_URL)
// with credentials, except publicPaths, which answer any origin without
// credentials.
// In production, the frontend is served by Nginx on the same origin,
// so CORS is primarily needed for local development with Vite dev server.
func CORS(allowedOrigin string, publicPaths ...string) func(http.Handler) http.Handler {
	public := make(map[string]bool, len(publicPaths))
	for _, p := range publicPaths {
		public[p] = true
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if public[r.URL.Path] {
				w.Header().Set("Access-Control-Allow-Origin", "*")
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, MCP-Protocol-Version")
				w.Header().Set("Access-Control-Max-Age", "86400")
			} else {
				w.Header().Set("Access-Control-Allow-Origin", allowedOrigin)
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Accept, Authorization, Content-Type, X-Request-ID")
				w.Header().Set("Access-Control-Allow-Credentials", "true")
				w.Header().Set("Access-Control-Max-Age", "86400")
			}

			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

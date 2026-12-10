package main

import (
	"encoding/json"
	"net/http"
	"strings"
)

// bearerFromRequest reads the Authorization header. present is false when the
// header is missing or uses another scheme; token is then empty.
func bearerFromRequest(r *http.Request) (token string, present bool) {
	h := r.Header.Get("Authorization")
	scheme, rest, ok := strings.Cut(h, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	return strings.TrimSpace(rest), true
}

// wellShapedAccessToken accepts exactly twko_ followed by 64 lowercase hex
// characters. A twk_ key, a JWT, a refresh token or a truncated token is
// refused here, without an exchange.
func wellShapedAccessToken(token string) bool {
	return accessTokenShape.MatchString(token)
}

// setCORSHeaders lets browser-based MCP clients on any origin read every
// answer, the 401 challenge and Retry-After included. No cookies are involved,
// so the wildcard grants nothing a token does not.
func setCORSHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Expose-Headers", "WWW-Authenticate, Retry-After")
}

// writePreflight answers a CORS preflight.
func writePreflight(w http.ResponseWriter, methods string) {
	h := w.Header()
	h.Set("Access-Control-Allow-Methods", methods)
	h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, MCP-Protocol-Version, Mcp-Session-Id, Last-Event-ID")
	h.Set("Access-Control-Max-Age", "600")
	w.WriteHeader(http.StatusNoContent)
}

// writeEnvelopeError writes the API's error envelope.
func writeEnvelopeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{"code": code, "message": message},
	})
}

// challenger writes the 401 that sends a connector to the authorization server.
type challenger struct {
	metadataURL string
}

func (c challenger) header(invalidToken bool) string {
	v := `Bearer resource_metadata="` + c.metadataURL + `", scope="taskwondo"`
	if invalidToken {
		v += `, error="invalid_token"`
	}
	return v
}

// unauthorized answers 401 with the challenge. invalidToken adds
// error="invalid_token", for a bearer that was presented and refused.
func (c challenger) unauthorized(w http.ResponseWriter, invalidToken bool) {
	w.Header().Set("WWW-Authenticate", c.header(invalidToken))
	msg := "authentication required"
	if invalidToken {
		msg = "invalid or expired access token"
	}
	writeEnvelopeError(w, http.StatusUnauthorized, "UNAUTHORIZED", msg)
}

// writeUnavailable answers 503: the API could not be reached or refused this
// server, which the connector must not mistake for a dead token.
func writeUnavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	writeEnvelopeError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "the service is temporarily unavailable; try again shortly")
}

func writeRateLimited(w http.ResponseWriter, retryAfter string) {
	w.Header().Set("Retry-After", retryAfter)
	writeEnvelopeError(w, http.StatusTooManyRequests, "RATE_LIMIT_EXCEEDED", "too many requests")
}

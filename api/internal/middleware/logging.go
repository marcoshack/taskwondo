package middleware

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

// responseWriter wraps http.ResponseWriter to capture the status code.
type responseWriter struct {
	http.ResponseWriter
	statusCode int
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.statusCode = code
	rw.ResponseWriter.WriteHeader(code)
}

// requestLogFields is filled by Auth for OAuth principals and read by Logging
// once the request is done. Logging runs outside Auth, so it cannot see the
// principal any other way.
type requestLogFields struct {
	mu       sync.Mutex
	clientID string
	actor    string
}

type logFieldsKey struct{}

// recordOAuthPrincipal records which app (and, for an exchanged token, which
// actor) made the request, for the request log line.
func recordOAuthPrincipal(ctx context.Context, clientID, actor string) {
	if f, ok := ctx.Value(logFieldsKey{}).(*requestLogFields); ok {
		f.mu.Lock()
		f.clientID, f.actor = clientID, actor
		f.mu.Unlock()
	}
}

// Logging logs each HTTP request with method, path, status, and duration.
// It also injects the logger into the request context for downstream use via log.Ctx(ctx).
// Only the path is logged, never the query or a body, so no code or token
// that travels in either reaches a log line.
func Logging(logger zerolog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()

			requestID := GetRequestID(r.Context())
			reqLogger := logger.With().Str("request_id", requestID).Logger()
			fields := &requestLogFields{}
			ctx := context.WithValue(reqLogger.WithContext(r.Context()), logFieldsKey{}, fields)

			wrapped := &responseWriter{ResponseWriter: w, statusCode: http.StatusOK}
			next.ServeHTTP(wrapped, r.WithContext(ctx))

			ev := log.Ctx(ctx).Info().
				Str("method", r.Method).
				Str("path", r.URL.Path).
				Int("status", wrapped.statusCode).
				Int64("duration_ms", time.Since(start).Milliseconds()).
				Str("remote_addr", r.RemoteAddr)
			fields.mu.Lock()
			if fields.clientID != "" {
				ev = ev.Str("client_id", fields.clientID)
			}
			if fields.actor != "" {
				ev = ev.Str("actor", fields.actor)
			}
			fields.mu.Unlock()
			ev.Msg("http request")
		})
	}
}

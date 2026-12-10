package middleware

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

type ipLimiter struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// RateLimitOptions configures RateLimitWith.
type RateLimitOptions struct {
	// Key returns the bucket key of a request (the client IP by default).
	Key func(*http.Request) string
	// Skip, when it returns true, lets the request through uncharged.
	Skip func(*http.Request) bool
	// Reject writes the refusal; retryAfter is in seconds. The default is
	// the API envelope with code RATE_LIMIT_EXCEEDED.
	Reject func(w http.ResponseWriter, retryAfter int)
}

// RateLimit returns middleware that enforces per-IP rate limiting using a token
// bucket algorithm. rps is the sustained rate in requests per second; burst is
// the maximum number of requests allowed in a single burst. ips resolves the
// client address behind trusted proxies (nil trusts no proxy).
func RateLimit(rps rate.Limit, burst int, ips *ClientIPResolver) func(http.Handler) http.Handler {
	return RateLimitWith(rps, burst, RateLimitOptions{Key: ips.IP})
}

// RateLimitWith is RateLimit with a custom key, skip rule and refusal.
func RateLimitWith(rps rate.Limit, burst int, opts RateLimitOptions) func(http.Handler) http.Handler {
	var mu sync.Mutex
	limiters := make(map[string]*ipLimiter)
	if opts.Key == nil {
		var none *ClientIPResolver
		opts.Key = none.IP
	}
	if opts.Reject == nil {
		opts.Reject = writeRateLimitEnvelope
	}

	// Clean up stale entries every 5 minutes.
	go func() {
		for {
			time.Sleep(5 * time.Minute)
			mu.Lock()
			for ip, l := range limiters {
				if time.Since(l.lastSeen) > 10*time.Minute {
					delete(limiters, ip)
				}
			}
			mu.Unlock()
		}
	}()

	getLimiter := func(key string) *rate.Limiter {
		mu.Lock()
		defer mu.Unlock()
		if l, ok := limiters[key]; ok {
			l.lastSeen = time.Now()
			return l.limiter
		}
		l := rate.NewLimiter(rps, burst)
		limiters[key] = &ipLimiter{limiter: l, lastSeen: time.Now()}
		return l
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if opts.Skip != nil && opts.Skip(r) {
				next.ServeHTTP(w, r)
				return
			}
			if !getLimiter(opts.Key(r)).Allow() {
				opts.Reject(w, int(math.Ceil(1/float64(rps))))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func writeRateLimitEnvelope(w http.ResponseWriter, retryAfter int) {
	w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusTooManyRequests)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"error": map[string]interface{}{
			"code":    "RATE_LIMIT_EXCEEDED",
			"message": "too many requests, try again later",
		},
	})
}

// WriteOAuthRateLimited is the OAuth protocol routes' refusal: RFC 6749 has no
// rate-limit error, so the retryable temporarily_unavailable is used.
func WriteOAuthRateLimited(w http.ResponseWriter, retryAfter int) {
	w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.WriteHeader(http.StatusTooManyRequests)
	json.NewEncoder(w).Encode(map[string]string{"error": "temporarily_unavailable"})
}

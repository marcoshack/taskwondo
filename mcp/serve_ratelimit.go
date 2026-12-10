package main

import (
	"fmt"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// rateLimiter is a token bucket per key (a client IP, or a subject hash):
// perMinute tokens a minute, holding at most burst.
type rateLimiter struct {
	mu        sync.Mutex
	perSecond float64
	burst     float64
	buckets   map[string]*rateBucket
	now       func() time.Time
	lastSweep time.Time
}

type rateBucket struct {
	tokens float64
	last   time.Time
}

// maxRateBuckets bounds the limiter's memory; past it, idle buckets are swept
// on every call.
const maxRateBuckets = 100_000

func newRateLimiter(perMinute, burst int) *rateLimiter {
	return &rateLimiter{
		perSecond: float64(perMinute) / 60,
		burst:     float64(burst),
		buckets:   map[string]*rateBucket{},
		now:       time.Now,
	}
}

// allow takes one token from key's bucket. When the bucket is empty it says
// how long until the next token.
func (l *rateLimiter) allow(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.bucketLocked(key)
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	return false, l.waitLocked(b)
}

// check says whether key's bucket holds a token, without taking it.
func (l *rateLimiter) check(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.bucketLocked(key)
	if b.tokens >= 1 {
		return true, 0
	}
	return false, l.waitLocked(b)
}

// charge takes one token from key's bucket if it has one. It is for a request
// that check let through and that turned out to be one the bucket pays for.
func (l *rateLimiter) charge(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if b := l.bucketLocked(key); b.tokens >= 1 {
		b.tokens--
	} else {
		b.tokens = 0
	}
}

// bucketLocked returns key's bucket refilled to now, creating a full one.
func (l *rateLimiter) bucketLocked(key string) *rateBucket {
	now := l.now()
	if now.Sub(l.lastSweep) > time.Minute || len(l.buckets) >= maxRateBuckets {
		l.sweep(now)
	}
	b, ok := l.buckets[key]
	if !ok {
		b = &rateBucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	}
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens = math.Min(l.burst, b.tokens+elapsed*l.perSecond)
	}
	b.last = now
	return b
}

func (l *rateLimiter) waitLocked(b *rateBucket) time.Duration {
	return time.Duration((1 - b.tokens) / l.perSecond * float64(time.Second))
}

// sweep drops the buckets that have refilled completely; they hold no state.
func (l *rateLimiter) sweep(now time.Time) {
	l.lastSweep = now
	for k, b := range l.buckets {
		if b.tokens+now.Sub(b.last).Seconds()*l.perSecond >= l.burst {
			delete(l.buckets, k)
		}
	}
}

// retryAfterSeconds rounds a wait up to whole seconds, at least one.
func retryAfterSeconds(d time.Duration) string {
	s := int(math.Ceil(d.Seconds()))
	if s < 1 {
		s = 1
	}
	return fmt.Sprintf("%d", s)
}

// parseTrustedProxies reads a comma-separated list of CIDRs or single
// addresses.
func parseTrustedProxies(raw string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if p, err := netip.ParsePrefix(part); err == nil {
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(part)
		if err != nil {
			return nil, fmt.Errorf("%q is not a CIDR or an IP address", part)
		}
		a = a.Unmap()
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	return out, nil
}

func isTrusted(a netip.Addr, trusted []netip.Prefix) bool {
	for _, p := range trusted {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// parseForwardedAddr reads one address as proxies write it: bare, or with a
// port, IPv6 in brackets or not.
func parseForwardedAddr(s string) (netip.Addr, bool) {
	s = strings.TrimSpace(s)
	if a, err := netip.ParseAddr(strings.Trim(s, "[]")); err == nil {
		return a.Unmap(), true
	}
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return ap.Addr().Unmap(), true
	}
	return netip.Addr{}, false
}

// clientIP is the address the request came from, counting proxies by hops
// rather than by address: a client on a private network is itself in a
// trusted range, so "skip every trusted entry" would let it name any address
// in X-Forwarded-For.
//
//   - A peer outside the trusted ranges is the client; headers are ignored.
//   - From a trusted peer, X-Forwarded-For is split on commas and the entry
//     hops positions from the right is the client (hops=1: the rightmost, the
//     address the nearest proxy saw). With fewer entries the leftmost is
//     used; an unparseable chosen entry falls back to the peer.
//   - From a trusted peer without X-Forwarded-For, X-Real-IP if it parses,
//     else the peer.
func clientIP(r *http.Request, trusted []netip.Prefix, hops int) netip.Addr {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, ok := parseForwardedAddr(host)
	if !ok || !isTrusted(peer, trusted) {
		return peer
	}
	if hops < 1 {
		hops = 1
	}

	var entries []string
	for _, v := range r.Header.Values("X-Forwarded-For") {
		for _, e := range strings.Split(v, ",") {
			entries = append(entries, strings.TrimSpace(e))
		}
	}
	if len(entries) == 0 {
		if a, ok := parseForwardedAddr(r.Header.Get("X-Real-IP")); ok {
			return a
		}
		return peer
	}
	i := len(entries) - hops
	if i < 0 {
		i = 0
	}
	if a, ok := parseForwardedAddr(entries[i]); ok {
		return a
	}
	return peer
}

// rateLimitKey groups an IPv6 client by its /64, which one subscriber
// usually holds whole, so rotating addresses inside it buys no extra budget.
func rateLimitKey(a netip.Addr) string {
	if !a.IsValid() {
		return "unknown"
	}
	if a.Is6() {
		p, err := a.Prefix(64)
		if err == nil {
			return p.String()
		}
	}
	return a.String()
}

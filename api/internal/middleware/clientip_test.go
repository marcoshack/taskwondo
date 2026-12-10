package middleware

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"golang.org/x/time/rate"
)

func mustCIDRs(t *testing.T, cidrs ...string) []*net.IPNet {
	t.Helper()
	var out []*net.IPNet
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

var defaultTrusted = []string{"127.0.0.0/8", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "::1/128", "fc00::/7"}

func defaultResolver(t *testing.T) *ClientIPResolver {
	return NewClientIPResolver(mustCIDRs(t, defaultTrusted...), 1)
}

func TestClientIPResolver(t *testing.T) {
	type tc struct {
		name   string
		hops   int
		remote string
		xff    []string
		xri    string
		want   string
	}
	cases := []tc{
		{"untrusted peer ignores headers", 1, "203.0.113.7:1234", []string{"1.2.3.4"}, "5.6.7.8", "203.0.113.7"},
		{"one hop, forged leftmost entry ignored", 1, "172.18.0.5:80", []string{"6.6.6.6, 198.51.100.20"}, "", "198.51.100.20"},
		// A LAN client (private, so in a trusted range) sends a forged
		// header through the bundled nginx: it gets its own address, not
		// the forged one nor anything left of it.
		{"private-range client spoofing through nginx", 1, "172.18.0.5:80", []string{"203.0.113.99, 192.168.1.50"}, "", "192.168.1.50"},
		{"private-range client spoofing a private address", 1, "172.18.0.5:80", []string{"10.9.9.9, 192.168.1.50"}, "", "192.168.1.50"},
		// CDN in front of nginx: nginx appends the CDN's address, the CDN
		// appended the client's.
		{"two hops, cdn in front of nginx", 2, "172.18.0.5:80", []string{"6.6.6.6, 198.51.100.20, 203.0.113.30"}, "", "198.51.100.20"},
		{"two hops, single entry takes leftmost", 2, "172.18.0.5:80", []string{"198.51.100.21"}, "", "198.51.100.21"},
		{"three hops, fewer entries takes leftmost", 3, "10.0.0.2:80", []string{"198.51.100.22, 10.0.0.9"}, "", "198.51.100.22"},
		{"garbage chosen entry uses peer", 1, "10.0.0.2:80", []string{"198.51.100.20, garbage"}, "", "10.0.0.2"},
		{"garbage left of the chosen entry is irrelevant", 1, "10.0.0.2:80", []string{"garbage, 198.51.100.23"}, "", "198.51.100.23"},
		{"empty chosen entry uses peer", 1, "10.0.0.2:80", []string{"198.51.100.20, "}, "", "10.0.0.2"},
		{"garbage leftmost with too few entries uses peer", 3, "10.0.0.2:80", []string{"nope, 198.51.100.24"}, "", "10.0.0.2"},
		{"multiple header lines", 1, "10.0.0.2:80", []string{"6.6.6.6", "198.51.100.30"}, "", "198.51.100.30"},
		{"multiple header lines, two hops", 2, "10.0.0.2:80", []string{"6.6.6.6, 198.51.100.31", "203.0.113.30"}, "", "198.51.100.31"},
		{"x-real-ip from trusted peer", 1, "127.0.0.1:80", nil, "198.51.100.40", "198.51.100.40"},
		{"unparseable x-real-ip uses peer", 1, "127.0.0.1:80", nil, "nonsense", "127.0.0.1"},
		{"x-real-ip ignored with xff", 1, "127.0.0.1:80", []string{"198.51.100.41"}, "198.51.100.40", "198.51.100.41"},
		{"trusted peer, no headers", 1, "127.0.0.1:80", nil, "", "127.0.0.1"},
		{"ipv6 untrusted peer", 1, "[2001:db8::1]:443", []string{"1.1.1.1"}, "", "2001:db8::1"},
		{"ipv6 trusted proxy", 1, "[::1]:443", []string{"2001:db8::5"}, "", "2001:db8::5"},
		{"ipv6 entries, two hops", 2, "[fd00::2]:443", []string{"2001:db8::6, 2001:db8::7"}, "", "2001:db8::6"},
		{"bracketed ipv6 entry with port", 1, "[fd00::2]:443", []string{"[2001:db8::8]:5555"}, "", "2001:db8::8"},
		{"entry with port", 1, "10.0.0.2:80", []string{"198.51.100.50:1234"}, "", "198.51.100.50"},
		{"hops below one mean one", 0, "10.0.0.2:80", []string{"6.6.6.6, 198.51.100.51"}, "", "198.51.100.51"},
	}
	for _, c := range cases {
		ips := NewClientIPResolver(mustCIDRs(t, defaultTrusted...), c.hops)
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = c.remote
		for _, v := range c.xff {
			req.Header.Add("X-Forwarded-For", v)
		}
		if c.xri != "" {
			req.Header.Set("X-Real-IP", c.xri)
		}
		if got := ips.IP(req); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
	// A nil resolver trusts nobody.
	var none *ClientIPResolver
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "127.0.0.1:1"
	req.Header.Set("X-Forwarded-For", "9.9.9.9")
	if got := none.IP(req); got != "127.0.0.1" {
		t.Errorf("nil resolver: %s", got)
	}
	req.RemoteAddr = "not-an-address"
	if got := none.IP(req); got != "not-an-address" {
		t.Errorf("unparseable peer: %s", got)
	}
}

func TestIPKey64(t *testing.T) {
	ips := defaultResolver(t)
	a := httptest.NewRequest(http.MethodGet, "/", nil)
	a.RemoteAddr = "[2001:db8:1:2:aaaa::1]:1"
	b := httptest.NewRequest(http.MethodGet, "/", nil)
	b.RemoteAddr = "[2001:db8:1:2:bbbb::9]:1"
	c := httptest.NewRequest(http.MethodGet, "/", nil)
	c.RemoteAddr = "[2001:db8:1:3::1]:1"
	if ips.IPKey64(a) != ips.IPKey64(b) || ips.IPKey64(a) == ips.IPKey64(c) {
		t.Fatalf("/64 keys: %s %s %s", ips.IPKey64(a), ips.IPKey64(b), ips.IPKey64(c))
	}
	v4 := httptest.NewRequest(http.MethodGet, "/", nil)
	v4.RemoteAddr = "203.0.113.1:1"
	if ips.IPKey64(v4) != "203.0.113.1" {
		t.Fatalf("v4 key %s", ips.IPKey64(v4))
	}
}

// The limiter keys on the resolved client, so a forged X-Forwarded-For from
// an untrusted peer cannot dodge it.
func TestRateLimitUsesResolvedClient(t *testing.T) {
	ips := defaultResolver(t)
	h := RateLimit(rate.Limit(0.001), 1, ips)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	for i, xff := range []string{"1.1.1.1", "2.2.2.2"} {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.RemoteAddr = "203.0.113.9:1"
		req.Header.Set("X-Forwarded-For", xff)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if want := []int{200, 429}[i]; w.Code != want {
			t.Fatalf("request %d: %d", i, w.Code)
		}
	}
	// Behind a trusted proxy, two clients get two buckets.
	for _, xff := range []string{"198.51.100.1", "198.51.100.2"} {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.RemoteAddr = "172.18.0.3:1"
		req.Header.Set("X-Forwarded-For", xff)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("client %s behind proxy: %d", xff, w.Code)
		}
	}
}

func TestRateLimitWithSkipAndOAuthRefusal(t *testing.T) {
	h := RateLimitWith(rate.Limit(0.001), 1, RateLimitOptions{
		Skip:   func(r *http.Request) bool { return r.Header.Get("X-Skip") == "1" },
		Reject: WriteOAuthRateLimited,
	})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	send := func(skip bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		if skip {
			req.Header.Set("X-Skip", "1")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	if send(false).Code != 200 {
		t.Fatal("first request refused")
	}
	w := send(false)
	if w.Code != 429 || w.Body.String() != "{\"error\":\"temporarily_unavailable\"}\n" || w.Header().Get("Retry-After") == "" ||
		w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("oauth refusal: %d %q %v", w.Code, w.Body.String(), w.Header())
	}
	for i := 0; i < 3; i++ {
		if send(true).Code != 200 {
			t.Fatal("skipped request charged")
		}
	}
}

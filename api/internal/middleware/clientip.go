package middleware

import (
	"net"
	"net/http"
	"strings"
)

// ClientIPResolver finds the client address of a request behind trusted
// reverse proxies (TRUSTED_PROXIES, TRUSTED_PROXY_HOPS).
//
// If the peer (RemoteAddr) is not a trusted proxy, it is the client: its
// headers are ignored. Otherwise, when X-Forwarded-For is present, the client
// is the entry hops positions from the right (hops=1: the rightmost entry,
// the address the nearest proxy saw); with fewer entries than hops, the
// leftmost; an unparseable chosen entry falls back to the peer. Without
// X-Forwarded-For, X-Real-IP is used when parseable, else the peer.
//
// Counting hops, rather than skipping every entry in a trusted range, matters
// when clients themselves have private addresses (a LAN or a VPN): such a
// client is in a trusted range too, and could otherwise put any address it
// likes in front of its own. The leftmost entry alone is never believed: a
// proxy appending to the header ($proxy_add_x_forwarded_for) passes whatever
// the client put there.
type ClientIPResolver struct {
	trusted []*net.IPNet
	hops    int
}

// NewClientIPResolver creates a resolver trusting the given ranges and
// believing hops proxies' worth of X-Forwarded-For (below 1 means 1).
func NewClientIPResolver(trusted []*net.IPNet, hops int) *ClientIPResolver {
	if hops < 1 {
		hops = 1
	}
	return &ClientIPResolver{trusted: trusted, hops: hops}
}

func (c *ClientIPResolver) isTrusted(ip net.IP) bool {
	if c == nil {
		return false
	}
	for _, n := range c.trusted {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func parseIP(s string) net.IP {
	s = strings.TrimSpace(s)
	if h, _, err := net.SplitHostPort(s); err == nil {
		s = h
	}
	s = strings.TrimSuffix(strings.TrimPrefix(s, "["), "]")
	return net.ParseIP(s)
}

// IP returns the client address of r.
func (c *ClientIPResolver) IP(r *http.Request) string {
	peer := parseIP(r.RemoteAddr)
	if peer == nil {
		return r.RemoteAddr
	}
	if !c.isTrusted(peer) {
		return peer.String()
	}
	xff := r.Header.Values("X-Forwarded-For")
	if len(xff) == 0 {
		if xri := parseIP(r.Header.Get("X-Real-IP")); xri != nil {
			return xri.String()
		}
		return peer.String()
	}
	var entries []string
	for _, h := range xff {
		for _, e := range strings.Split(h, ",") {
			entries = append(entries, strings.TrimSpace(e))
		}
	}
	i := len(entries) - c.hops
	if i < 0 {
		i = 0
	}
	if ip := parseIP(entries[i]); ip != nil {
		return ip.String()
	}
	return peer.String()
}

// IPKey64 returns the client address as a rate-limit key, with IPv6 clients
// keyed on their /64 so one host cannot rotate through its prefix.
func (c *ClientIPResolver) IPKey64(r *http.Request) string {
	return prefix64(c.IP(r))
}

func prefix64(addr string) string {
	ip := net.ParseIP(addr)
	if ip == nil || ip.To4() != nil {
		return addr
	}
	return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

package middleware

import (
	"net"
	"net/http"
	"strings"
)

// ClientIPResolver finds the client address of a request behind trusted
// reverse proxies (TRUSTED_PROXIES).
//
// If the peer (RemoteAddr) is not a trusted proxy, it is the client: its
// headers are ignored. Otherwise X-Forwarded-For is walked right to left and
// the first entry that is not a trusted proxy is the client; if every entry
// is trusted, the leftmost is; an unparseable entry stops the walk and the
// last good one is used. X-Real-IP is honoured only from a trusted peer that
// sent no X-Forwarded-For. The leftmost X-Forwarded-For entry alone is never
// believed: a proxy appending to it ($proxy_add_x_forwarded_for) passes
// whatever the client put there.
type ClientIPResolver struct {
	trusted []*net.IPNet
}

// NewClientIPResolver creates a resolver trusting the given ranges.
func NewClientIPResolver(trusted []*net.IPNet) *ClientIPResolver {
	return &ClientIPResolver{trusted: trusted}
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
		entries = append(entries, strings.Split(h, ",")...)
	}
	last := peer
	for i := len(entries) - 1; i >= 0; i-- {
		ip := parseIP(entries[i])
		if ip == nil {
			return last.String()
		}
		if !c.isTrusted(ip) {
			return ip.String()
		}
		last = ip
	}
	return last.String()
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

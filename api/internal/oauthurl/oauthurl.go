// Package oauthurl holds the URL rules of the OAuth authorization server:
// canonicalisation of the issuer and resource identifiers, and the strict
// syntax and matching rules for redirect URIs (docs/specs/oauth.md).
package oauthurl

import (
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// MaxRedirectURILength bounds every redirect URI, registered or presented.
const MaxRedirectURILength = 2048

var (
	errNotAbsolute = errors.New("URL must be absolute http or https")
	errUserinfo    = errors.New("URL must not carry userinfo")
	errQuery       = errors.New("URL must not carry a query or fragment")
	errHost        = errors.New("URL host is not a lowercase ASCII hostname or IP literal")
	errPort        = errors.New("URL port is invalid")
	errChars       = errors.New("URL contains characters outside printable ASCII")
	errLength      = errors.New("URL is too long")
	errFragment    = errors.New("URL must not carry a fragment")
)

// Canonicalize returns the canonical form of an issuer or resource URL:
// lowercase scheme and host, default port dropped, no trailing slash, and no
// query, fragment or userinfo (which are refused, not dropped).
func Canonicalize(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if !printableASCII(raw) {
		return "", errChars
	}
	if strings.Contains(raw, "#") {
		return "", errQuery
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errNotAbsolute
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" || u.Opaque != "" {
		return "", errNotAbsolute
	}
	if u.User != nil {
		return "", errUserinfo
	}
	if u.RawQuery != "" || u.ForceQuery {
		return "", errQuery
	}
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port != "" {
		if !validPort(port) {
			return "", errPort
		}
		if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
			port = ""
		}
	}
	if !validHost(host) {
		return "", errHost
	}
	hostport := host
	if strings.Contains(host, ":") {
		hostport = "[" + host + "]"
	}
	if port != "" {
		hostport += ":" + port
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	return scheme + "://" + hostport + path, nil
}

// IsLoopbackHost reports whether a hostname (without brackets or port) is a
// loopback name or address: localhost, 127.0.0.0/8 or ::1.
func IsLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// IsLoopbackLiteral reports whether a hostname is one of the two literals the
// first-party native clients use: 127.0.0.1 or ::1 (RFC 8252 section 7.3).
func IsLoopbackLiteral(host string) bool {
	return host == "127.0.0.1" || host == "::1"
}

// RedirectURI is a parsed, syntactically valid redirect URI.
type RedirectURI struct {
	Raw      string
	Scheme   string
	Hostname string // without brackets or port
	Host     string // as written: brackets and port included
	Port     string
	Path     string // escaped path, as written
	RawQuery string
}

// Loopback reports whether the URI is plain http to a loopback host.
func (r *RedirectURI) Loopback() bool {
	return r.Scheme == "http" && IsLoopbackHost(r.Hostname)
}

// ParseRedirectURI validates a redirect URI strictly: at most
// MaxRedirectURILength bytes of printable ASCII, absolute http or https, a
// lowercase ASCII hostname of LDH labels (IDNs only as punycode A-labels) or
// an IP literal, no trailing dot, no userinfo and no fragment.
func ParseRedirectURI(raw string) (*RedirectURI, error) {
	if len(raw) > MaxRedirectURILength {
		return nil, errLength
	}
	if raw == "" || !printableASCII(raw) {
		return nil, errChars
	}
	if strings.Contains(raw, "#") {
		return nil, errFragment
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errNotAbsolute
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Opaque != "" {
		return nil, errNotAbsolute
	}
	if u.User != nil || strings.Contains(u.Host, "@") {
		return nil, errUserinfo
	}
	hostname := u.Hostname()
	if !validHost(hostname) {
		return nil, errHost
	}
	if p := u.Port(); p != "" && !validPort(p) {
		return nil, errPort
	}
	// u.Host must be exactly hostname[:port] (or [v6][:port]); anything else
	// (an empty port after a colon, for instance) is refused.
	expected := hostname
	if strings.Contains(hostname, ":") {
		expected = "[" + hostname + "]"
	}
	if u.Port() != "" {
		expected += ":" + u.Port()
	}
	if u.Host != expected {
		return nil, errHost
	}
	return &RedirectURI{
		Raw:      raw,
		Scheme:   u.Scheme,
		Hostname: hostname,
		Host:     u.Host,
		Port:     u.Port(),
		Path:     u.EscapedPath(),
		RawQuery: u.RawQuery,
	}, nil
}

// MatchRedirectURI reports whether a presented redirect URI matches one of
// the registered ones. A registered plain-http loopback URI matches a
// candidate with the same host, path and query on any port (RFC 8252
// sections 7.3 and 8.3); every other URI must be byte-for-byte identical.
// Both sides must pass ParseRedirectURI.
func MatchRedirectURI(candidate string, registered []string) bool {
	c, err := ParseRedirectURI(candidate)
	if err != nil {
		return false
	}
	for _, reg := range registered {
		if reg == candidate {
			return true
		}
		r, err := ParseRedirectURI(reg)
		if err != nil || !r.Loopback() {
			continue
		}
		if c.Scheme == r.Scheme && c.Hostname == r.Hostname && c.Path == r.Path && c.RawQuery == r.RawQuery {
			return true
		}
	}
	return false
}

// AppendQuery appends parameters to a redirect URI, preserving any query it
// already carries. The URI must have no fragment (ParseRedirectURI ensures it).
func AppendQuery(redirectURI string, params url.Values) string {
	sep := "?"
	if strings.Contains(redirectURI, "?") {
		sep = "&"
		if strings.HasSuffix(redirectURI, "?") || strings.HasSuffix(redirectURI, "&") {
			sep = ""
		}
	}
	return redirectURI + sep + params.Encode()
}

func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

func validPort(p string) bool {
	n, err := strconv.Atoi(p)
	return err == nil && n >= 1 && n <= 65535 && strconv.Itoa(n) == p
}

// validHost accepts an IP literal (v4, or v6 without brackets) or a hostname
// of lowercase LDH labels with no trailing dot.
func validHost(host string) bool {
	if host == "" {
		return false
	}
	if strings.Contains(host, ":") {
		ip := net.ParseIP(host)
		return ip != nil && ip.To4() == nil && !strings.Contains(host, "%")
	}
	if len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z') && !(c >= '0' && c <= '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

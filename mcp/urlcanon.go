package main

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
)

// canonicalURL returns u in the form the OAuth specs compare: lowercase scheme
// and host, the scheme's default port dropped, no trailing slash, no query or
// fragment. Only absolute http and https URLs without userinfo are accepted.
func canonicalURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("not a URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", errors.New("must be an http or https URL")
	}
	if u.Host == "" {
		return "", errors.New("must be an absolute URL with a host")
	}
	if u.User != nil {
		return "", errors.New("must not contain userinfo")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.New("must not contain a query or fragment")
	}
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	hostport := host
	if strings.Contains(host, ":") {
		hostport = "[" + host + "]"
	}
	if port != "" {
		hostport = net.JoinHostPort(host, port)
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	return scheme + "://" + hostport + path, nil
}

// originOf is an http(s) URL's scheme, host and port, lowercased and with the
// scheme's default port made explicit, for comparing origins.
func originOf(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.User != nil {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	switch {
	case scheme == "http" && port == "":
		port = "80"
	case scheme == "https" && port == "":
		port = "443"
	case scheme != "http" && scheme != "https":
		return "", false
	}
	return scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port), true
}

// sameOrigin reports whether two http(s) URLs share scheme, host and port.
func sameOrigin(a, b string) bool {
	oa, ok1 := originOf(a)
	ob, ok2 := originOf(b)
	return ok1 && ok2 && oa == ob
}

// urlOrigin is the scheme and host part of a canonical URL.
func urlOrigin(canonical string) string {
	u, err := url.Parse(canonical)
	if err != nil {
		return canonical
	}
	return u.Scheme + "://" + u.Host
}

// urlPath is the path part of a canonical URL ("" for the root).
func urlPath(canonical string) string {
	u, err := url.Parse(canonical)
	if err != nil {
		return ""
	}
	return u.EscapedPath()
}

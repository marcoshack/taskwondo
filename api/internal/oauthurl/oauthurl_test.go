package oauthurl

import (
	"net/url"
	"strings"
	"testing"
)

func TestCanonicalize(t *testing.T) {
	ok := map[string]string{
		"https://Taskwondo.Example.com/":        "https://taskwondo.example.com",
		"HTTPS://taskwondo.example.com:443":     "https://taskwondo.example.com",
		"http://web:80":                         "http://web",
		"http://web/mcp":                        "http://web/mcp",
		"http://localhost:5173/":                "http://localhost:5173",
		"https://taskwondo.example.com:8443/a/": "https://taskwondo.example.com:8443/a",
		"http://[::1]:80/api":                   "http://[::1]/api",
		"  https://x.example.com  ":             "https://x.example.com",
	}
	for in, want := range ok {
		got, err := Canonicalize(in)
		if err != nil || got != want {
			t.Errorf("Canonicalize(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{
		"", "ftp://x.example.com", "https://x.example.com/?q=1", "https://x.example.com/#f", "https://u:p@x.example.com",
		"/relative", "https://", "https://x.example.com:0", "https://x.example.com:99999", "https://x_y.example.com",
		"https://xn--e1afmkfd.exampleт", "https://exa mple.com", "mailto:a@b.c", "https://x.example.com?",
	} {
		if got, err := Canonicalize(bad); err == nil {
			t.Errorf("Canonicalize(%q) = %q, want error", bad, got)
		}
	}
}

func TestParseRedirectURI(t *testing.T) {
	for _, good := range []string{
		"http://127.0.0.1/callback", "http://127.0.0.1:5/callback", "http://[::1]:7/callback",
		"https://claude.example.com/api/mcp/auth_callback", "https://xn--e1afmkfd.example/cb", "https://a.example/cb?x=1",
		"http://localhost:3000/cb",
	} {
		if _, err := ParseRedirectURI(good); err != nil {
			t.Errorf("ParseRedirectURI(%q): %v", good, err)
		}
	}
	for _, bad := range []string{
		"", "/cb", "ftp://x.example/cb", "https://сlaude.example.com/cb", "https://claude​.example.com/cb",
		"https://Claude.example.com/cb", "https://claude.example.com./cb", "http://u@127.0.0.1:9/callback",
		"http://u@127.0.0.1:9/callback#f", "https://x.example/cb#", "https://x.example:/cb", "https://-x.example/cb",
		"https://x.example:65536/cb", "https://x.example/" + strings.Repeat("a", MaxRedirectURILength),
		"https://[fe80::1%25en0]/cb", "https://x.example/c b", "https:///cb",
	} {
		if _, err := ParseRedirectURI(bad); err == nil {
			t.Errorf("ParseRedirectURI(%q) accepted", bad)
		}
	}
	r, _ := ParseRedirectURI("http://[::1]:7/callback")
	if r.Hostname != "::1" || r.Host != "[::1]:7" || !r.Loopback() {
		t.Fatalf("parsed %+v", r)
	}
	if r, _ := ParseRedirectURI("https://127.0.0.1/cb"); r.Loopback() {
		t.Fatal("https loopback counted as plain-http loopback")
	}
}

func TestMatchRedirectURI(t *testing.T) {
	firstParty := []string{"http://127.0.0.1/callback", "http://[::1]/callback"}
	cases := []struct {
		candidate string
		reg       []string
		want      bool
	}{
		{"http://127.0.0.1:51234/callback", firstParty, true},
		{"http://127.0.0.1/callback", firstParty, true},
		{"http://[::1]:1/callback", firstParty, true},
		{"http://localhost:51234/callback", firstParty, false},
		{"http://127.0.0.1:51234/callback/", firstParty, false},
		{"http://127.0.0.1:51234/Callback", firstParty, false},
		{"http://127.0.0.1:51234/callback?x=1", firstParty, false},
		{"https://127.0.0.1:51234/callback", firstParty, false},
		{"http://127.0.0.2:51234/callback", firstParty, false},
		{"http://u@127.0.0.1:9/callback", firstParty, false},
		{"https://claude.example.com/cb", []string{"https://claude.example.com/cb"}, true},
		{"https://claude.example.com:443/cb", []string{"https://claude.example.com/cb"}, false},
		{"https://claude.example.com/cb/", []string{"https://claude.example.com/cb"}, false},
		{"http://localhost:9/cb", []string{"http://localhost:3000/cb"}, true},
		{"https://claude.example.com/cb", []string{"not a url"}, false},
	}
	for _, c := range cases {
		if got := MatchRedirectURI(c.candidate, c.reg); got != c.want {
			t.Errorf("MatchRedirectURI(%q, %v) = %v", c.candidate, c.reg, got)
		}
	}
}

func TestAppendQueryAndLoopback(t *testing.T) {
	v := url.Values{"code": {"abc"}, "state": {"s t"}}
	if got := AppendQuery("http://127.0.0.1:5/cb", v); got != "http://127.0.0.1:5/cb?code=abc&state=s+t" {
		t.Errorf("no query: %s", got)
	}
	if got := AppendQuery("https://x.example/cb?a=1", v); got != "https://x.example/cb?a=1&code=abc&state=s+t" {
		t.Errorf("existing query: %s", got)
	}
	if got := AppendQuery("https://x.example/cb?a=1&", v); got != "https://x.example/cb?a=1&code=abc&state=s+t" {
		t.Errorf("trailing &: %s", got)
	}
	for host, want := range map[string]bool{"localhost": true, "127.9.9.9": true, "::1": true, "10.0.0.1": false, "example.com": false} {
		if IsLoopbackHost(host) != want {
			t.Errorf("IsLoopbackHost(%q) != %v", host, want)
		}
	}
}

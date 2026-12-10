package config

import (
	"bytes"
	"strings"
	"testing"

	"github.com/rs/zerolog"
)

const goodSecret = "0123456789abcdef0123456789abcdef_-AZ"

func envFrom(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func logsOf(c OAuthConfig) string {
	var buf bytes.Buffer
	c.LogStartup(zerolog.New(&buf))
	return buf.String()
}

func TestLoadOAuthDefaults(t *testing.T) {
	c := loadOAuth("https://Taskwondo.Example.com/", envFrom(nil))
	if !c.Enabled || c.Issuer != "https://taskwondo.example.com" || c.RemoteMCPEnabled() {
		t.Fatalf("defaults: %+v", c)
	}
	if c.RateLimit != 120 || c.RateBurst != 30 || c.RegisterRateLimit != 10 || c.RegisterRateBurst != 5 || c.RegisterMaxPending != 10000 || c.RegisterMaxPendingPerIP != 50 ||
		c.ExchangeRateLimit != 120 || c.ExchangeRateBurst != 30 || c.ExchangeFailureLimit != 600 || c.ExchangeFailureBurst != 100 {
		t.Fatalf("limits: %+v", c)
	}
	logs := logsOf(c)
	if !strings.Contains(logs, `"issuer":"https://taskwondo.example.com","message":"oauth: authorization server on"`) ||
		!strings.Contains(logs, `"message":"oauth: remote mcp off"`) || strings.Contains(logs, "not https") ||
		strings.Contains(logs, `"level":"error"`) {
		t.Fatalf("startup logs: %s", logs)
	}
}

func TestLoadOAuthOverridesAndSwitch(t *testing.T) {
	c := loadOAuth("http://web:80", envFrom(map[string]string{
		"OAUTH_SERVER_ENABLED": "false", "OAUTH_RATE_LIMIT": "500", "OAUTH_RATE_BURST": "x",
		"OAUTH_REGISTER_RATE_LIMIT": "7", "OAUTH_REGISTER_RATE_BURST": "3", "OAUTH_REGISTER_MAX_PENDING": "50", "OAUTH_REGISTER_MAX_PENDING_PER_IP": "4",
		"OAUTH_EXCHANGE_RATE_LIMIT": "9", "OAUTH_EXCHANGE_RATE_BURST": "8",
		"OAUTH_EXCHANGE_FAILURE_LIMIT": "6", "OAUTH_EXCHANGE_FAILURE_BURST": "-1",
	}))
	if c.Enabled || c.Issuer != "http://web" || c.RateLimit != 500 || c.RateBurst != 30 || c.RegisterRateLimit != 7 ||
		c.RegisterRateBurst != 3 || c.RegisterMaxPending != 50 || c.RegisterMaxPendingPerIP != 4 || c.ExchangeRateLimit != 9 || c.ExchangeRateBurst != 8 || c.ExchangeFailureLimit != 6 || c.ExchangeFailureBurst != 100 {
		t.Fatalf("overrides: %+v", c)
	}
	if !strings.Contains(logsOf(c), "oauth: authorization server off") {
		t.Fatal("off not logged")
	}
}

func TestLoadOAuthInsecureIssuerWarns(t *testing.T) {
	if logs := logsOf(loadOAuth("http://taskwondo.lan:3000", envFrom(nil))); !strings.Contains(logs, `"level":"warn"`) || !strings.Contains(logs, "oauth: issuer is not https") {
		t.Fatalf("no warning: %s", logs)
	}
	if logs := logsOf(loadOAuth("http://localhost:5173", envFrom(nil))); strings.Contains(logs, "not https") {
		t.Fatalf("loopback warned: %s", logs)
	}
}

func TestLoadOAuthBadBaseURL(t *testing.T) {
	c := loadOAuth("not a url", envFrom(map[string]string{"OAUTH_MCP_CLIENT_SECRET": goodSecret}))
	if c.Enabled || c.RemoteMCPEnabled() || len(c.Problems()) == 0 || !strings.Contains(c.Problems()[0], "BASE_URL") {
		t.Fatalf("bad BASE_URL: %+v", c)
	}
}

func TestLoadOAuthRemoteMCP(t *testing.T) {
	// e2e: BASE_URL with an explicit default port, resource without one.
	c := loadOAuth("http://web:80", envFrom(map[string]string{
		"OAUTH_MCP_CLIENT_SECRET": goodSecret, "OAUTH_MCP_RESOURCE_URL": "http://web/mcp",
	}))
	if !c.RemoteMCPEnabled() || c.Issuer != "http://web" || c.MCPResource != "http://web/mcp" || len(c.ClientSecrets) != 1 {
		t.Fatalf("remote on: %+v", c)
	}
	logs := logsOf(c)
	if !strings.Contains(logs, `"resource":"http://web/mcp","secrets":1,"message":"oauth: remote mcp on"`) {
		t.Fatalf("remote on log: %s", logs)
	}

	// Default resource, rotation window.
	c = loadOAuth("https://taskwondo.example.com", envFrom(map[string]string{
		"OAUTH_MCP_CLIENT_SECRET": goodSecret, "OAUTH_MCP_CLIENT_SECRET_PREVIOUS": strings.Repeat("p", 40),
	}))
	if c.MCPResource != "https://taskwondo.example.com/mcp" || len(c.ClientSecrets) != 2 || !strings.Contains(logsOf(c), `"secrets":2`) {
		t.Fatalf("rotation: %+v", c)
	}
}

func TestLoadOAuthSecretValidation(t *testing.T) {
	// Empty: silently off (Compose passes every .env variable through).
	c := loadOAuth("https://t.example.com", envFrom(map[string]string{"OAUTH_MCP_CLIENT_SECRET": ""}))
	if c.RemoteMCPEnabled() || len(c.Problems()) != 0 {
		t.Fatalf("empty secret: %+v", c)
	}
	for _, bad := range []string{"short", strings.Repeat("a", 31), strings.Repeat("a", 31) + "!", strings.Repeat("é", 20)} {
		c := loadOAuth("https://t.example.com", envFrom(map[string]string{"OAUTH_MCP_CLIENT_SECRET": bad}))
		logs := logsOf(c)
		if c.RemoteMCPEnabled() || !c.Enabled || !strings.Contains(logs, "OAUTH_MCP_CLIENT_SECRET is malformed") ||
			!strings.Contains(logs, "oauth: remote mcp off") || strings.Contains(logs, bad) {
			t.Fatalf("malformed %q: %+v %s", bad, c, logs)
		}
	}
	// A malformed previous secret is ignored; the current one still works.
	c = loadOAuth("https://t.example.com", envFrom(map[string]string{
		"OAUTH_MCP_CLIENT_SECRET": goodSecret, "OAUTH_MCP_CLIENT_SECRET_PREVIOUS": "oops",
	}))
	if !c.RemoteMCPEnabled() || len(c.ClientSecrets) != 1 || !strings.Contains(logsOf(c), "OAUTH_MCP_CLIENT_SECRET_PREVIOUS is malformed") {
		t.Fatalf("bad previous: %+v", c)
	}
	// A previous secret alone does not turn remote MCP on.
	c = loadOAuth("https://t.example.com", envFrom(map[string]string{"OAUTH_MCP_CLIENT_SECRET_PREVIOUS": goodSecret}))
	if c.RemoteMCPEnabled() {
		t.Fatal("previous alone turned remote MCP on")
	}
	// A malformed resource URL turns it off.
	c = loadOAuth("https://t.example.com", envFrom(map[string]string{
		"OAUTH_MCP_CLIENT_SECRET": goodSecret, "OAUTH_MCP_RESOURCE_URL": "https://t.example.com/mcp?x",
	}))
	if c.RemoteMCPEnabled() || !strings.Contains(logsOf(c), "OAUTH_MCP_RESOURCE_URL") {
		t.Fatalf("bad resource: %+v", c)
	}
}

func TestParseTrustedProxies(t *testing.T) {
	nets, err := ParseTrustedProxies(DefaultTrustedProxies)
	if err != nil || len(nets) != 6 {
		t.Fatalf("default: %v %v", nets, err)
	}
	nets, err = ParseTrustedProxies(" 203.0.113.5 , ::1, 198.51.100.0/24,")
	if err != nil || len(nets) != 3 || nets[0].String() != "203.0.113.5/32" || nets[1].String() != "::1/128" {
		t.Fatalf("mixed: %v %v", nets, err)
	}
	for _, bad := range []string{"10.0.0.0/33", "nope", "1.2.3.4/x"} {
		if _, err := ParseTrustedProxies(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestLoadReadsTrustedProxiesAndOAuth(t *testing.T) {
	t.Setenv("JWT_SECRET", strings.Repeat("j", 32))
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("STORAGE_ACCESS_KEY", "a")
	t.Setenv("STORAGE_SECRET_KEY", "b")
	t.Setenv("BASE_URL", "https://taskwondo.example.com")
	t.Setenv("TRUSTED_PROXIES", "10.9.0.0/16")
	t.Setenv("OAUTH_MCP_CLIENT_SECRET", goodSecret)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.TrustedProxies) != 1 || cfg.TrustedProxies[0].String() != "10.9.0.0/16" || !cfg.OAuth.RemoteMCPEnabled() {
		t.Fatalf("cfg: %+v %+v", cfg.TrustedProxies, cfg.OAuth)
	}
	if cfg.TrustedProxyHops != 1 {
		t.Fatalf("default hops: %d", cfg.TrustedProxyHops)
	}
	t.Setenv("TRUSTED_PROXY_HOPS", "2")
	if cfg, err = Load(); err != nil || cfg.TrustedProxyHops != 2 {
		t.Fatalf("hops=2: %v %+v", err, cfg)
	}
	for _, bad := range []string{"0", "-1", "two"} {
		t.Setenv("TRUSTED_PROXY_HOPS", bad)
		if _, err := Load(); err == nil {
			t.Fatalf("TRUSTED_PROXY_HOPS=%q accepted", bad)
		}
	}
	t.Setenv("TRUSTED_PROXY_HOPS", "")
	t.Setenv("TRUSTED_PROXIES", "bogus")
	if _, err := Load(); err == nil {
		t.Fatal("bogus TRUSTED_PROXIES accepted")
	}
}

func TestParseTrustedProxyHops(t *testing.T) {
	for raw, want := range map[string]int{"": 1, " ": 1, "1": 1, " 3 ": 3} {
		if got, err := ParseTrustedProxyHops(raw); err != nil || got != want {
			t.Fatalf("%q: %d %v", raw, got, err)
		}
	}
	for _, bad := range []string{"0", "-2", "1.5", "x"} {
		if _, err := ParseTrustedProxyHops(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestLoadOAuthServerSwitch(t *testing.T) {
	for raw, want := range map[string]bool{
		"": true, "true": true, "TRUE": true, "1": true, "yes": true, " On ": true,
		"false": false, "False": false, "0": false, "no": false, "NO": false, "off": false, " OFF ": false,
	} {
		c := loadOAuth("https://t.example.com", envFrom(map[string]string{"OAUTH_SERVER_ENABLED": raw}))
		if c.Enabled != want || len(c.Problems()) != 0 {
			t.Fatalf("%q: enabled=%v problems=%v", raw, c.Enabled, c.Problems())
		}
		logs := logsOf(c)
		if want && !strings.Contains(logs, `"enabled":true`) || !want && !strings.Contains(logs, `"enabled":false`) {
			t.Fatalf("%q: resolved value not logged: %s", raw, logs)
		}
	}
	for _, raw := range []string{"disabled", "nope", "2", "enable"} {
		c := loadOAuth("https://t.example.com", envFrom(map[string]string{"OAUTH_SERVER_ENABLED": raw}))
		logs := logsOf(c)
		if !c.Enabled || !strings.Contains(logs, `"level":"error"`) || !strings.Contains(logs, "OAUTH_SERVER_ENABLED") ||
			!strings.Contains(logs, `"enabled":true`) {
			t.Fatalf("%q: %+v %s", raw, c, logs)
		}
	}
}

// The MCP resource must be neither the API resource nor the issuer: a
// connector token would then be accepted where it must not be.
func TestLoadOAuthMCPResourceMustDifferFromAPI(t *testing.T) {
	for _, res := range []string{
		"https://t.example.com/api", "https://T.example.com:443/api/", "https://t.example.com", "https://t.example.com/",
	} {
		c := loadOAuth("https://t.example.com", envFrom(map[string]string{
			"OAUTH_MCP_CLIENT_SECRET": goodSecret, "OAUTH_MCP_RESOURCE_URL": res,
		}))
		logs := logsOf(c)
		if c.RemoteMCPEnabled() || !c.Enabled || !strings.Contains(logs, `"level":"error"`) ||
			!strings.Contains(logs, "OAUTH_MCP_RESOURCE_URL names the API resource") || !strings.Contains(logs, "oauth: remote mcp off") {
			t.Fatalf("%q: %+v %s", res, c, logs)
		}
	}
	// A distinct resource, even on another host, is fine.
	c := loadOAuth("https://t.example.com", envFrom(map[string]string{
		"OAUTH_MCP_CLIENT_SECRET": goodSecret, "OAUTH_MCP_RESOURCE_URL": "https://mcp.t.example.com/api",
	}))
	if !c.RemoteMCPEnabled() || c.MCPResource != "https://mcp.t.example.com/api" {
		t.Fatalf("distinct resource: %+v", c)
	}
}

package config

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/rs/zerolog"

	"github.com/marcoshack/taskwondo/internal/oauthurl"
)

// DefaultTrustedProxies are the private and loopback ranges a reverse proxy in
// front of the API normally sits in.
const DefaultTrustedProxies = "127.0.0.0/8,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,::1/128,fc00::/7"

// Defaults of the OAuth server's limits, per minute.
const (
	DefaultOAuthRateLimit            = 120
	DefaultOAuthRateBurst            = 30
	DefaultOAuthRegisterRateLimit    = 10
	DefaultOAuthRegisterRateBurst    = 5
	DefaultOAuthRegisterMaxPending   = 10000
	DefaultOAuthRegisterMaxPendingIP = 50
	DefaultOAuthExchangeRateLimit    = 120
	DefaultOAuthExchangeRateBurst    = 30
	DefaultOAuthExchangeFailureRate  = 600
	DefaultOAuthExchangeFailureBurst = 100
	minClientSecretLength            = 32
)

// OAuthConfig is the OAuth authorization server's configuration.
type OAuthConfig struct {
	// Enabled is OAUTH_SERVER_ENABLED, and false when BASE_URL cannot be
	// canonicalised into an issuer.
	Enabled bool
	// Issuer is the canonical BASE_URL.
	Issuer string

	RateLimit         int
	RateBurst         int
	RegisterRateLimit int
	RegisterRateBurst int
	// RegisterMaxPending caps the live never-consented dynamic clients
	// (OAUTH_REGISTER_MAX_PENDING); beyond it registration answers 503.
	RegisterMaxPending int
	// RegisterMaxPendingPerIP caps them per registering address
	// (OAUTH_REGISTER_MAX_PENDING_PER_IP), so one address cannot fill the
	// global cap; beyond it registration answers 503.
	RegisterMaxPendingPerIP int

	// ClientSecrets holds the valid taskwondo-mcp-remote secrets: the current
	// one and, mid-rotation, the previous one. Empty means remote MCP is off.
	ClientSecrets []string
	// MCPResource is the canonical OAUTH_MCP_RESOURCE_URL.
	MCPResource string

	ExchangeRateLimit    int
	ExchangeRateBurst    int
	ExchangeFailureLimit int
	ExchangeFailureBurst int

	// problems are configuration errors found while loading, logged at
	// startup by LogStartup. They name variables, never values.
	problems []string
	// insecureIssuer is set when the issuer is plain http on a non-loopback host.
	insecureIssuer bool
}

// RemoteMCPEnabled reports whether the remote MCP additions are on.
func (c *OAuthConfig) RemoteMCPEnabled() bool {
	return c.Enabled && len(c.ClientSecrets) > 0 && c.MCPResource != ""
}

// Problems returns the configuration errors found while loading.
func (c *OAuthConfig) Problems() []string { return c.problems }

func positiveInt(getenv func(string) string, key string, def int) int {
	if v := getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// validClientSecret: at least 32 characters from [A-Za-z0-9_-].
func validClientSecret(s string) bool {
	if len(s) < minClientSecretLength {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'A' && c <= 'Z') && !(c >= 'a' && c <= 'z') && !(c >= '0' && c <= '9') && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func loadOAuth(baseURL string, getenv func(string) string) OAuthConfig {
	c := OAuthConfig{
		Enabled:                 true,
		RateLimit:               positiveInt(getenv, "OAUTH_RATE_LIMIT", DefaultOAuthRateLimit),
		RateBurst:               positiveInt(getenv, "OAUTH_RATE_BURST", DefaultOAuthRateBurst),
		RegisterRateLimit:       positiveInt(getenv, "OAUTH_REGISTER_RATE_LIMIT", DefaultOAuthRegisterRateLimit),
		RegisterRateBurst:       positiveInt(getenv, "OAUTH_REGISTER_RATE_BURST", DefaultOAuthRegisterRateBurst),
		RegisterMaxPending:      positiveInt(getenv, "OAUTH_REGISTER_MAX_PENDING", DefaultOAuthRegisterMaxPending),
		RegisterMaxPendingPerIP: positiveInt(getenv, "OAUTH_REGISTER_MAX_PENDING_PER_IP", DefaultOAuthRegisterMaxPendingIP),
		ExchangeRateLimit:       positiveInt(getenv, "OAUTH_EXCHANGE_RATE_LIMIT", DefaultOAuthExchangeRateLimit),
		ExchangeRateBurst:       positiveInt(getenv, "OAUTH_EXCHANGE_RATE_BURST", DefaultOAuthExchangeRateBurst),
		ExchangeFailureLimit:    positiveInt(getenv, "OAUTH_EXCHANGE_FAILURE_LIMIT", DefaultOAuthExchangeFailureRate),
		ExchangeFailureBurst:    positiveInt(getenv, "OAUTH_EXCHANGE_FAILURE_BURST", DefaultOAuthExchangeFailureBurst),
	}
	if on, ok := parseSwitch(getenv("OAUTH_SERVER_ENABLED")); ok {
		c.Enabled = on
	} else {
		c.problems = append(c.problems, "OAUTH_SERVER_ENABLED is not one of true/false, 1/0, yes/no, on/off; the OAuth authorization server stays on")
	}

	issuer, err := oauthurl.Canonicalize(baseURL)
	if err != nil {
		c.problems = append(c.problems, "BASE_URL is not a valid absolute http(s) URL without query or fragment; the OAuth authorization server is off")
		c.Enabled = false
	} else {
		c.Issuer = issuer
		if u, perr := url.Parse(issuer); perr == nil && u.Scheme == "http" && !oauthurl.IsLoopbackHost(u.Hostname()) {
			c.insecureIssuer = true
		}
	}

	// An empty secret is simply "remote MCP off": Compose passes every .env
	// variable through, set or not.
	secret := strings.TrimSpace(getenv("OAUTH_MCP_CLIENT_SECRET"))
	previous := strings.TrimSpace(getenv("OAUTH_MCP_CLIENT_SECRET_PREVIOUS"))
	if secret != "" {
		if !validClientSecret(secret) {
			c.problems = append(c.problems, "OAUTH_MCP_CLIENT_SECRET is malformed (needs at least 32 characters from A-Z, a-z, 0-9, _ and -); remote MCP is off")
		} else {
			c.ClientSecrets = append(c.ClientSecrets, secret)
			if previous != "" {
				if validClientSecret(previous) {
					c.ClientSecrets = append(c.ClientSecrets, previous)
				} else {
					c.problems = append(c.problems, "OAUTH_MCP_CLIENT_SECRET_PREVIOUS is malformed (needs at least 32 characters from A-Z, a-z, 0-9, _ and -); it is ignored")
				}
			}
		}
	}

	if len(c.ClientSecrets) > 0 && c.Issuer != "" {
		raw := strings.TrimSpace(getenv("OAUTH_MCP_RESOURCE_URL"))
		if raw == "" {
			c.MCPResource = c.Issuer + "/mcp"
		} else if res, err := oauthurl.Canonicalize(raw); err != nil {
			c.problems = append(c.problems, "OAUTH_MCP_RESOURCE_URL is not a valid absolute http(s) URL; remote MCP is off")
			c.ClientSecrets = nil
		} else if res == c.Issuer || res == c.Issuer+"/api" {
			// A connector token for the MCP resource must never be a token
			// the API (or anything at the issuer itself) accepts.
			c.problems = append(c.problems, "OAUTH_MCP_RESOURCE_URL names the API resource or the issuer itself; it must be a separate resource such as BASE_URL/mcp; remote MCP is off")
			c.ClientSecrets = nil
		} else {
			c.MCPResource = res
		}
	}
	return c
}

// LogStartup logs the OAuth server's state: the configuration problems at
// error, then "oauth: authorization server on" (issuer) or "... off", and
// "oauth: remote mcp on" (resource, secrets) or "... off".
func (c *OAuthConfig) LogStartup(logger zerolog.Logger) {
	for _, p := range c.problems {
		logger.Error().Msg("oauth: " + p)
	}
	if c.Enabled {
		logger.Info().Bool("enabled", true).Str("issuer", c.Issuer).Msg("oauth: authorization server on")
		if c.insecureIssuer {
			logger.Warn().Str("issuer", c.Issuer).Msg("oauth: issuer is not https")
		}
	} else {
		logger.Info().Bool("enabled", false).Msg("oauth: authorization server off")
	}
	if c.RemoteMCPEnabled() {
		logger.Info().Str("resource", c.MCPResource).Int("secrets", len(c.ClientSecrets)).Msg("oauth: remote mcp on")
	} else {
		logger.Info().Msg("oauth: remote mcp off")
	}
}

// parseSwitch reads an on/off variable: empty is on (the default), and
// true/1/yes/on and false/0/no/off in any case. ok is false for anything
// else.
func parseSwitch(raw string) (on, ok bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "true", "1", "yes", "on":
		return true, true
	case "false", "0", "no", "off":
		return false, true
	}
	return true, false
}

// ParseTrustedProxyHops parses TRUSTED_PROXY_HOPS: empty means 1, otherwise
// an integer of at least 1.
func ParseTrustedProxyHops(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 1, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("must be an integer of at least 1, got %q", raw)
	}
	return n, nil
}

// ParseTrustedProxies parses a comma-separated list of CIDRs (a bare IP is
// taken as a single-address range).
func ParseTrustedProxies(raw string) ([]*net.IPNet, error) {
	var out []*net.IPNet
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if !strings.Contains(part, "/") {
			ip := net.ParseIP(part)
			if ip == nil {
				return nil, fmt.Errorf("invalid address %q", part)
			}
			bits := 128
			if ip.To4() != nil {
				ip = ip.To4()
				bits = 32
			}
			out = append(out, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
			continue
		}
		_, n, err := net.ParseCIDR(part)
		if err != nil {
			return nil, fmt.Errorf("invalid CIDR %q", part)
		}
		out = append(out, n)
	}
	return out, nil
}

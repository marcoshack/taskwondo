package main

import (
	"fmt"
	"io"
	"runtime"
	"strings"
)

// version is the build's version, set with
// -ldflags "-X main.version=<version>". It names the binary in the MCP
// handshake and in the User-Agent, which Connected apps shows per session.
var version = "dev"

// userAgent is sent on every request this binary makes.
func userAgent() string {
	return "taskwondo-mcp/" + version + " (" + runtime.GOOS + ")"
}

// secret holds a credential (API key, access or refresh token, client secret).
// Every fmt verb prints only its prefix, so a token can't reach a log line or a
// tool result through a formatted value. encoding/json still writes the value,
// which is what the token file needs.
type secret string

func (s secret) String() string { return redactSecret(string(s)) }

func (s secret) GoString() string { return redactSecret(string(s)) }

func (s secret) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, redactSecret(string(s))) }

// redactSecret keeps a recognisable prefix and drops the rest.
func redactSecret(v string) string {
	if v == "" {
		return ""
	}
	for _, prefix := range []string{refreshTokenPrefix, accessTokenPrefix, apiKeyPrefix} {
		if strings.HasPrefix(v, prefix) {
			return prefix + "…"
		}
	}
	return "…"
}

const (
	accessTokenPrefix  = "twko_"
	refreshTokenPrefix = "twkor_"
	apiKeyPrefix       = "twk_"
)

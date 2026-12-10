package service

import (
	"context"
	"encoding/json"
	"strings"
	"time"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/marcoshack/taskwondo/internal/model"
	"github.com/marcoshack/taskwondo/internal/oauthurl"
)

// Registration bounds. A never-consented dynamic client lives
// PendingDynamicClientTTL (the cleanup worker deletes it after that), at most
// DefaultRegisterMaxPending of them at once (OAUTH_REGISTER_MAX_PENDING) and
// DefaultRegisterMaxPendingPerIP from one address
// (OAUTH_REGISTER_MAX_PENDING_PER_IP), and a client's redirect URIs total at
// most maxRegisteredRedirectBytes.
const (
	maxRegisteredRedirectURIs      = 10
	maxRegisteredRedirectBytes     = 4096
	PendingDynamicClientTTL        = 24 * time.Hour
	DefaultRegisterMaxPending      = 10000
	DefaultRegisterMaxPendingPerIP = 50
	registerFullRetryAfter         = 600
)

// RegisterRequest is an RFC 7591 registration body; other fields are ignored.
type RegisterRequest struct {
	ClientName   string
	RedirectURIs []string
}

// Register creates a dynamic client for the MCP resource. The caller must
// check RemoteMCPEnabled first. ip, the caller's address as the OAuth limiter
// keys it, is recorded for abuse triage and caps registrations per address.
func (s *OAuthServerService) Register(ctx context.Context, req RegisterRequest, ip string) (*model.OAuthClient, error) {
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > maxRegisteredRedirectURIs {
		return nil, oauthErr(400, "invalid_redirect_uri", "between one and ten redirect_uris are required")
	}
	seen := map[string]bool{}
	var uris []string
	total := 0
	for _, raw := range req.RedirectURIs {
		ru, err := oauthurl.ParseRedirectURI(raw)
		if err != nil {
			return nil, oauthErr(400, "invalid_redirect_uri", "redirect_uri is not acceptable: "+err.Error())
		}
		if ru.Scheme != "https" && !ru.Loopback() {
			return nil, oauthErr(400, "invalid_redirect_uri", "redirect_uri must be https, or http on a loopback host")
		}
		if !seen[raw] {
			seen[raw] = true
			uris = append(uris, raw)
			total += len(raw)
		}
	}
	if total > maxRegisteredRedirectBytes {
		return nil, oauthErr(400, "invalid_redirect_uri", "redirect_uris may total at most 4096 bytes")
	}

	// A cap per address on clients nobody has consented to yet, checked
	// first so that one address cannot fill the global cap below and lock
	// every new connector sign-up out for a day.
	cutoff := s.now().Add(-PendingDynamicClientTTL)
	if ip != "" {
		fromIP, err := s.repo.CountPendingDynamicClientsFromIP(ctx, ip, cutoff)
		if err != nil {
			return nil, storageErr("counting pending oauth clients for an address", err)
		}
		if fromIP >= s.registerMaxPendingPerIP() {
			log.Ctx(ctx).Warn().Int("pending", fromIP).Str("ip", ip).Msg("oauth: registration refused, too many never-consented clients from one address")
			return nil, &OAuthError{Status: 503, Code: "temporarily_unavailable", RetryAfter: registerFullRetryAfter}
		}
	}

	// A global cap on clients nobody has consented to yet, so a flood of
	// registrations from many addresses cannot grow the table without
	// bound. The counts and the insert are not atomic: the caps are bounds,
	// not exact limits.
	pending, err := s.repo.CountPendingDynamicClients(ctx, cutoff)
	if err != nil {
		return nil, storageErr("counting pending oauth clients", err)
	}
	if pending >= s.registerMaxPending() {
		log.Ctx(ctx).Warn().Int("pending", pending).Msg("oauth: registration refused, too many never-consented clients")
		return nil, &OAuthError{Status: 503, Code: "temporarily_unavailable", RetryAfter: registerFullRetryAfter}
	}

	id, err := randomHex(16)
	if err != nil {
		return nil, err
	}
	var regIP *string
	if ip != "" {
		regIP = &ip
	}
	client := &model.OAuthClient{
		ID:                model.OAuthDynamicClientPrefix + id,
		ClientName:        s.registeredName(ctx, req.ClientName),
		ClientType:        model.OAuthClientPublic,
		FirstParty:        false,
		RedirectURIs:      uris,
		AllowedResources:  []string{model.OAuthResourceMCP},
		AllowedScopes:     []string{model.OAuthScope},
		AllowedGrantTypes: []string{model.OAuthGrantAuthorizationCode, model.OAuthGrantRefreshToken},
		RegisteredByIP:    regIP,
	}
	if err := s.repo.CreateClient(ctx, client); err != nil {
		return nil, storageErr("registering oauth client", err)
	}
	return client, nil
}

func (s *OAuthServerService) registerMaxPending() int {
	if s.cfg.RegisterMaxPending > 0 {
		return s.cfg.RegisterMaxPending
	}
	return DefaultRegisterMaxPending
}

func (s *OAuthServerService) registerMaxPendingPerIP() int {
	if s.cfg.RegisterMaxPendingPerIP > 0 {
		return s.cfg.RegisterMaxPendingPerIP
	}
	return DefaultRegisterMaxPendingPerIP
}

// SanitizeClientName strips Unicode control and format characters (bidi
// overrides and zero-width characters included), trims, and cuts the name
// to 100 characters.
func SanitizeClientName(name string) string {
	var b strings.Builder
	for _, r := range name {
		if unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) || r == unicode.ReplacementChar {
			continue
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	out = truncateRunes(out, oauthClientNameMax)
	return strings.TrimSpace(out)
}

// registeredName applies the naming rules: a sanitised name, "MCP client"
// when empty, and "MCP client" for any name that could pass for a Taskwondo
// app or for this instance's brand.
func (s *OAuthServerService) registeredName(ctx context.Context, requested string) string {
	name := SanitizeClientName(requested)
	if name == "" {
		return oauthDefaultName
	}
	lower := strings.ToLower(name)
	if strings.Contains(lower, "taskwondo") {
		return oauthDefaultName
	}
	for _, reserved := range []string{model.OAuthClientMCP, model.OAuthClientMCPRemote} {
		if lower == reserved {
			return oauthDefaultName
		}
	}
	if brand := s.brandName(ctx); len([]rune(brand)) >= 3 && strings.Contains(lower, strings.ToLower(brand)) {
		return oauthDefaultName
	}
	return name
}

func (s *OAuthServerService) brandName(ctx context.Context) string {
	if s.settings == nil {
		return ""
	}
	setting, err := s.settings.Get(ctx, "brand_name")
	if err != nil {
		if err != model.ErrNotFound {
			log.Ctx(ctx).Warn().Err(err).Msg("reading brand name for client registration")
		}
		return ""
	}
	var name string
	if err := json.Unmarshal(setting.Value, &name); err != nil {
		return ""
	}
	return strings.TrimSpace(SanitizeClientName(name))
}

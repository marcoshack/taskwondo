package service

import (
	"context"
	"encoding/json"
	"strings"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/marcoshack/taskwondo/internal/model"
	"github.com/marcoshack/taskwondo/internal/oauthurl"
)

const maxRegisteredRedirectURIs = 10

// RegisterRequest is an RFC 7591 registration body; other fields are ignored.
type RegisterRequest struct {
	ClientName   string
	RedirectURIs []string
}

// Register creates a dynamic client for the MCP resource. The caller must
// check RemoteMCPEnabled first. ip is recorded for abuse triage.
func (s *OAuthServerService) Register(ctx context.Context, req RegisterRequest, ip string) (*model.OAuthClient, error) {
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > maxRegisteredRedirectURIs {
		return nil, oauthErr(400, "invalid_redirect_uri", "between one and ten redirect_uris are required")
	}
	seen := map[string]bool{}
	var uris []string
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
		}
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

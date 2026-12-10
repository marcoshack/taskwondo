package service

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/marcoshack/taskwondo/internal/model"
	"github.com/marcoshack/taskwondo/internal/oauthurl"
)

// AuthorizeRequest carries the authorization request parameters, from the
// consent page's query (GET) or body (POST).
type AuthorizeRequest struct {
	ClientID            string
	RedirectURI         string
	ResponseType        string
	State               string
	CodeChallenge       string
	CodeChallengeMethod string
	Scope               string
	Resource            string
	// UserID is, on the decision only, the id of the user the consent page
	// displayed. It must be the caller's: a sign-in as someone else in
	// another tab must not turn an Allow given for one account into a grant
	// for another.
	UserID string
	// Duplicated lists parameter names that appeared more than once.
	Duplicated []string
}

// AuthorizeCheck is the outcome of a successful step-1 validation.
type AuthorizeCheck struct {
	Client       *model.OAuthClient
	RedirectURI  string
	RedirectHost string
	Loopback     bool
	Scope        string
	Resource     string
	// RedirectError is set for a step-2 failure: the client is told through
	// its redirect URI, and RedirectTo carries the full URL.
	RedirectError string
	RedirectTo    string
}

// Error keys of the consent routes.
const (
	errKeyServerDisabled         = "oauth_server_disabled"
	errKeyRequiresWebSession     = "oauth_requires_web_session"
	errKeyPasswordChangeRequired = "oauth_password_change_required"
	errKeyAccountDisabled        = "oauth_account_disabled"
	errKeyInvalidClient          = "oauth_invalid_client"
	errKeyInvalidRedirectURI     = "oauth_invalid_redirect_uri"
	errKeyAccountChanged         = "oauth_account_changed"
)

// checkDecisionUser makes sure the decision is for the account the consent
// page showed.
func checkDecisionUser(info *model.AuthInfo, shown string) error {
	shown = strings.TrimSpace(shown)
	if shown == "" {
		return fmt.Errorf("user_id is required: %w", model.ErrValidation)
	}
	id, err := uuid.Parse(shown)
	if err != nil {
		return fmt.Errorf("user_id is not a valid id: %w", model.ErrValidation)
	}
	if id != info.UserID {
		return model.NewKeyedError(model.ErrConflict, errKeyAccountChanged,
			"you signed in as a different account in another tab; reload this page to continue", nil)
	}
	return nil
}

// checkPrincipal enforces who may consent: a web session of an active user
// who does not have to change their password first.
func (s *OAuthServerService) checkPrincipal(ctx context.Context, info *model.AuthInfo) error {
	if !s.cfg.Enabled {
		return model.NewKeyedError(model.ErrNotFound, errKeyServerDisabled, "browser sign-in for apps is turned off on this server", nil)
	}
	if info == nil || !info.IsWebSession() {
		return model.NewKeyedError(model.ErrForbidden, errKeyRequiresWebSession, "this action requires a web session", nil)
	}
	user, err := s.users.GetByID(ctx, info.UserID)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			return model.NewKeyedError(model.ErrForbidden, errKeyAccountDisabled, "account is disabled", nil)
		}
		return fmt.Errorf("reading user: %w", err)
	}
	if !user.IsActive {
		return model.NewKeyedError(model.ErrForbidden, errKeyAccountDisabled, "account is disabled", nil)
	}
	if info.ForcePasswordChange || user.ForcePasswordChange {
		return model.NewKeyedError(model.ErrForbidden, errKeyPasswordChangeRequired, "change your password before connecting an app", nil)
	}
	return nil
}

func (s *OAuthServerService) checkAuthorize(ctx context.Context, req AuthorizeRequest) (*AuthorizeCheck, error) {
	// Step 1: never redirect on an unknown client or a redirect URI that does
	// not match one registered for it.
	if containsString(req.Duplicated, "client_id") || req.ClientID == "" {
		return nil, model.NewKeyedError(model.ErrValidation, errKeyInvalidClient, "unknown client", nil)
	}
	client, err := s.repo.GetClient(ctx, req.ClientID)
	if errors.Is(err, model.ErrNotFound) {
		return nil, model.NewKeyedError(model.ErrValidation, errKeyInvalidClient, "unknown client", nil)
	}
	if err != nil {
		return nil, fmt.Errorf("reading oauth client: %w", err)
	}
	if containsString(req.Duplicated, "redirect_uri") {
		return nil, model.NewKeyedError(model.ErrValidation, errKeyInvalidRedirectURI, "redirect_uri does not match the client", nil)
	}
	ru, err := oauthurl.ParseRedirectURI(req.RedirectURI)
	if err != nil || !oauthurl.MatchRedirectURI(req.RedirectURI, client.RedirectURIs) {
		return nil, model.NewKeyedError(model.ErrValidation, errKeyInvalidRedirectURI, "redirect_uri does not match the client", nil)
	}

	check := &AuthorizeCheck{
		Client:       client,
		RedirectURI:  req.RedirectURI,
		RedirectHost: ru.Host,
		Loopback:     ru.Loopback(),
	}

	// Step 2: everything else goes back to the client with error, state, iss.
	fail := func(code string) (*AuthorizeCheck, error) {
		check.RedirectError = code
		params := url.Values{"error": {code}, "iss": {s.cfg.Issuer}}
		if req.State != "" && len(req.State) <= oauthStateMax && !containsString(req.Duplicated, "state") {
			params.Set("state", req.State)
		}
		check.RedirectTo = oauthurl.AppendQuery(req.RedirectURI, params)
		return check, nil
	}
	for _, p := range req.Duplicated {
		if p != "client_id" && p != "redirect_uri" {
			return fail("invalid_request")
		}
	}
	if req.ResponseType != "code" {
		return fail("unsupported_response_type")
	}
	if req.CodeChallengeMethod != "S256" || !validCodeChallenge(req.CodeChallenge) {
		return fail("invalid_request")
	}
	if req.State == "" || len(req.State) > oauthStateMax {
		return fail("invalid_request")
	}
	scope, ok := s.consentScope(client, req.Scope)
	if !ok {
		return fail("invalid_scope")
	}
	resource, ok := s.requestedResource(client, req.Resource)
	if !ok {
		return fail("invalid_target")
	}
	if !client.AllowsGrantType(model.OAuthGrantAuthorizationCode) {
		return fail("unauthorized_client")
	}
	check.Scope = scope
	check.Resource = resource
	return check, nil
}

// consentScope applies the scope rules: a first-party client's scope must be
// within its allowed scopes (invalid_scope otherwise); a dynamic client's is
// filtered, never refused. An absent scope means every allowed scope.
func (s *OAuthServerService) consentScope(client *model.OAuthClient, requested string) (string, bool) {
	var out []string
	for _, sc := range splitScope(requested) {
		if containsString(client.AllowedScopes, sc) {
			if !containsString(out, sc) {
				out = append(out, sc)
			}
			continue
		}
		if client.FirstParty {
			return "", false
		}
	}
	if len(out) == 0 {
		out = append(out, client.AllowedScopes...)
	}
	if len(out) == 0 {
		return "", false
	}
	return strings.Join(out, " "), true
}

// requestedResource resolves the resource a client asks for: absent means the
// client's default (its first allowed resource); present must canonicalise to
// one the client may request.
func (s *OAuthServerService) requestedResource(client *model.OAuthClient, requested string) (string, bool) {
	if requested == "" {
		if len(client.AllowedResources) == 0 {
			return "", false
		}
		r := s.resolveResource(client.AllowedResources[0])
		return r, r != ""
	}
	canon, err := oauthurl.Canonicalize(requested)
	if err != nil {
		return "", false
	}
	for _, name := range client.AllowedResources {
		if r := s.resolveResource(name); r != "" && r == canon {
			return r, true
		}
	}
	return "", false
}

// validCodeChallenge accepts 43 to 128 base64url characters (S256 output is 43).
func validCodeChallenge(c string) bool {
	if len(c) < 43 || len(c) > 128 {
		return false
	}
	for i := 0; i < len(c); i++ {
		ch := c[i]
		if !(ch >= 'A' && ch <= 'Z') && !(ch >= 'a' && ch <= 'z') && !(ch >= '0' && ch <= '9') && ch != '-' && ch != '_' {
			return false
		}
	}
	return true
}

// validCodeVerifier applies RFC 7636 section 4.1: 43 to 128 unreserved characters.
func validCodeVerifier(v string) bool {
	if len(v) < 43 || len(v) > 128 {
		return false
	}
	for i := 0; i < len(v); i++ {
		ch := v[i]
		if !(ch >= 'A' && ch <= 'Z') && !(ch >= 'a' && ch <= 'z') && !(ch >= '0' && ch <= '9') &&
			ch != '-' && ch != '.' && ch != '_' && ch != '~' {
			return false
		}
	}
	return true
}

// AuthorizeInfo validates an authorization request for the consent page,
// without side effects.
func (s *OAuthServerService) AuthorizeInfo(ctx context.Context, info *model.AuthInfo, req AuthorizeRequest) (*AuthorizeCheck, error) {
	if err := s.checkPrincipal(ctx, info); err != nil {
		return nil, err
	}
	return s.checkAuthorize(ctx, req)
}

// Authorize records the user's decision and returns where to send the
// browser: the client's redirect URI with a code, or with an error.
func (s *OAuthServerService) Authorize(ctx context.Context, info *model.AuthInfo, req AuthorizeRequest, allow bool) (string, error) {
	if err := s.checkPrincipal(ctx, info); err != nil {
		return "", err
	}
	if err := checkDecisionUser(info, req.UserID); err != nil {
		return "", err
	}
	check, err := s.checkAuthorize(ctx, req)
	if err != nil {
		return "", err
	}
	if check.RedirectError != "" {
		return check.RedirectTo, nil
	}
	if !allow {
		return oauthurl.AppendQuery(req.RedirectURI, url.Values{
			"error": {"access_denied"}, "state": {req.State}, "iss": {s.cfg.Issuer},
		}), nil
	}

	grant, err := s.repo.UpsertLiveGrant(ctx, &model.OAuthGrant{
		ID:       uuid.New(),
		UserID:   info.UserID,
		ClientID: check.Client.ID,
		Resource: check.Resource,
		Scope:    check.Scope,
	})
	if err != nil {
		return "", fmt.Errorf("recording oauth grant: %w", err)
	}
	code, err := randomHex(32)
	if err != nil {
		return "", err
	}
	if err := s.repo.CreateCode(ctx, &model.OAuthAuthorizationCode{
		CodeHash:      HashOAuthSecret(code),
		GrantID:       grant.ID,
		RedirectURI:   req.RedirectURI,
		CodeChallenge: req.CodeChallenge,
		Resource:      check.Resource,
		Scope:         check.Scope,
		ExpiresAt:     s.now().Add(OAuthCodeTTL),
	}); err != nil {
		return "", fmt.Errorf("storing oauth code: %w", err)
	}
	return oauthurl.AppendQuery(req.RedirectURI, url.Values{
		"code": {code}, "state": {req.State}, "iss": {s.cfg.Issuer},
	}), nil
}

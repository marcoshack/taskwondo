package service

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
	"golang.org/x/time/rate"

	"github.com/marcoshack/taskwondo/internal/model"
	"github.com/marcoshack/taskwondo/internal/oauthurl"
)

// TokenRequest is a token-endpoint request, already parsed from the form.
type TokenRequest struct {
	// AuthorizationHeader is the raw Authorization header ("" when absent).
	AuthorizationHeader string
	GrantType           string
	ClientID            string
	Code                string
	RedirectURI         string
	CodeVerifier        string
	Resource            string
	RefreshToken        string
	SubjectToken        string
	SubjectTokenType    string
	Audience            string
	Scope               string
	RequestedTokenType  string
	ActorToken          string
	ActorTokenType      string
	UserAgent           string
	// ScopeSet is true when the form carried a scope parameter, even empty.
	ScopeSet bool
	// Duplicated lists form parameters that appeared more than once.
	Duplicated []string
}

// TokenResponse is a successful token-endpoint answer.
type TokenResponse struct {
	AccessToken     string `json:"access_token"`
	IssuedTokenType string `json:"issued_token_type,omitempty"`
	TokenType       string `json:"token_type"`
	ExpiresIn       int    `json:"expires_in"`
	RefreshToken    string `json:"refresh_token,omitempty"`
	Scope           string `json:"scope"`
}

func decodeBase64Std(s string) (string, error) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// tokenClient is the authenticated (or identified, for public clients) caller.
type tokenClient struct {
	id           string
	confidential bool // client_secret_basic verified
}

// authenticateClient applies the token endpoint's client authentication
// rules. Basic credentials are checked first, whatever the grant type, and the
// confidential client's secret is verified before any storage read.
func (s *OAuthServerService) authenticateClient(req *TokenRequest) (*tokenClient, *OAuthError) {
	if req.AuthorizationHeader != "" {
		if !s.RemoteMCPEnabled() {
			return nil, errInvalidClient()
		}
		id, secret, ok := ParseBasicAuth(req.AuthorizationHeader)
		if !ok {
			return nil, errInvalidClient()
		}
		if req.ClientID != "" && req.ClientID != id {
			return nil, errInvalidClient()
		}
		if id == model.OAuthClientMCPRemote {
			if !s.VerifyClientSecret(secret) {
				return nil, errInvalidClient()
			}
			return &tokenClient{id: id, confidential: true}, nil
		}
		if secret != "" {
			// A public client presenting a secret, or an unknown client.
			return nil, errInvalidClient()
		}
		return &tokenClient{id: id}, nil
	}
	if req.ClientID == "" || req.ClientID == model.OAuthClientMCPRemote {
		return nil, errInvalidClient()
	}
	return &tokenClient{id: req.ClientID}, nil
}

func (s *OAuthServerService) knownGrantType(gt string) bool {
	switch gt {
	case model.OAuthGrantAuthorizationCode, model.OAuthGrantRefreshToken:
		return true
	case model.OAuthGrantTokenExchange:
		return s.RemoteMCPEnabled()
	}
	return false
}

// Token handles POST /oauth/token. A protocol failure is an *OAuthError;
// anything else is a storage failure (ErrOAuthStorage).
func (s *OAuthServerService) Token(ctx context.Context, req TokenRequest) (*TokenResponse, error) {
	client, oerr := s.authenticateClient(&req)
	if oerr != nil {
		return nil, oerr
	}
	if client.confidential {
		resp, err := s.confidentialToken(ctx, &req)
		var oe *OAuthError
		if errors.As(err, &oe) && oe.Status != 429 && !(oe.Code == "invalid_request" && oe.Description == SubjectTokenInvalid) {
			// Every refusal other than a refused subject spends the global
			// failure budget; a server error spends nothing.
			if retry, ok := s.budget.allowFailure(); !ok {
				return nil, errTemporarilyUnavailable(retry)
			}
		}
		return resp, err
	}
	if !s.knownGrantType(req.GrantType) {
		return nil, errUnsupportedGrantType()
	}
	if req.GrantType == model.OAuthGrantTokenExchange {
		// Token exchange always needs the confidential client's secret.
		return nil, errInvalidClient()
	}
	if len(req.Duplicated) > 0 {
		return nil, errInvalidRequest("parameters must not be repeated")
	}
	c, err := s.repo.GetClient(ctx, client.id)
	if errors.Is(err, model.ErrNotFound) {
		return nil, errInvalidClient()
	}
	if err != nil {
		return nil, storageErr("reading oauth client", err)
	}
	if c.ClientType != model.OAuthClientPublic {
		return nil, errInvalidClient()
	}
	if !c.AllowsGrantType(req.GrantType) {
		return nil, errUnauthorizedClient()
	}
	switch req.GrantType {
	case model.OAuthGrantAuthorizationCode:
		return s.redeemCode(ctx, c, &req)
	default:
		return s.refresh(ctx, c, &req)
	}
}

func (s *OAuthServerService) confidentialToken(ctx context.Context, req *TokenRequest) (*TokenResponse, error) {
	if len(req.Duplicated) > 0 {
		return nil, errInvalidRequest("parameters must not be repeated")
	}
	if !s.knownGrantType(req.GrantType) {
		return nil, errUnsupportedGrantType()
	}
	if req.GrantType != model.OAuthGrantTokenExchange {
		return nil, errUnauthorizedClient()
	}
	return s.exchange(ctx, req)
}

// issuePair creates an access and a refresh token in a session.
func (s *OAuthServerService) issuePair(ctx context.Context, tx OAuthServerTx, sessionID uuid.UUID, resource, scope string, now time.Time) (*TokenResponse, error) {
	access, err := randomHex(32)
	if err != nil {
		return nil, err
	}
	refresh, err := randomHex(32)
	if err != nil {
		return nil, err
	}
	access = model.OAuthAccessTokenPrefix + access
	refresh = model.OAuthRefreshTokenPrefix + refresh
	if err := tx.InsertToken(ctx, &model.OAuthToken{
		TokenHash: HashOAuthSecret(access), Kind: model.OAuthTokenKindAccess, SessionID: sessionID,
		Resource: resource, Scope: scope, ExpiresAt: now.Add(OAuthAccessTokenTTL), CreatedAt: now,
	}); err != nil {
		return nil, storageErr("issuing access token", err)
	}
	if err := tx.InsertToken(ctx, &model.OAuthToken{
		TokenHash: HashOAuthSecret(refresh), Kind: model.OAuthTokenKindRefresh, SessionID: sessionID,
		Resource: resource, Scope: scope, ExpiresAt: now.Add(OAuthRefreshTokenTTL), CreatedAt: now,
	}); err != nil {
		return nil, storageErr("issuing refresh token", err)
	}
	return &TokenResponse{
		AccessToken:  access,
		TokenType:    "Bearer",
		ExpiresIn:    int(OAuthAccessTokenTTL.Seconds()),
		RefreshToken: refresh,
		Scope:        scope,
	}, nil
}

func truncateRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// pkceS256 checks base64url(SHA-256(verifier)) == challenge in constant time.
func pkceS256(verifier, challenge string) bool {
	sum := sha256.Sum256([]byte(verifier))
	got := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(got), []byte(challenge)) == 1
}

// redeemCode handles grant_type=authorization_code.
func (s *OAuthServerService) redeemCode(ctx context.Context, client *model.OAuthClient, req *TokenRequest) (*TokenResponse, error) {
	if req.Code == "" || req.RedirectURI == "" || req.CodeVerifier == "" {
		return nil, errInvalidRequest("code, redirect_uri and code_verifier are required")
	}
	if !validCodeVerifier(req.CodeVerifier) {
		return nil, errInvalidRequest("code_verifier is malformed")
	}
	if len(req.Code) != 64 || !isLowerHex(req.Code) {
		return nil, errInvalidGrant("invalid authorization code")
	}
	// A resource that does not parse is a mismatch, checked (and the code
	// burned) in the transaction like any other.
	var resource string
	resourceBad := false
	if req.Resource != "" {
		canon, err := oauthurl.Canonicalize(req.Resource)
		resource, resourceBad = canon, err != nil
	}
	codeHash := HashOAuthSecret(req.Code)
	now := s.now()

	var resp *TokenResponse
	var refusal *OAuthError
	err := s.repo.InTx(ctx, func(tx OAuthServerTx) error {
		code, err := tx.LockCode(ctx, codeHash)
		if errors.Is(err, model.ErrNotFound) {
			refusal = errInvalidGrant("invalid authorization code")
			return nil
		}
		if err != nil {
			return storageErr("locking oauth code", err)
		}
		if code.RedeemedAt != nil {
			// Reuse. A code that produced a session is evidence the code
			// leaked: revoke that session. A burned code produced nothing.
			if code.SessionID != nil {
				if err := tx.RevokeSession(ctx, *code.SessionID, now); err != nil && !errors.Is(err, model.ErrNotFound) {
					return storageErr("revoking session of reused code", err)
				}
				log.Ctx(ctx).Warn().Str("grantID", code.GrantID.String()).Msg("oauth authorization code reused; session revoked")
			}
			refusal = errInvalidGrant("invalid authorization code")
			return nil
		}
		if !now.Before(code.ExpiresAt) {
			refusal = errInvalidGrant("authorization code expired")
			return nil
		}
		st, err := tx.GetGrantState(ctx, code.GrantID)
		if err != nil {
			return storageErr("reading oauth grant", err)
		}
		// Every failed check burns the code: it is never redeemable after a
		// wrong guess at any of its bindings.
		burnWith := func(e *OAuthError) error {
			if err := tx.BurnCode(ctx, codeHash, now); err != nil {
				return storageErr("burning oauth code", err)
			}
			refusal = e
			return nil
		}
		burn := func(desc string) error { return burnWith(errInvalidGrant(desc)) }
		if st.Grant.ClientID != client.ID {
			return burn("invalid authorization code")
		}
		if req.RedirectURI != code.RedirectURI {
			return burn("redirect_uri does not match")
		}
		if !pkceS256(req.CodeVerifier, code.CodeChallenge) {
			return burn("code_verifier does not match")
		}
		if st.Grant.RevokedAt != nil || !st.UserActive {
			return burn("grant is no longer valid")
		}
		if resourceBad || (resource != "" && resource != code.Resource) {
			return burnWith(errInvalidTarget("resource does not match the authorization"))
		}
		sess := &model.OAuthSession{
			ID:         uuid.New(),
			GrantID:    code.GrantID,
			Scope:      code.Scope,
			UserAgent:  truncateRunes(req.UserAgent, oauthUserAgentMax),
			CreatedAt:  now,
			LastUsedAt: &now,
		}
		if err := tx.CreateSession(ctx, sess); err != nil {
			return storageErr("creating oauth session", err)
		}
		if err := tx.MarkCodeRedeemed(ctx, codeHash, sess.ID, now); err != nil {
			return storageErr("redeeming oauth code", err)
		}
		r, err := s.issuePair(ctx, tx, sess.ID, code.Resource, code.Scope, now)
		if err != nil {
			return err
		}
		if err := tx.TouchSession(ctx, sess.ID, code.GrantID, now); err != nil {
			return storageErr("touching oauth grant", err)
		}
		resp = r
		return nil
	})
	if err != nil {
		return nil, ensureStorage(err)
	}
	if refusal != nil {
		return nil, refusal
	}
	return resp, nil
}

// refresh handles grant_type=refresh_token.
func (s *OAuthServerService) refresh(ctx context.Context, client *model.OAuthClient, req *TokenRequest) (*TokenResponse, error) {
	if req.RefreshToken == "" {
		return nil, errInvalidRequest("refresh_token is required")
	}
	if !wellFormed(req.RefreshToken, model.OAuthRefreshTokenPrefix) {
		return nil, errInvalidGrant("invalid refresh token")
	}
	var resource string
	if req.Resource != "" {
		canon, err := oauthurl.Canonicalize(req.Resource)
		if err != nil {
			return nil, errInvalidTarget("resource is not one this client may request")
		}
		resource = canon
	}
	hash := HashOAuthSecret(req.RefreshToken)
	now := s.now()

	var resp *TokenResponse
	var refusal *OAuthError
	err := s.repo.InTx(ctx, func(tx OAuthServerTx) error {
		st, err := tx.LockTokenState(ctx, hash)
		if errors.Is(err, model.ErrNotFound) {
			refusal = errInvalidGrant("invalid refresh token")
			return nil
		}
		if err != nil {
			return storageErr("locking oauth refresh token", err)
		}
		if st.Token.Kind != model.OAuthTokenKindRefresh || st.Grant.ClientID != client.ID {
			refusal = errInvalidGrant("invalid refresh token")
			return nil
		}
		if st.Token.RotatedAt != nil {
			// Within the grace window a second presentation is a benign race
			// (two processes refreshing at once): refuse without revoking.
			// After it, the token is being replayed: sign the session out.
			if now.Sub(*st.Token.RotatedAt) >= OAuthRefreshGrace && st.Session.RevokedAt == nil {
				if err := tx.RevokeSession(ctx, st.Session.ID, now); err != nil && !errors.Is(err, model.ErrNotFound) {
					return storageErr("revoking replayed session", err)
				}
				log.Ctx(ctx).Warn().Str("grantID", st.Grant.ID.String()).Str("clientID", st.Client.ID).
					Msg("oauth refresh token replayed; session revoked")
			}
			refusal = errInvalidGrant("refresh token already used")
			return nil
		}
		switch {
		case st.Token.RevokedAt != nil, st.Session.RevokedAt != nil, st.Grant.RevokedAt != nil:
			refusal = errInvalidGrant("refresh token revoked")
			return nil
		case !now.Before(st.Token.ExpiresAt):
			refusal = errInvalidGrant("refresh token expired")
			return nil
		case !st.UserActive:
			refusal = errInvalidGrant("refresh token revoked")
			return nil
		}
		if resource != "" && resource != st.Token.Resource {
			refusal = errInvalidTarget("resource does not match the session")
			return nil
		}
		if err := tx.MarkTokenRotated(ctx, hash, now); err != nil {
			return storageErr("rotating refresh token", err)
		}
		r, err := s.issuePair(ctx, tx, st.Session.ID, st.Token.Resource, st.Token.Scope, now)
		if err != nil {
			return err
		}
		if err := tx.TouchSession(ctx, st.Session.ID, st.Grant.ID, now); err != nil {
			return storageErr("touching oauth session", err)
		}
		resp = r
		return nil
	})
	if err != nil {
		return nil, ensureStorage(err)
	}
	if refusal != nil {
		return nil, refusal
	}
	return resp, nil
}

func ensureStorage(err error) error {
	if errors.Is(err, ErrOAuthStorage) {
		return err
	}
	return storageErr("oauth transaction", err)
}

// exchange handles RFC 8693 token exchange for the confidential client.
func (s *OAuthServerService) exchange(ctx context.Context, req *TokenRequest) (*TokenResponse, error) {
	if req.ActorToken != "" || req.ActorTokenType != "" {
		return nil, errInvalidRequest("actor tokens are not accepted")
	}
	if req.SubjectToken == "" {
		return nil, errInvalidRequest("subject_token is required")
	}
	if req.SubjectTokenType != model.OAuthTokenTypeAccessToken {
		return nil, errInvalidRequest("unsupported subject_token_type")
	}
	if req.RequestedTokenType != "" && req.RequestedTokenType != model.OAuthTokenTypeAccessToken {
		return nil, errInvalidRequest("unsupported requested_token_type")
	}
	api := s.APIResource()
	if req.Resource != "" {
		if canon, err := oauthurl.Canonicalize(req.Resource); err != nil || canon != api {
			return nil, errInvalidTarget("resource is not one this client may request")
		}
	}
	if req.Audience != "" {
		if canon, err := oauthurl.Canonicalize(req.Audience); err != nil || canon != api {
			return nil, errInvalidTarget("audience is not one this client may request")
		}
	}

	now := s.now()
	refuse := func(reason string) (*TokenResponse, error) {
		log.Ctx(ctx).Debug().Str("reason", reason).Msg("token exchange subject refused")
		return nil, errSubjectInvalid()
	}
	if !wellFormed(req.SubjectToken, model.OAuthAccessTokenPrefix) {
		return refuse("malformed")
	}
	subjectHash := HashOAuthSecret(req.SubjectToken)
	st, err := s.repo.GetTokenState(ctx, subjectHash)
	if errors.Is(err, model.ErrNotFound) {
		return refuse("unknown")
	}
	if err != nil {
		return nil, storageErr("reading exchange subject", err)
	}
	switch {
	case st.Token.Kind != model.OAuthTokenKindAccess:
		return refuse("not an access token")
	case st.Token.ParentTokenHash != nil:
		return refuse("already exchanged")
	case st.Token.RevokedAt != nil:
		return refuse("revoked")
	case !now.Before(st.Token.ExpiresAt):
		return refuse("expired")
	case st.Token.Resource != s.cfg.MCPResource:
		return refuse("not bound to the mcp resource")
	case st.Session.RevokedAt != nil:
		return refuse("session revoked")
	case st.Grant.RevokedAt != nil:
		return refuse("grant revoked")
	case !st.UserActive:
		return refuse("user inactive")
	}

	scope := st.Token.Scope
	if req.ScopeSet || req.Scope != "" {
		have := splitScope(st.Token.Scope)
		var out []string
		for _, sc := range splitScope(req.Scope) {
			if !containsString(have, sc) {
				return nil, errInvalidScope("scope exceeds the subject token's")
			}
			if !containsString(out, sc) {
				out = append(out, sc)
			}
		}
		if len(out) == 0 {
			// A scope that is present but empty asks for nothing.
			return nil, errInvalidScope("scope is empty")
		}
		scope = strings.Join(out, " ")
	}

	if retry, ok := s.budget.allowSuccess(st.Grant.ID, now); !ok {
		return nil, errTemporarilyUnavailable(retry)
	}

	token, err := randomHex(32)
	if err != nil {
		return nil, err
	}
	token = model.OAuthAccessTokenPrefix + token
	expires := now.Add(OAuthExchangedMaxTTL)
	if st.Token.ExpiresAt.Before(expires) {
		expires = st.Token.ExpiresAt
	}
	actor := model.OAuthClientMCPRemote
	if err := s.repo.InsertToken(ctx, &model.OAuthToken{
		TokenHash: HashOAuthSecret(token), Kind: model.OAuthTokenKindAccess, SessionID: st.Session.ID,
		Resource: api, Scope: scope, ExpiresAt: expires, CreatedAt: now,
		ActorClientID: &actor, ParentTokenHash: &subjectHash,
	}); err != nil {
		return nil, storageErr("issuing exchanged token", err)
	}
	s.touchSession(ctx, st.Session.ID, st.Grant.ID)

	expiresIn := int(expires.Sub(now).Seconds())
	if expiresIn < 1 {
		expiresIn = 1
	}
	return &TokenResponse{
		AccessToken:     token,
		IssuedTokenType: model.OAuthTokenTypeAccessToken,
		TokenType:       "Bearer",
		ExpiresIn:       expiresIn,
		Scope:           scope,
	}, nil
}

// Revoke implements RFC 7009. It never reveals whether the token existed: the
// only error it returns is a storage failure.
func (s *OAuthServerService) Revoke(ctx context.Context, token, clientID string) error {
	var kind string
	switch {
	case wellFormed(token, model.OAuthRefreshTokenPrefix):
		kind = model.OAuthTokenKindRefresh
	case wellFormed(token, model.OAuthAccessTokenPrefix):
		kind = model.OAuthTokenKindAccess
	default:
		return nil
	}
	hash := HashOAuthSecret(token)
	st, err := s.repo.GetTokenState(ctx, hash)
	if errors.Is(err, model.ErrNotFound) {
		return nil
	}
	if err != nil {
		return storageErr("reading token to revoke", err)
	}
	if st.Token.Kind != kind || (clientID != "" && clientID != st.Client.ID) {
		return nil
	}
	now := s.now()
	if kind == model.OAuthTokenKindRefresh {
		err = s.repo.InTx(ctx, func(tx OAuthServerTx) error {
			return tx.RevokeSession(ctx, st.Session.ID, now)
		})
	} else {
		err = s.repo.RevokeAccessToken(ctx, hash, now)
	}
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		return storageErr("revoking token", err)
	}
	return nil
}

// --- exchange budgets ---

// ExchangeBudget holds the token-exchange budgets: successful exchanges per
// subject grant, and refused exchanges globally.
type ExchangeBudget struct {
	mu        sync.Mutex
	perGrant  map[uuid.UUID]*grantBucket
	limit     rate.Limit
	burst     int
	failures  *rate.Limiter
	failLimit rate.Limit
}

type grantBucket struct {
	l    *rate.Limiter
	seen time.Time
}

// NewExchangeBudget creates the budgets; limits are per minute. A
// non-positive limit falls back to the documented default.
func NewExchangeBudget(perGrantPerMin, perGrantBurst, failPerMin, failBurst int) *ExchangeBudget {
	if perGrantPerMin <= 0 {
		perGrantPerMin = 120
	}
	if perGrantBurst <= 0 {
		perGrantBurst = 30
	}
	if failPerMin <= 0 {
		failPerMin = 600
	}
	if failBurst <= 0 {
		failBurst = 100
	}
	return &ExchangeBudget{
		perGrant:  map[uuid.UUID]*grantBucket{},
		limit:     rate.Limit(float64(perGrantPerMin) / 60),
		burst:     perGrantBurst,
		failLimit: rate.Limit(float64(failPerMin) / 60),
		failures:  rate.NewLimiter(rate.Limit(float64(failPerMin)/60), failBurst),
	}
}

func retryAfter(l rate.Limit) int {
	if l <= 0 {
		return 60
	}
	secs := int(1/float64(l) + 0.999)
	if secs < 1 {
		secs = 1
	}
	return secs
}

func (b *ExchangeBudget) allowSuccess(grantID uuid.UUID, now time.Time) (int, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	gb, ok := b.perGrant[grantID]
	if !ok {
		if len(b.perGrant) >= 10000 {
			for id, v := range b.perGrant {
				if now.Sub(v.seen) > 10*time.Minute {
					delete(b.perGrant, id)
				}
			}
		}
		gb = &grantBucket{l: rate.NewLimiter(b.limit, b.burst)}
		b.perGrant[grantID] = gb
	}
	gb.seen = now
	if !gb.l.Allow() {
		return retryAfter(b.limit), false
	}
	return 0, true
}

func (b *ExchangeBudget) allowFailure() (int, bool) {
	if !b.failures.Allow() {
		return retryAfter(b.failLimit), false
	}
	return 0, true
}

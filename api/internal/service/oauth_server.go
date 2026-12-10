package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/marcoshack/taskwondo/internal/model"
)

// OAuth server lifetimes (docs/specs/oauth.md, docs/specs/remote_mcp.md).
const (
	OAuthCodeTTL          = 60 * time.Second
	OAuthAccessTokenTTL   = time.Hour
	OAuthRefreshTokenTTL  = 30 * 24 * time.Hour
	OAuthExchangedMaxTTL  = 5 * time.Minute
	OAuthRefreshGrace     = 10 * time.Second
	oauthTouchInterval    = time.Minute
	oauthAudienceLogEvery = time.Minute
	oauthUserAgentMax     = 200
	oauthClientNameMax    = 100
	oauthStateMax         = 1024
	oauthDefaultName      = "MCP client"
)

// OAuthServerTx is the set of operations the service runs inside one
// repository transaction. It is an alias of an interface literal, identical to
// the repository's own alias, so the InTx callback types match without the
// repository importing this package.
type OAuthServerTx = interface {
	LockCode(ctx context.Context, codeHash string) (*model.OAuthAuthorizationCode, error)
	GetGrantState(ctx context.Context, grantID uuid.UUID) (*model.OAuthGrantState, error)
	BurnCode(ctx context.Context, codeHash string, at time.Time) error
	CreateSession(ctx context.Context, s *model.OAuthSession) error
	MarkCodeRedeemed(ctx context.Context, codeHash string, sessionID uuid.UUID, at time.Time) error
	InsertToken(ctx context.Context, t *model.OAuthToken) error
	LockTokenState(ctx context.Context, tokenHash string) (*model.OAuthTokenState, error)
	MarkTokenRotated(ctx context.Context, tokenHash string, at time.Time) error
	TouchSession(ctx context.Context, sessionID, grantID uuid.UUID, at time.Time) error
	RevokeSession(ctx context.Context, sessionID uuid.UUID, at time.Time) error
}

// OAuthServerRepository is the persistence the OAuth server needs.
type OAuthServerRepository interface {
	GetClient(ctx context.Context, id string) (*model.OAuthClient, error)
	CreateClient(ctx context.Context, c *model.OAuthClient) error
	// CountPendingDynamicClients counts the dynamic clients registered after
	// createdAfter that have no grant (never consented to).
	CountPendingDynamicClients(ctx context.Context, createdAfter time.Time) (int, error)
	// CountPendingDynamicClientsFromIP is CountPendingDynamicClients for the
	// clients whose registered_by_ip is ip.
	CountPendingDynamicClientsFromIP(ctx context.Context, ip string, createdAfter time.Time) (int, error)
	UpsertLiveGrant(ctx context.Context, g *model.OAuthGrant) (*model.OAuthGrant, error)
	CreateCode(ctx context.Context, c *model.OAuthAuthorizationCode) error
	GetTokenState(ctx context.Context, tokenHash string) (*model.OAuthTokenState, error)
	InsertToken(ctx context.Context, t *model.OAuthToken) error
	RevokeAccessToken(ctx context.Context, tokenHash string, at time.Time) error
	TouchSession(ctx context.Context, sessionID, grantID uuid.UUID, at time.Time) error
	ListLiveGrants(ctx context.Context, userID uuid.UUID) ([]model.OAuthGrantView, error)
	RevokeGrant(ctx context.Context, userID, grantID uuid.UUID, at time.Time) error
	RevokeUserSession(ctx context.Context, userID, grantID, sessionID uuid.UUID, at time.Time) error
	RevokeAllUserGrants(ctx context.Context, userID uuid.UUID, at time.Time) error
	InTx(ctx context.Context, fn func(tx OAuthServerTx) error) error
}

// OAuthUserReader reads the consenting user.
type OAuthUserReader interface {
	GetByID(ctx context.Context, id uuid.UUID) (*model.User, error)
}

// OAuthServerConfig is the server's resolved configuration.
type OAuthServerConfig struct {
	// Enabled is OAUTH_SERVER_ENABLED.
	Enabled bool
	// Issuer is the canonical BASE_URL.
	Issuer string
	// MCPResource is the canonical OAUTH_MCP_RESOURCE_URL; meaningful only
	// while remote MCP is on.
	MCPResource string
	// ClientSecrets are the valid taskwondo-mcp-remote secrets (current and,
	// mid-rotation, previous). Empty means remote MCP is off.
	ClientSecrets []string
	// Exchange budgets, per minute.
	ExchangeRateLimit    int
	ExchangeRateBurst    int
	ExchangeFailureLimit int
	ExchangeFailureBurst int
	// RegisterMaxPending caps the live never-consented dynamic clients
	// (OAUTH_REGISTER_MAX_PENDING); 0 means the default.
	RegisterMaxPending int
	// RegisterMaxPendingPerIP caps them per registering address
	// (OAUTH_REGISTER_MAX_PENDING_PER_IP); 0 means the default.
	RegisterMaxPendingPerIP int
}

// OAuthError is an OAuth protocol error (RFC 6749 section 5.2 and friends).
type OAuthError struct {
	Status      int
	Code        string
	Description string
	// RetryAfter, in seconds, is set on 429 and 503 answers.
	RetryAfter int
	// BasicChallenge asks the handler for WWW-Authenticate: Basic.
	BasicChallenge bool
}

func (e *OAuthError) Error() string {
	if e.Description == "" {
		return e.Code
	}
	return e.Code + ": " + e.Description
}

func oauthErr(status int, code, desc string) *OAuthError {
	return &OAuthError{Status: status, Code: code, Description: desc}
}

func errInvalidGrant(desc string) *OAuthError   { return oauthErr(400, "invalid_grant", desc) }
func errInvalidRequest(desc string) *OAuthError { return oauthErr(400, "invalid_request", desc) }
func errInvalidTarget(desc string) *OAuthError  { return oauthErr(400, "invalid_target", desc) }
func errInvalidScope(desc string) *OAuthError   { return oauthErr(400, "invalid_scope", desc) }
func errUnauthorizedClient() *OAuthError {
	return oauthErr(400, "unauthorized_client", "client may not use this grant type")
}
func errUnsupportedGrantType() *OAuthError {
	return oauthErr(400, "unsupported_grant_type", "grant type not supported")
}
func errSubjectInvalid() *OAuthError { return errInvalidRequest(SubjectTokenInvalid) }
func errTemporarilyUnavailable(retry int) *OAuthError {
	return &OAuthError{Status: 429, Code: "temporarily_unavailable", RetryAfter: retry}
}
func errInvalidClient() *OAuthError {
	return &OAuthError{Status: 401, Code: "invalid_client", Description: "client authentication failed", BasicChallenge: true}
}

// SubjectTokenInvalid is the exact error_description of every refused
// token-exchange subject; the remote MCP server maps exactly this to a 401.
const SubjectTokenInvalid = "subject_token invalid"

// ErrOAuthStorage marks a storage failure the handlers answer with a 503,
// never with an OAuth "you are signed out" error.
var ErrOAuthStorage = errors.New("oauth storage unavailable")

func storageErr(op string, err error) error {
	return fmt.Errorf("%s: %w: %w", op, ErrOAuthStorage, err)
}

// OAuthServerService implements the OAuth authorization server.
type OAuthServerService struct {
	repo     OAuthServerRepository
	users    OAuthUserReader
	settings AuthSettingsReader
	cfg      OAuthServerConfig
	digests  [][sha256.Size]byte
	budget   *ExchangeBudget
	now      func() time.Time

	touch       *keyThrottle
	audienceLog *keyThrottle
}

// NewOAuthServerService creates the OAuth server. settings may be nil (no
// brand-name impersonation check).
func NewOAuthServerService(repo OAuthServerRepository, users OAuthUserReader, settings AuthSettingsReader, cfg OAuthServerConfig) *OAuthServerService {
	s := &OAuthServerService{
		repo:        repo,
		users:       users,
		settings:    settings,
		cfg:         cfg,
		now:         func() time.Time { return time.Now().UTC() },
		touch:       newKeyThrottle(oauthTouchInterval),
		audienceLog: newKeyThrottle(oauthAudienceLogEvery),
	}
	for _, sec := range cfg.ClientSecrets {
		s.digests = append(s.digests, sha256.Sum256([]byte(sec)))
	}
	s.budget = NewExchangeBudget(cfg.ExchangeRateLimit, cfg.ExchangeRateBurst, cfg.ExchangeFailureLimit, cfg.ExchangeFailureBurst)
	return s
}

// SetClock replaces the clock (tests).
func (s *OAuthServerService) SetClock(now func() time.Time) { s.now = now }

// Enabled reports whether the authorization server is on.
func (s *OAuthServerService) Enabled() bool { return s.cfg.Enabled }

// RemoteMCPEnabled reports whether the remote MCP additions are on.
func (s *OAuthServerService) RemoteMCPEnabled() bool {
	return s.cfg.Enabled && len(s.digests) > 0 && s.cfg.MCPResource != ""
}

// Issuer returns the canonical issuer.
func (s *OAuthServerService) Issuer() string { return s.cfg.Issuer }

// APIResource returns the API resource identifier.
func (s *OAuthServerService) APIResource() string { return s.cfg.Issuer + "/api" }

// ResourceMetadataURL is the API's protected-resource metadata document.
func (s *OAuthServerService) ResourceMetadataURL() string {
	return s.cfg.Issuer + "/.well-known/oauth-protected-resource/api"
}

// resolveResource maps a symbolic resource name to its URL, or "" when it
// resolves to nothing (mcp while remote MCP is off, or an unknown name).
func (s *OAuthServerService) resolveResource(name string) string {
	switch name {
	case model.OAuthResourceAPI:
		return s.APIResource()
	case model.OAuthResourceMCP:
		if s.RemoteMCPEnabled() {
			return s.cfg.MCPResource
		}
	}
	return ""
}

// VerifyClientSecret compares the SHA-256 of the presented secret against
// every configured secret in constant time, without early exit. It touches
// no storage.
func (s *OAuthServerService) VerifyClientSecret(secret string) bool {
	if !s.RemoteMCPEnabled() {
		return false
	}
	got := sha256.Sum256([]byte(secret))
	ok := 0
	for i := range s.digests {
		ok |= subtle.ConstantTimeCompare(got[:], s.digests[i][:])
	}
	return ok == 1
}

// VerifiesBasic reports whether an Authorization header carries
// client_secret_basic credentials for the confidential client that verify.
// The per-IP limiter uses it to let the remote MCP server through; the
// handler charges such requests to the exchange budgets instead.
func (s *OAuthServerService) VerifiesBasic(authHeader string) bool {
	id, secret, ok := ParseBasicAuth(authHeader)
	return ok && id == model.OAuthClientMCPRemote && s.VerifyClientSecret(secret)
}

// ParseBasicAuth decodes client_secret_basic credentials (RFC 6749 section
// 2.3.1: both parts form-urlencoded before base64).
func ParseBasicAuth(header string) (id, secret string, ok bool) {
	const prefix = "Basic "
	if len(header) < len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return "", "", false
	}
	raw, err := decodeBase64Std(strings.TrimSpace(header[len(prefix):]))
	if err != nil {
		return "", "", false
	}
	i := strings.IndexByte(raw, ':')
	if i < 0 {
		return "", "", false
	}
	id, err1 := url.QueryUnescape(raw[:i])
	secret, err2 := url.QueryUnescape(raw[i+1:])
	if err1 != nil || err2 != nil || id == "" {
		return "", "", false
	}
	return id, secret, true
}

// --- tokens and hashing ---

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("reading random bytes: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// HashOAuthSecret is the SHA-256 hex digest stored for codes and tokens.
func HashOAuthSecret(v string) string {
	h := sha256.Sum256([]byte(v))
	return hex.EncodeToString(h[:])
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// wellFormed reports whether v is prefix followed by 64 lowercase hex.
func wellFormed(v, prefix string) bool {
	return len(v) == len(prefix)+64 && strings.HasPrefix(v, prefix) && isLowerHex(v[len(prefix):])
}

func splitScope(scope string) []string {
	return strings.Fields(scope)
}

func containsString(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// --- throttles ---

// keyThrottle lets one event per key through per interval.
type keyThrottle struct {
	mu       sync.Mutex
	interval time.Duration
	last     map[string]time.Time
}

func newKeyThrottle(interval time.Duration) *keyThrottle {
	return &keyThrottle{interval: interval, last: map[string]time.Time{}}
}

func (t *keyThrottle) allow(key string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if prev, ok := t.last[key]; ok && now.Sub(prev) < t.interval {
		return false
	}
	if len(t.last) >= 10000 {
		for k, v := range t.last {
			if now.Sub(v) >= t.interval {
				delete(t.last, k)
			}
		}
	}
	t.last[key] = now
	return true
}

// touchSession records use of a session at most once a minute per session.
func (s *OAuthServerService) touchSession(ctx context.Context, sessionID, grantID uuid.UUID) {
	now := s.now()
	if !s.touch.allow(sessionID.String(), now) {
		return
	}
	if err := s.repo.TouchSession(ctx, sessionID, grantID, now); err != nil {
		log.Ctx(ctx).Warn().Err(err).Str("session_id", sessionID.String()).Msg("failed to update oauth session last used")
	}
}

// --- validation of twko_ bearers (middleware.Auth) ---

// ValidateOAuthAccessToken validates a twko_ bearer for the API. It returns
// model.ErrUnauthorized for anything that is not a live API token,
// model.ErrOAuthWrongResource for a genuine token bound to another resource,
// and an ErrOAuthStorage-wrapped error when storage fails (never a 401).
func (s *OAuthServerService) ValidateOAuthAccessToken(ctx context.Context, token string) (*model.AuthInfo, error) {
	if !s.cfg.Enabled || !wellFormed(token, model.OAuthAccessTokenPrefix) {
		return nil, model.ErrUnauthorized
	}
	st, err := s.repo.GetTokenState(ctx, HashOAuthSecret(token))
	if errors.Is(err, model.ErrNotFound) {
		return nil, model.ErrUnauthorized
	}
	if err != nil {
		return nil, storageErr("validating oauth token", err)
	}
	now := s.now()
	if reason := s.refuseAccess(st, now); reason != "" {
		log.Ctx(ctx).Debug().Str("reason", reason).Msg("oauth token refused")
		return nil, model.ErrUnauthorized
	}
	if st.Token.Resource != s.APIResource() {
		if s.audienceLog.allow(st.Grant.ID.String(), now) {
			log.Ctx(ctx).Warn().
				Str("clientID", st.Client.ID).
				Str("clientName", st.Client.ClientName).
				Str("grantID", st.Grant.ID.String()).
				Msg("oauth token refused: not issued for this resource")
		}
		return nil, model.ErrOAuthWrongResource
	}
	s.touchSession(ctx, st.Session.ID, st.Grant.ID)

	info := &model.AuthInfo{
		UserID:      st.Grant.UserID,
		Email:       st.UserEmail,
		GlobalRole:  principalGlobalRole(st),
		Permissions: []string{model.PermissionWrite},
		KeyType:     model.KeyTypeOAuth,
		KeyID:       st.Grant.ID,
		KeyName:     st.Client.ClientName,
		ClientID:    st.Client.ID,
		SessionID:   st.Session.ID,
		Resource:    st.Token.Resource,
		Scopes:      splitScope(st.Token.Scope),
		ExpiresAt:   st.Token.ExpiresAt,
	}
	if st.Token.ActorClientID != nil {
		info.Actor = *st.Token.ActorClientID
	}
	return info, nil
}

// principalGlobalRole is the instance role an OAuth principal acts with. A
// first-party client keeps the user's role, like a user API key does. A
// connector (a dynamically registered client, and every exchanged token,
// whose subject is always a connector) acts as a regular user even for an
// instance admin: no service-level admin bypass reaches data the admin is not
// a member of through a third-party app.
func principalGlobalRole(st *model.OAuthTokenState) string {
	if st.Client.FirstParty && st.Token.ParentTokenHash == nil {
		return st.UserGlobalRole
	}
	return model.RoleUser
}

// refuseAccess returns why an access token is not usable, or "".
func (s *OAuthServerService) refuseAccess(st *model.OAuthTokenState, now time.Time) string {
	switch {
	case st.Token.Kind != model.OAuthTokenKindAccess:
		return "not an access token"
	case st.Token.RevokedAt != nil:
		return "token revoked"
	case !now.Before(st.Token.ExpiresAt):
		return "token expired"
	case st.Session.RevokedAt != nil:
		return "session revoked"
	case st.Grant.RevokedAt != nil:
		return "grant revoked"
	case !st.UserActive:
		return "user inactive"
	}
	if st.Token.ParentTokenHash != nil {
		if !s.RemoteMCPEnabled() {
			return "exchanged token while remote mcp is off"
		}
		if !st.ParentFound || st.ParentRevoked || st.ParentExpiresAt == nil || !now.Before(*st.ParentExpiresAt) {
			return "parent token not live"
		}
	}
	return ""
}

// --- Connected apps ---

// ListGrants returns the user's live grants with their live sessions.
func (s *OAuthServerService) ListGrants(ctx context.Context, userID uuid.UUID) ([]model.OAuthGrantView, error) {
	views, err := s.repo.ListLiveGrants(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("listing oauth grants: %w", err)
	}
	return views, nil
}

// RevokeGrant revokes one of the user's grants.
func (s *OAuthServerService) RevokeGrant(ctx context.Context, userID, grantID uuid.UUID) error {
	err := s.repo.RevokeGrant(ctx, userID, grantID, s.now())
	if errors.Is(err, model.ErrNotFound) {
		return model.NewKeyedError(model.ErrNotFound, "oauth_grant_not_found", "connected app not found", nil)
	}
	if err != nil {
		return fmt.Errorf("revoking oauth grant: %w", err)
	}
	return nil
}

// RevokeSession signs one device out of one of the user's grants.
func (s *OAuthServerService) RevokeSession(ctx context.Context, userID, grantID, sessionID uuid.UUID) error {
	err := s.repo.RevokeUserSession(ctx, userID, grantID, sessionID, s.now())
	if errors.Is(err, model.ErrNotFound) {
		return model.NewKeyedError(model.ErrNotFound, "oauth_session_not_found", "session not found", nil)
	}
	if err != nil {
		return fmt.Errorf("revoking oauth session: %w", err)
	}
	return nil
}

// RevokeAllForUser revokes every live grant of the user (and so every session
// and token, exchanged children included). Called on credential resets.
func (s *OAuthServerService) RevokeAllForUser(ctx context.Context, userID uuid.UUID) error {
	if err := s.repo.RevokeAllUserGrants(ctx, userID, s.now()); err != nil {
		return fmt.Errorf("revoking oauth grants for user: %w", err)
	}
	return nil
}

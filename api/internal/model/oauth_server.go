package model

import (
	"errors"
	"time"

	"github.com/google/uuid"
)

// OAuth authorization server identifiers (docs/specs/oauth.md, docs/specs/remote_mcp.md).
const (
	// OAuthClientMCP is the first-party public client used by the stdio MCP
	// server and the mcpb bundle.
	OAuthClientMCP = "taskwondo-mcp"
	// OAuthClientMCPRemote is the confidential client the remote MCP server
	// authenticates as; it may only perform token exchange.
	OAuthClientMCPRemote = "taskwondo-mcp-remote"
	// OAuthDynamicClientPrefix starts every dynamically registered client id.
	OAuthDynamicClientPrefix = "tc_"

	// OAuthScope is the one scope the server issues.
	OAuthScope = "taskwondo"

	// Symbolic resource names stored in oauth_clients.allowed_resources.
	OAuthResourceAPI = "api"
	OAuthResourceMCP = "mcp"

	OAuthClientPublic       = "public"
	OAuthClientConfidential = "confidential"

	OAuthGrantAuthorizationCode = "authorization_code"
	OAuthGrantRefreshToken      = "refresh_token"
	OAuthGrantTokenExchange     = "urn:ietf:params:oauth:grant-type:token-exchange"

	OAuthTokenTypeAccessToken = "urn:ietf:params:oauth:token-type:access_token"

	OAuthTokenKindAccess  = "access"
	OAuthTokenKindRefresh = "refresh"

	// Bearer prefixes. Codes have no prefix.
	OAuthAccessTokenPrefix  = "twko_"
	OAuthRefreshTokenPrefix = "twkor_"
)

// KeyTypeOAuth marks an AuthInfo built from a twko_ access token.
const KeyTypeOAuth = "oauth"

// ErrOAuthWrongResource is returned by access-token validation when the token
// is genuine but was not issued for the API resource.
var ErrOAuthWrongResource = errors.New("token not issued for this resource")

// OAuthClient is a registered OAuth client.
type OAuthClient struct {
	ID                string
	ClientName        string
	ClientType        string
	FirstParty        bool
	RedirectURIs      []string
	AllowedResources  []string
	AllowedScopes     []string
	AllowedGrantTypes []string
	RegisteredByIP    *string
	CreatedAt         time.Time
}

// AllowsGrantType reports whether the client may use the given grant type.
func (c *OAuthClient) AllowsGrantType(gt string) bool {
	for _, g := range c.AllowedGrantTypes {
		if g == gt {
			return true
		}
	}
	return false
}

// OAuthGrant is a user's consent to a client.
type OAuthGrant struct {
	ID         uuid.UUID
	UserID     uuid.UUID
	ClientID   string
	Resource   string
	Scope      string
	CreatedAt  time.Time
	LastUsedAt *time.Time
	RevokedAt  *time.Time
}

// OAuthSession is one device sign-in under a grant.
type OAuthSession struct {
	ID         uuid.UUID
	GrantID    uuid.UUID
	Scope      string
	UserAgent  string
	CreatedAt  time.Time
	LastUsedAt *time.Time
	RevokedAt  *time.Time
}

// OAuthAuthorizationCode is a stored (hashed) authorization code.
type OAuthAuthorizationCode struct {
	CodeHash      string
	GrantID       uuid.UUID
	RedirectURI   string
	CodeChallenge string
	Resource      string
	Scope         string
	ExpiresAt     time.Time
	RedeemedAt    *time.Time
	SessionID     *uuid.UUID
}

// OAuthToken is a stored (hashed) access or refresh token.
type OAuthToken struct {
	TokenHash       string
	Kind            string
	SessionID       uuid.UUID
	Resource        string
	Scope           string
	ExpiresAt       time.Time
	CreatedAt       time.Time
	RotatedAt       *time.Time
	RevokedAt       *time.Time
	ActorClientID   *string
	ParentTokenHash *string
}

// OAuthGrantState is a grant joined with its client and user: what every
// token-endpoint check needs to decide whether the grant is still usable.
type OAuthGrantState struct {
	Grant      OAuthGrant
	Client     OAuthClient
	UserActive bool
}

// OAuthTokenState is a token joined with everything validation refuses on:
// its session, grant, client, user and (for an exchanged token) its parent.
type OAuthTokenState struct {
	Token           OAuthToken
	Session         OAuthSession
	Grant           OAuthGrant
	Client          OAuthClient
	UserEmail       string
	UserGlobalRole  string
	UserActive      bool
	ParentFound     bool
	ParentRevoked   bool
	ParentExpiresAt *time.Time
}

// OAuthGrantView is a live grant as Connected apps lists it.
type OAuthGrantView struct {
	Grant    OAuthGrant
	Client   OAuthClient
	Sessions []OAuthSession
}

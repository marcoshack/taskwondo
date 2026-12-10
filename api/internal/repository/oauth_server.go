package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/marcoshack/taskwondo/internal/model"
)

// OAuthTx is the set of operations available inside an OAuth server
// transaction. It is a type alias of an interface literal so the service can
// declare an identical alias as its own interface and the callback types match.
type OAuthTx = interface {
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

// querier is satisfied by both *sql.DB and *sql.Tx.
type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// OAuthServerRepository persists the OAuth authorization server's clients,
// grants, sessions, codes and tokens.
type OAuthServerRepository struct {
	db *sql.DB
	oauthQueries
}

// NewOAuthServerRepository creates a new OAuthServerRepository.
func NewOAuthServerRepository(db *sql.DB) *OAuthServerRepository {
	return &OAuthServerRepository{db: db, oauthQueries: oauthQueries{q: db}}
}

// oauthQueries holds the statements shared by the repository and its
// transactions.
type oauthQueries struct {
	q querier
}

// InTx runs fn in a READ COMMITTED transaction. The transaction commits when
// fn returns nil and rolls back otherwise.
func (r *OAuthServerRepository) InTx(ctx context.Context, fn func(tx OAuthTx) error) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning oauth transaction: %w", err)
	}
	if err := fn(&oauthQueries{q: tx}); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing oauth transaction: %w", err)
	}
	return nil
}

const oauthClientColumns = `c.id, c.client_name, c.client_type, c.first_party, c.redirect_uris,
	c.allowed_resources, c.allowed_scopes, c.allowed_grant_types, c.registered_by_ip, c.created_at`

func oauthClientDest(c *model.OAuthClient, regIP *sql.NullString) []any {
	return []any{&c.ID, &c.ClientName, &c.ClientType, &c.FirstParty, (*pq.StringArray)(&c.RedirectURIs),
		(*pq.StringArray)(&c.AllowedResources), (*pq.StringArray)(&c.AllowedScopes),
		(*pq.StringArray)(&c.AllowedGrantTypes), regIP, &c.CreatedAt}
}

// GetClient returns a client by id.
func (r *oauthQueries) GetClient(ctx context.Context, id string) (*model.OAuthClient, error) {
	var c model.OAuthClient
	var regIP sql.NullString
	err := r.q.QueryRowContext(ctx,
		`SELECT `+oauthClientColumns+` FROM oauth_clients c WHERE c.id = $1`, id).
		Scan(oauthClientDest(&c, &regIP)...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("scanning oauth client: %w", err)
	}
	if regIP.Valid {
		c.RegisteredByIP = &regIP.String
	}
	return &c, nil
}

// CreateClient inserts a client.
func (r *oauthQueries) CreateClient(ctx context.Context, c *model.OAuthClient) error {
	err := r.q.QueryRowContext(ctx,
		`INSERT INTO oauth_clients (id, client_name, client_type, first_party, redirect_uris,
		                            allowed_resources, allowed_scopes, allowed_grant_types, registered_by_ip)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		 RETURNING created_at`,
		c.ID, c.ClientName, c.ClientType, c.FirstParty, pq.Array(c.RedirectURIs),
		pq.Array(c.AllowedResources), pq.Array(c.AllowedScopes), pq.Array(c.AllowedGrantTypes),
		c.RegisteredByIP).Scan(&c.CreatedAt)
	if err != nil {
		return fmt.Errorf("inserting oauth client: %w", err)
	}
	return nil
}

const oauthGrantColumns = `g.id, g.user_id, g.client_id, g.resource, g.scope, g.created_at, g.last_used_at, g.revoked_at`

func oauthGrantDest(g *model.OAuthGrant, lastUsed, revoked *sql.NullTime) []any {
	return []any{&g.ID, &g.UserID, &g.ClientID, &g.Resource, &g.Scope, &g.CreatedAt, lastUsed, revoked}
}

func nullTimePtr(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time
	return &v
}

// UpsertLiveGrant returns the user's live grant for the client, creating it
// with g.ID when there is none, and records the consented scope and resource.
// The partial unique index on live grants makes a concurrent Allow converge on
// one row.
func (r *oauthQueries) UpsertLiveGrant(ctx context.Context, g *model.OAuthGrant) (*model.OAuthGrant, error) {
	var out model.OAuthGrant
	var lastUsed, revoked sql.NullTime
	err := r.q.QueryRowContext(ctx,
		`INSERT INTO oauth_grants AS g (id, user_id, client_id, resource, scope)
		 VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT (user_id, client_id) WHERE revoked_at IS NULL
		 DO UPDATE SET scope = EXCLUDED.scope, resource = EXCLUDED.resource
		 RETURNING `+oauthGrantColumns,
		g.ID, g.UserID, g.ClientID, g.Resource, g.Scope).
		Scan(oauthGrantDest(&out, &lastUsed, &revoked)...)
	if err != nil {
		return nil, fmt.Errorf("upserting oauth grant: %w", err)
	}
	out.LastUsedAt = nullTimePtr(lastUsed)
	out.RevokedAt = nullTimePtr(revoked)
	return &out, nil
}

// CreateCode inserts an authorization code.
func (r *oauthQueries) CreateCode(ctx context.Context, c *model.OAuthAuthorizationCode) error {
	_, err := r.q.ExecContext(ctx,
		`INSERT INTO oauth_authorization_codes (code_hash, grant_id, redirect_uri, code_challenge, resource, scope, expires_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		c.CodeHash, c.GrantID, c.RedirectURI, c.CodeChallenge, c.Resource, c.Scope, c.ExpiresAt)
	if err != nil {
		return fmt.Errorf("inserting oauth code: %w", err)
	}
	return nil
}

// LockCode reads a code row FOR UPDATE. A concurrent redemption waits here and
// then sees the winner's redeemed_at and session_id.
func (r *oauthQueries) LockCode(ctx context.Context, codeHash string) (*model.OAuthAuthorizationCode, error) {
	var c model.OAuthAuthorizationCode
	var redeemed sql.NullTime
	var sessionID uuid.NullUUID
	err := r.q.QueryRowContext(ctx,
		`SELECT code_hash, grant_id, redirect_uri, code_challenge, resource, scope, expires_at, redeemed_at, session_id
		 FROM oauth_authorization_codes WHERE code_hash = $1 FOR UPDATE`, codeHash).
		Scan(&c.CodeHash, &c.GrantID, &c.RedirectURI, &c.CodeChallenge, &c.Resource, &c.Scope,
			&c.ExpiresAt, &redeemed, &sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("locking oauth code: %w", err)
	}
	c.RedeemedAt = nullTimePtr(redeemed)
	if sessionID.Valid {
		c.SessionID = &sessionID.UUID
	}
	return &c, nil
}

// GetGrantState returns a grant with its client and whether its user is active.
func (r *oauthQueries) GetGrantState(ctx context.Context, grantID uuid.UUID) (*model.OAuthGrantState, error) {
	var st model.OAuthGrantState
	var lastUsed, revoked sql.NullTime
	var regIP sql.NullString
	dest := append(oauthGrantDest(&st.Grant, &lastUsed, &revoked), oauthClientDest(&st.Client, &regIP)...)
	dest = append(dest, &st.UserActive)
	err := r.q.QueryRowContext(ctx,
		`SELECT `+oauthGrantColumns+`, `+oauthClientColumns+`, u.is_active
		 FROM oauth_grants g
		 JOIN oauth_clients c ON c.id = g.client_id
		 JOIN users u ON u.id = g.user_id
		 WHERE g.id = $1`, grantID).Scan(dest...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("reading oauth grant: %w", err)
	}
	st.Grant.LastUsedAt = nullTimePtr(lastUsed)
	st.Grant.RevokedAt = nullTimePtr(revoked)
	if regIP.Valid {
		st.Client.RegisteredByIP = &regIP.String
	}
	return &st, nil
}

// BurnCode marks a code used without recording a session: a later reuse is
// refused and revokes nothing.
func (r *oauthQueries) BurnCode(ctx context.Context, codeHash string, at time.Time) error {
	_, err := r.q.ExecContext(ctx,
		`UPDATE oauth_authorization_codes SET redeemed_at = $2 WHERE code_hash = $1 AND redeemed_at IS NULL`,
		codeHash, at)
	if err != nil {
		return fmt.Errorf("burning oauth code: %w", err)
	}
	return nil
}

// CreateSession inserts a session.
func (r *oauthQueries) CreateSession(ctx context.Context, s *model.OAuthSession) error {
	_, err := r.q.ExecContext(ctx,
		`INSERT INTO oauth_sessions (id, grant_id, scope, user_agent, created_at, last_used_at)
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		s.ID, s.GrantID, s.Scope, s.UserAgent, s.CreatedAt, s.LastUsedAt)
	if err != nil {
		return fmt.Errorf("inserting oauth session: %w", err)
	}
	return nil
}

// MarkCodeRedeemed records a successful redemption and the session it created.
func (r *oauthQueries) MarkCodeRedeemed(ctx context.Context, codeHash string, sessionID uuid.UUID, at time.Time) error {
	_, err := r.q.ExecContext(ctx,
		`UPDATE oauth_authorization_codes SET redeemed_at = $2, session_id = $3 WHERE code_hash = $1`,
		codeHash, at, sessionID)
	if err != nil {
		return fmt.Errorf("redeeming oauth code: %w", err)
	}
	return nil
}

// InsertToken inserts an access or refresh token.
func (r *oauthQueries) InsertToken(ctx context.Context, t *model.OAuthToken) error {
	_, err := r.q.ExecContext(ctx,
		`INSERT INTO oauth_tokens (token_hash, kind, session_id, resource, scope, expires_at, created_at,
		                           actor_client_id, parent_token_hash)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		t.TokenHash, t.Kind, t.SessionID, t.Resource, t.Scope, t.ExpiresAt, t.CreatedAt,
		t.ActorClientID, t.ParentTokenHash)
	if err != nil {
		return fmt.Errorf("inserting oauth token: %w", err)
	}
	return nil
}

const oauthTokenStateQuery = `SELECT
	t.token_hash, t.kind, t.session_id, t.resource, t.scope, t.expires_at, t.created_at,
	t.rotated_at, t.revoked_at, t.actor_client_id, t.parent_token_hash,
	s.id, s.grant_id, s.scope, s.user_agent, s.created_at, s.last_used_at, s.revoked_at,
	` + oauthGrantColumns + `,
	` + oauthClientColumns + `,
	u.email, u.global_role, u.is_active,
	p.token_hash IS NOT NULL, p.revoked_at IS NOT NULL, p.expires_at
FROM oauth_tokens t
JOIN oauth_sessions s ON s.id = t.session_id
JOIN oauth_grants g ON g.id = s.grant_id
JOIN oauth_clients c ON c.id = g.client_id
JOIN users u ON u.id = g.user_id
LEFT JOIN oauth_tokens p ON p.token_hash = t.parent_token_hash
WHERE t.token_hash = $1`

func (r *oauthQueries) scanTokenState(row *sql.Row) (*model.OAuthTokenState, error) {
	var st model.OAuthTokenState
	var rotated, revoked, sLastUsed, sRevoked, gLastUsed, gRevoked, pExpires sql.NullTime
	var actor, parent, regIP sql.NullString
	var parentFound, parentRevoked sql.NullBool
	dest := []any{
		&st.Token.TokenHash, &st.Token.Kind, &st.Token.SessionID, &st.Token.Resource, &st.Token.Scope,
		&st.Token.ExpiresAt, &st.Token.CreatedAt, &rotated, &revoked, &actor, &parent,
		&st.Session.ID, &st.Session.GrantID, &st.Session.Scope, &st.Session.UserAgent, &st.Session.CreatedAt,
		&sLastUsed, &sRevoked,
	}
	dest = append(dest, oauthGrantDest(&st.Grant, &gLastUsed, &gRevoked)...)
	dest = append(dest, oauthClientDest(&st.Client, &regIP)...)
	dest = append(dest, &st.UserEmail, &st.UserGlobalRole, &st.UserActive, &parentFound, &parentRevoked, &pExpires)
	if err := row.Scan(dest...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, model.ErrNotFound
		}
		return nil, fmt.Errorf("reading oauth token: %w", err)
	}
	st.Token.RotatedAt = nullTimePtr(rotated)
	st.Token.RevokedAt = nullTimePtr(revoked)
	if actor.Valid {
		st.Token.ActorClientID = &actor.String
	}
	if parent.Valid {
		st.Token.ParentTokenHash = &parent.String
	}
	st.Session.LastUsedAt = nullTimePtr(sLastUsed)
	st.Session.RevokedAt = nullTimePtr(sRevoked)
	st.Grant.LastUsedAt = nullTimePtr(gLastUsed)
	st.Grant.RevokedAt = nullTimePtr(gRevoked)
	if regIP.Valid {
		st.Client.RegisteredByIP = &regIP.String
	}
	st.ParentFound = parentFound.Valid && parentFound.Bool
	st.ParentRevoked = parentRevoked.Valid && parentRevoked.Bool
	st.ParentExpiresAt = nullTimePtr(pExpires)
	return &st, nil
}

// GetTokenState returns a token joined with its session, grant, client, user
// and parent, without locking.
func (r *oauthQueries) GetTokenState(ctx context.Context, tokenHash string) (*model.OAuthTokenState, error) {
	return r.scanTokenState(r.q.QueryRowContext(ctx, oauthTokenStateQuery, tokenHash))
}

// LockTokenState locks the token's grant and then the token row itself, and
// returns the joined state. Every path that revokes a session locks the grant
// first, so taking the grant before the token keeps the lock order the same
// everywhere.
func (r *oauthQueries) LockTokenState(ctx context.Context, tokenHash string) (*model.OAuthTokenState, error) {
	var grantID uuid.UUID
	err := r.q.QueryRowContext(ctx,
		`SELECT g.id FROM oauth_grants g
		 JOIN oauth_sessions s ON s.grant_id = g.id
		 JOIN oauth_tokens t ON t.session_id = s.id
		 WHERE t.token_hash = $1
		 FOR UPDATE OF g`, tokenHash).Scan(&grantID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("locking oauth grant: %w", err)
	}
	if _, err := r.q.ExecContext(ctx,
		`SELECT 1 FROM oauth_tokens WHERE token_hash = $1 FOR UPDATE`, tokenHash); err != nil {
		return nil, fmt.Errorf("locking oauth token: %w", err)
	}
	return r.GetTokenState(ctx, tokenHash)
}

// MarkTokenRotated records that a refresh token was redeemed.
func (r *oauthQueries) MarkTokenRotated(ctx context.Context, tokenHash string, at time.Time) error {
	_, err := r.q.ExecContext(ctx,
		`UPDATE oauth_tokens SET rotated_at = $2 WHERE token_hash = $1`, tokenHash, at)
	if err != nil {
		return fmt.Errorf("rotating oauth token: %w", err)
	}
	return nil
}

// TouchSession records use of a session and its grant.
func (r *oauthQueries) TouchSession(ctx context.Context, sessionID, grantID uuid.UUID, at time.Time) error {
	if _, err := r.q.ExecContext(ctx,
		`UPDATE oauth_sessions SET last_used_at = $2 WHERE id = $1`, sessionID, at); err != nil {
		return fmt.Errorf("touching oauth session: %w", err)
	}
	if _, err := r.q.ExecContext(ctx,
		`UPDATE oauth_grants SET last_used_at = $2 WHERE id = $1`, grantID, at); err != nil {
		return fmt.Errorf("touching oauth grant: %w", err)
	}
	return nil
}

// liveSessionPredicate selects sessions that are not revoked and still hold a
// usable refresh token (so a session dead by idleness is not live).
const liveSessionPredicate = `s.revoked_at IS NULL AND EXISTS (
	SELECT 1 FROM oauth_tokens rt
	WHERE rt.session_id = s.id AND rt.kind = 'refresh'
	  AND rt.revoked_at IS NULL AND rt.rotated_at IS NULL AND rt.expires_at > now())`

// RevokeSession revokes a session and every token in it, and revokes its grant
// in the same statement sequence when no other live session remains. The
// grant row is locked first so two concurrent session revocations cannot both
// leave the grant live with no sessions.
func (r *oauthQueries) RevokeSession(ctx context.Context, sessionID uuid.UUID, at time.Time) error {
	var grantID uuid.UUID
	err := r.q.QueryRowContext(ctx,
		`SELECT g.id FROM oauth_grants g JOIN oauth_sessions s ON s.grant_id = g.id
		 WHERE s.id = $1 FOR UPDATE OF g`, sessionID).Scan(&grantID)
	if errors.Is(err, sql.ErrNoRows) {
		return model.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("locking oauth grant: %w", err)
	}
	if _, err := r.q.ExecContext(ctx,
		`UPDATE oauth_sessions SET revoked_at = $2 WHERE id = $1 AND revoked_at IS NULL`, sessionID, at); err != nil {
		return fmt.Errorf("revoking oauth session: %w", err)
	}
	if _, err := r.q.ExecContext(ctx,
		`UPDATE oauth_tokens SET revoked_at = $2 WHERE session_id = $1 AND revoked_at IS NULL`, sessionID, at); err != nil {
		return fmt.Errorf("revoking oauth session tokens: %w", err)
	}
	if _, err := r.q.ExecContext(ctx,
		`UPDATE oauth_grants g SET revoked_at = $2
		 WHERE g.id = $1 AND g.revoked_at IS NULL
		   AND NOT EXISTS (SELECT 1 FROM oauth_sessions s WHERE s.grant_id = g.id AND `+liveSessionPredicate+`)`,
		grantID, at); err != nil {
		return fmt.Errorf("revoking oauth grant: %w", err)
	}
	return nil
}

// RevokeAccessToken revokes one token by hash. Its exchanged children are
// refused through the parent join.
func (r *oauthQueries) RevokeAccessToken(ctx context.Context, tokenHash string, at time.Time) error {
	_, err := r.q.ExecContext(ctx,
		`UPDATE oauth_tokens SET revoked_at = $2 WHERE token_hash = $1 AND revoked_at IS NULL`, tokenHash, at)
	if err != nil {
		return fmt.Errorf("revoking oauth token: %w", err)
	}
	return nil
}

// revokeGrantCascade revokes a locked grant, its sessions and their tokens.
func revokeGrantCascade(ctx context.Context, q querier, grantID uuid.UUID, at time.Time) error {
	if _, err := q.ExecContext(ctx,
		`UPDATE oauth_grants SET revoked_at = $2 WHERE id = $1 AND revoked_at IS NULL`, grantID, at); err != nil {
		return fmt.Errorf("revoking oauth grant: %w", err)
	}
	if _, err := q.ExecContext(ctx,
		`UPDATE oauth_sessions SET revoked_at = $2 WHERE grant_id = $1 AND revoked_at IS NULL`, grantID, at); err != nil {
		return fmt.Errorf("revoking oauth grant sessions: %w", err)
	}
	if _, err := q.ExecContext(ctx,
		`UPDATE oauth_tokens SET revoked_at = $2
		 WHERE revoked_at IS NULL AND session_id IN (SELECT id FROM oauth_sessions WHERE grant_id = $1)`,
		grantID, at); err != nil {
		return fmt.Errorf("revoking oauth grant tokens: %w", err)
	}
	return nil
}

// RevokeGrant revokes the user's live grant, every session under it and every
// token in them. It returns ErrNotFound when the grant is not the user's or is
// already revoked.
func (r *OAuthServerRepository) RevokeGrant(ctx context.Context, userID, grantID uuid.UUID, at time.Time) error {
	return r.InTx(ctx, func(tx OAuthTx) error {
		q := tx.(*oauthQueries).q
		var id uuid.UUID
		err := q.QueryRowContext(ctx,
			`SELECT id FROM oauth_grants WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL FOR UPDATE`,
			grantID, userID).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return model.ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("locking oauth grant: %w", err)
		}
		return revokeGrantCascade(ctx, q, grantID, at)
	})
}

// RevokeUserSession revokes one live session of the user's live grant (and the
// grant when it was the last live session). ErrNotFound when the session is not
// the user's, not under that grant, or already revoked.
func (r *OAuthServerRepository) RevokeUserSession(ctx context.Context, userID, grantID, sessionID uuid.UUID, at time.Time) error {
	return r.InTx(ctx, func(tx OAuthTx) error {
		q := tx.(*oauthQueries).q
		var id uuid.UUID
		err := q.QueryRowContext(ctx,
			`SELECT s.id FROM oauth_sessions s JOIN oauth_grants g ON g.id = s.grant_id
			 WHERE s.id = $1 AND g.id = $2 AND g.user_id = $3
			   AND g.revoked_at IS NULL AND s.revoked_at IS NULL`,
			sessionID, grantID, userID).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return model.ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("reading oauth session: %w", err)
		}
		return tx.RevokeSession(ctx, sessionID, at)
	})
}

// RevokeAllUserGrants revokes every live grant of a user with their sessions
// and tokens (exchanged children included, as they live in the same sessions).
func (r *OAuthServerRepository) RevokeAllUserGrants(ctx context.Context, userID uuid.UUID, at time.Time) error {
	return r.InTx(ctx, func(tx OAuthTx) error {
		q := tx.(*oauthQueries).q
		rows, err := q.QueryContext(ctx,
			`SELECT id FROM oauth_grants WHERE user_id = $1 AND revoked_at IS NULL ORDER BY id FOR UPDATE`, userID)
		if err != nil {
			return fmt.Errorf("locking user oauth grants: %w", err)
		}
		var ids []uuid.UUID
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return fmt.Errorf("scanning oauth grant id: %w", err)
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterating oauth grants: %w", err)
		}
		for _, id := range ids {
			if err := revokeGrantCascade(ctx, q, id, at); err != nil {
				return err
			}
		}
		return nil
	})
}

// ListLiveGrants returns the user's live grants, newest first, each with its
// client and its live sessions (newest first).
func (r *OAuthServerRepository) ListLiveGrants(ctx context.Context, userID uuid.UUID) ([]model.OAuthGrantView, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT `+oauthGrantColumns+`, `+oauthClientColumns+`
		 FROM oauth_grants g JOIN oauth_clients c ON c.id = g.client_id
		 WHERE g.user_id = $1 AND g.revoked_at IS NULL
		 ORDER BY g.created_at DESC, g.id`, userID)
	if err != nil {
		return nil, fmt.Errorf("querying oauth grants: %w", err)
	}
	var views []model.OAuthGrantView
	index := map[uuid.UUID]int{}
	var ids []uuid.UUID
	for rows.Next() {
		var v model.OAuthGrantView
		var lastUsed, revoked sql.NullTime
		var regIP sql.NullString
		dest := append(oauthGrantDest(&v.Grant, &lastUsed, &revoked), oauthClientDest(&v.Client, &regIP)...)
		if err := rows.Scan(dest...); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scanning oauth grant: %w", err)
		}
		v.Grant.LastUsedAt = nullTimePtr(lastUsed)
		v.Grant.RevokedAt = nullTimePtr(revoked)
		if regIP.Valid {
			v.Client.RegisteredByIP = &regIP.String
		}
		v.Sessions = []model.OAuthSession{}
		index[v.Grant.ID] = len(views)
		ids = append(ids, v.Grant.ID)
		views = append(views, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating oauth grants: %w", err)
	}
	if len(ids) == 0 {
		return []model.OAuthGrantView{}, nil
	}

	srows, err := r.db.QueryContext(ctx,
		`SELECT s.id, s.grant_id, s.scope, s.user_agent, s.created_at, s.last_used_at, s.revoked_at
		 FROM oauth_sessions s
		 WHERE s.grant_id = ANY($1) AND `+liveSessionPredicate+`
		 ORDER BY s.created_at DESC, s.id`, pq.Array(ids))
	if err != nil {
		return nil, fmt.Errorf("querying oauth sessions: %w", err)
	}
	defer srows.Close()
	for srows.Next() {
		var s model.OAuthSession
		var lastUsed, revoked sql.NullTime
		if err := srows.Scan(&s.ID, &s.GrantID, &s.Scope, &s.UserAgent, &s.CreatedAt, &lastUsed, &revoked); err != nil {
			return nil, fmt.Errorf("scanning oauth session: %w", err)
		}
		s.LastUsedAt = nullTimePtr(lastUsed)
		s.RevokedAt = nullTimePtr(revoked)
		i := index[s.GrantID]
		views[i].Sessions = append(views[i].Sessions, s)
	}
	if err := srows.Err(); err != nil {
		return nil, fmt.Errorf("iterating oauth sessions: %w", err)
	}
	return views, nil
}

// --- Cleanup (worker token.cleanup) ---

// DeleteExpiredCodes deletes authorization codes expired more than a day ago.
func (r *OAuthServerRepository) DeleteExpiredCodes(ctx context.Context) (int64, error) {
	return r.execCount(ctx, "oauth codes",
		`DELETE FROM oauth_authorization_codes WHERE expires_at < now() - interval '1 day'`)
}

// DeleteExpiredTokens deletes tokens expired more than a day ago. Exchanged
// children of a deleted parent go with it (ON DELETE CASCADE).
func (r *OAuthServerRepository) DeleteExpiredTokens(ctx context.Context) (int64, error) {
	return r.execCount(ctx, "oauth tokens",
		`DELETE FROM oauth_tokens WHERE expires_at < now() - interval '1 day'`)
}

// DeleteDeadSessions deletes sessions revoked more than 30 days ago, and
// sessions dead by idleness (30 days with no use) for more than 30 days.
func (r *OAuthServerRepository) DeleteDeadSessions(ctx context.Context) (int64, error) {
	return r.execCount(ctx, "oauth sessions",
		`DELETE FROM oauth_sessions
		 WHERE revoked_at < now() - interval '30 days'
		    OR (revoked_at IS NULL AND COALESCE(last_used_at, created_at) < now() - interval '60 days')`)
}

// DeleteDeadGrants deletes grants revoked more than 30 days ago, and live
// grants idle (no use, no live session) for more than 60 days.
func (r *OAuthServerRepository) DeleteDeadGrants(ctx context.Context) (int64, error) {
	return r.execCount(ctx, "oauth grants",
		`DELETE FROM oauth_grants g
		 WHERE g.revoked_at < now() - interval '30 days'
		    OR (g.revoked_at IS NULL AND COALESCE(g.last_used_at, g.created_at) < now() - interval '60 days'
		        AND NOT EXISTS (SELECT 1 FROM oauth_sessions s WHERE s.grant_id = g.id AND `+liveSessionPredicate+`))`)
}

// DeleteUnusedDynamicClients deletes dynamically registered clients that have
// no grant and were registered more than 24 hours ago (service.
// PendingDynamicClientTTL): never consented to, or every grant long gone.
func (r *OAuthServerRepository) DeleteUnusedDynamicClients(ctx context.Context) (int64, error) {
	return r.execCount(ctx, "oauth dynamic clients",
		`DELETE FROM oauth_clients c
		 WHERE c.first_party = false AND c.id LIKE 'tc\_%'
		   AND c.created_at < now() - interval '24 hours'
		   AND NOT EXISTS (SELECT 1 FROM oauth_grants g WHERE g.client_id = c.id)`)
}

// CountPendingDynamicClients counts dynamically registered clients created
// after createdAfter that have no grant.
func (r *OAuthServerRepository) CountPendingDynamicClients(ctx context.Context, createdAfter time.Time) (int, error) {
	var n int
	err := r.db.QueryRowContext(ctx,
		`SELECT count(*) FROM oauth_clients c
		 WHERE c.first_party = false AND c.id LIKE 'tc\_%'
		   AND c.created_at > $1
		   AND NOT EXISTS (SELECT 1 FROM oauth_grants g WHERE g.client_id = c.id)`, createdAfter).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("counting pending oauth clients: %w", err)
	}
	return n, nil
}

// CountPendingDynamicClientsFromIP counts dynamically registered clients
// registered from ip after createdAfter that have no grant. The partial index
// idx_oauth_clients_registered_by_ip serves it.
func (r *OAuthServerRepository) CountPendingDynamicClientsFromIP(ctx context.Context, ip string, createdAfter time.Time) (int, error) {
	var n int
	err := r.db.QueryRowContext(ctx,
		`SELECT count(*) FROM oauth_clients c
		 WHERE c.registered_by_ip = $1 AND c.created_at > $2
		   AND c.first_party = false AND c.id LIKE 'tc\_%'
		   AND NOT EXISTS (SELECT 1 FROM oauth_grants g WHERE g.client_id = c.id)`, ip, createdAfter).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("counting pending oauth clients for an address: %w", err)
	}
	return n, nil
}

func (r *OAuthServerRepository) execCount(ctx context.Context, what, query string) (int64, error) {
	res, err := r.db.ExecContext(ctx, query)
	if err != nil {
		return 0, fmt.Errorf("deleting %s: %w", what, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("counting deleted %s: %w", what, err)
	}
	return n, nil
}

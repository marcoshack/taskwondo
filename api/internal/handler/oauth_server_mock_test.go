package handler

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/marcoshack/taskwondo/internal/model"
	"github.com/marcoshack/taskwondo/internal/service"
)

// memOAuthRepo is an in-memory OAuthServerRepository. One mutex serialises
// every operation and every transaction, which is what the row locks give the
// real repository; the DB-backed tests in the repository package cover the
// SQL itself.
type memOAuthRepo struct {
	mu       sync.Mutex
	clients  map[string]*model.OAuthClient
	grants   map[uuid.UUID]*model.OAuthGrant
	sessions map[uuid.UUID]*model.OAuthSession
	codes    map[string]*model.OAuthAuthorizationCode
	tokens   map[string]*model.OAuthToken
	users    *mockUserRepo
	now      func() time.Time

	// fail, when set, is returned by every operation (a storage outage).
	fail error
	// touches counts TouchSession calls.
	touches int
}

func newMemOAuthRepo(users *mockUserRepo, now func() time.Time) *memOAuthRepo {
	m := &memOAuthRepo{
		clients:  map[string]*model.OAuthClient{},
		grants:   map[uuid.UUID]*model.OAuthGrant{},
		sessions: map[uuid.UUID]*model.OAuthSession{},
		codes:    map[string]*model.OAuthAuthorizationCode{},
		tokens:   map[string]*model.OAuthToken{},
		users:    users,
		now:      now,
	}
	m.clients[model.OAuthClientMCP] = &model.OAuthClient{
		ID: model.OAuthClientMCP, ClientName: "Taskwondo MCP", ClientType: model.OAuthClientPublic, FirstParty: true,
		RedirectURIs:      []string{"http://127.0.0.1/callback", "http://[::1]/callback"},
		AllowedResources:  []string{"api"},
		AllowedScopes:     []string{"taskwondo"},
		AllowedGrantTypes: []string{model.OAuthGrantAuthorizationCode, model.OAuthGrantRefreshToken},
	}
	m.clients[model.OAuthClientMCPRemote] = &model.OAuthClient{
		ID: model.OAuthClientMCPRemote, ClientName: "Taskwondo MCP (remote)", ClientType: model.OAuthClientConfidential, FirstParty: true,
		AllowedResources:  []string{"api"},
		AllowedScopes:     []string{"taskwondo"},
		AllowedGrantTypes: []string{model.OAuthGrantTokenExchange},
	}
	return m
}

// memTx runs operations with the repository lock already held.
type memTx struct{ m *memOAuthRepo }

func (m *memOAuthRepo) InTx(ctx context.Context, fn func(tx service.OAuthServerTx) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return m.fail
	}
	return fn(&memTx{m})
}

func (m *memOAuthRepo) locked(fn func(tx *memTx) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return m.fail
	}
	return fn(&memTx{m})
}

func (m *memOAuthRepo) GetClient(_ context.Context, id string) (*model.OAuthClient, error) {
	var out *model.OAuthClient
	err := m.locked(func(tx *memTx) error {
		c, ok := m.clients[id]
		if !ok {
			return model.ErrNotFound
		}
		cp := *c
		out = &cp
		return nil
	})
	return out, err
}

func (m *memOAuthRepo) CreateClient(_ context.Context, c *model.OAuthClient) error {
	return m.locked(func(tx *memTx) error {
		c.CreatedAt = m.now()
		cp := *c
		m.clients[c.ID] = &cp
		return nil
	})
}

func (m *memOAuthRepo) CountPendingDynamicClients(ctx context.Context, createdAfter time.Time) (int, error) {
	return m.countPending(ctx, "", createdAfter)
}

func (m *memOAuthRepo) CountPendingDynamicClientsFromIP(ctx context.Context, ip string, createdAfter time.Time) (int, error) {
	return m.countPending(ctx, ip, createdAfter)
}

// countPending counts never-consented dynamic clients, from ip when set.
func (m *memOAuthRepo) countPending(_ context.Context, ip string, createdAfter time.Time) (int, error) {
	n := 0
	err := m.locked(func(tx *memTx) error {
		for _, c := range m.clients {
			if ip != "" && (c.RegisteredByIP == nil || *c.RegisteredByIP != ip) {
				continue
			}
			if c.FirstParty || !strings.HasPrefix(c.ID, model.OAuthDynamicClientPrefix) || !c.CreatedAt.After(createdAfter) {
				continue
			}
			granted := false
			for _, g := range m.grants {
				if g.ClientID == c.ID {
					granted = true
				}
			}
			if !granted {
				n++
			}
		}
		return nil
	})
	return n, err
}

func (m *memOAuthRepo) UpsertLiveGrant(_ context.Context, g *model.OAuthGrant) (*model.OAuthGrant, error) {
	var out *model.OAuthGrant
	err := m.locked(func(tx *memTx) error {
		for _, existing := range m.grants {
			if existing.UserID == g.UserID && existing.ClientID == g.ClientID && existing.RevokedAt == nil {
				existing.Scope, existing.Resource = g.Scope, g.Resource
				cp := *existing
				out = &cp
				return nil
			}
		}
		cp := *g
		cp.CreatedAt = m.now()
		m.grants[g.ID] = &cp
		cp2 := cp
		out = &cp2
		return nil
	})
	return out, err
}

func (m *memOAuthRepo) CreateCode(_ context.Context, c *model.OAuthAuthorizationCode) error {
	return m.locked(func(tx *memTx) error {
		cp := *c
		m.codes[c.CodeHash] = &cp
		return nil
	})
}

func (m *memOAuthRepo) GetTokenState(ctx context.Context, hash string) (*model.OAuthTokenState, error) {
	var out *model.OAuthTokenState
	err := m.locked(func(tx *memTx) error {
		st, err := tx.state(hash)
		out = st
		return err
	})
	return out, err
}

func (m *memOAuthRepo) InsertToken(ctx context.Context, t *model.OAuthToken) error {
	return m.locked(func(tx *memTx) error { return tx.InsertToken(ctx, t) })
}

func (m *memOAuthRepo) RevokeAccessToken(_ context.Context, hash string, at time.Time) error {
	return m.locked(func(tx *memTx) error {
		if t, ok := m.tokens[hash]; ok && t.RevokedAt == nil {
			t.RevokedAt = &at
		}
		return nil
	})
}

func (m *memOAuthRepo) TouchSession(ctx context.Context, sid, gid uuid.UUID, at time.Time) error {
	return m.locked(func(tx *memTx) error { return tx.TouchSession(ctx, sid, gid, at) })
}

func (m *memOAuthRepo) liveSession(s *model.OAuthSession) bool {
	if s.RevokedAt != nil {
		return false
	}
	now := m.now()
	for _, t := range m.tokens {
		if t.SessionID == s.ID && t.Kind == model.OAuthTokenKindRefresh && t.RevokedAt == nil && t.RotatedAt == nil && now.Before(t.ExpiresAt) {
			return true
		}
	}
	return false
}

func (m *memOAuthRepo) ListLiveGrants(_ context.Context, userID uuid.UUID) ([]model.OAuthGrantView, error) {
	var out []model.OAuthGrantView
	err := m.locked(func(tx *memTx) error {
		out = []model.OAuthGrantView{}
		for _, g := range m.grants {
			if g.UserID != userID || g.RevokedAt != nil {
				continue
			}
			v := model.OAuthGrantView{Grant: *g, Client: *m.clients[g.ClientID], Sessions: []model.OAuthSession{}}
			for _, s := range m.sessions {
				if s.GrantID == g.ID && m.liveSession(s) {
					v.Sessions = append(v.Sessions, *s)
				}
			}
			sort.Slice(v.Sessions, func(i, j int) bool { return v.Sessions[i].CreatedAt.After(v.Sessions[j].CreatedAt) })
			out = append(out, v)
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Grant.CreatedAt.After(out[j].Grant.CreatedAt) })
		return nil
	})
	return out, err
}

func (m *memOAuthRepo) revokeGrant(gid uuid.UUID, at time.Time) {
	g := m.grants[gid]
	if g.RevokedAt == nil {
		g.RevokedAt = &at
	}
	for _, s := range m.sessions {
		if s.GrantID == gid {
			(&memTx{m}).revokeSessionOnly(s.ID, at)
		}
	}
}

func (m *memOAuthRepo) RevokeGrant(_ context.Context, userID, grantID uuid.UUID, at time.Time) error {
	return m.locked(func(tx *memTx) error {
		g, ok := m.grants[grantID]
		if !ok || g.UserID != userID || g.RevokedAt != nil {
			return model.ErrNotFound
		}
		m.revokeGrant(grantID, at)
		return nil
	})
}

func (m *memOAuthRepo) RevokeUserSession(ctx context.Context, userID, grantID, sessionID uuid.UUID, at time.Time) error {
	return m.locked(func(tx *memTx) error {
		s, ok := m.sessions[sessionID]
		if !ok || s.GrantID != grantID || s.RevokedAt != nil {
			return model.ErrNotFound
		}
		g := m.grants[grantID]
		if g.UserID != userID || g.RevokedAt != nil {
			return model.ErrNotFound
		}
		return tx.RevokeSession(ctx, sessionID, at)
	})
}

func (m *memOAuthRepo) RevokeAllUserGrants(_ context.Context, userID uuid.UUID, at time.Time) error {
	return m.locked(func(tx *memTx) error {
		for id, g := range m.grants {
			if g.UserID == userID && g.RevokedAt == nil {
				m.revokeGrant(id, at)
			}
		}
		return nil
	})
}

// --- transaction operations ---

func (tx *memTx) state(hash string) (*model.OAuthTokenState, error) {
	m := tx.m
	t, ok := m.tokens[hash]
	if !ok {
		return nil, model.ErrNotFound
	}
	s := m.sessions[t.SessionID]
	g := m.grants[s.GrantID]
	c := m.clients[g.ClientID]
	u, err := m.users.GetByID(context.Background(), g.UserID)
	if err != nil {
		return nil, model.ErrNotFound
	}
	st := &model.OAuthTokenState{Token: *t, Session: *s, Grant: *g, Client: *c,
		UserEmail: u.Email, UserGlobalRole: u.GlobalRole, UserActive: u.IsActive}
	if t.ParentTokenHash != nil {
		if p, ok := m.tokens[*t.ParentTokenHash]; ok {
			st.ParentFound = true
			st.ParentRevoked = p.RevokedAt != nil
			exp := p.ExpiresAt
			st.ParentExpiresAt = &exp
		}
	}
	return st, nil
}

func (tx *memTx) LockCode(_ context.Context, hash string) (*model.OAuthAuthorizationCode, error) {
	c, ok := tx.m.codes[hash]
	if !ok {
		return nil, model.ErrNotFound
	}
	cp := *c
	return &cp, nil
}

func (tx *memTx) GetGrantState(_ context.Context, gid uuid.UUID) (*model.OAuthGrantState, error) {
	g, ok := tx.m.grants[gid]
	if !ok {
		return nil, model.ErrNotFound
	}
	u, err := tx.m.users.GetByID(context.Background(), g.UserID)
	active := err == nil && u.IsActive
	return &model.OAuthGrantState{Grant: *g, Client: *tx.m.clients[g.ClientID], UserActive: active}, nil
}

func (tx *memTx) BurnCode(_ context.Context, hash string, at time.Time) error {
	if c, ok := tx.m.codes[hash]; ok && c.RedeemedAt == nil {
		c.RedeemedAt = &at
	}
	return nil
}

func (tx *memTx) CreateSession(_ context.Context, s *model.OAuthSession) error {
	cp := *s
	tx.m.sessions[s.ID] = &cp
	return nil
}

func (tx *memTx) MarkCodeRedeemed(_ context.Context, hash string, sid uuid.UUID, at time.Time) error {
	c := tx.m.codes[hash]
	c.RedeemedAt = &at
	c.SessionID = &sid
	return nil
}

func (tx *memTx) InsertToken(_ context.Context, t *model.OAuthToken) error {
	cp := *t
	tx.m.tokens[t.TokenHash] = &cp
	return nil
}

func (tx *memTx) LockTokenState(_ context.Context, hash string) (*model.OAuthTokenState, error) {
	return tx.state(hash)
}

func (tx *memTx) MarkTokenRotated(_ context.Context, hash string, at time.Time) error {
	tx.m.tokens[hash].RotatedAt = &at
	return nil
}

func (tx *memTx) TouchSession(_ context.Context, sid, gid uuid.UUID, at time.Time) error {
	tx.m.touches++
	if s, ok := tx.m.sessions[sid]; ok {
		s.LastUsedAt = &at
	}
	if g, ok := tx.m.grants[gid]; ok {
		g.LastUsedAt = &at
	}
	return nil
}

func (tx *memTx) revokeSessionOnly(sid uuid.UUID, at time.Time) {
	s := tx.m.sessions[sid]
	if s.RevokedAt == nil {
		s.RevokedAt = &at
	}
	for _, t := range tx.m.tokens {
		if t.SessionID == sid && t.RevokedAt == nil {
			t.RevokedAt = &at
		}
	}
}

func (tx *memTx) RevokeSession(_ context.Context, sid uuid.UUID, at time.Time) error {
	s, ok := tx.m.sessions[sid]
	if !ok {
		return model.ErrNotFound
	}
	tx.revokeSessionOnly(sid, at)
	g := tx.m.grants[s.GrantID]
	if g.RevokedAt != nil {
		return nil
	}
	for _, other := range tx.m.sessions {
		if other.GrantID == g.ID && tx.m.liveSession(other) {
			return nil
		}
	}
	g.RevokedAt = &at
	return nil
}

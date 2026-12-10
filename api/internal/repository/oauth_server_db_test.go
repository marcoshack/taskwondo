package repository_test

// DB-backed tests for the OAuth server. The security of code redemption,
// refresh rotation and revocation rests on SQL (row locks, the partial unique
// index on live grants, ON DELETE CASCADE, the parent-token join), which the
// mock-based handler tests cannot exercise. They run only when
// TASKWONDO_TEST_DATABASE_URL points at a PostgreSQL server the test may
// create and drop databases on; each test gets a fresh database. Without it
// they skip, except in CI (CI set) or with TASKWONDO_REQUIRE_DB_TESTS=1,
// where they fail: a CI run must not pass by silently skipping them.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/lib/pq"

	"github.com/marcoshack/taskwondo/internal/database"
	"github.com/marcoshack/taskwondo/internal/model"
	"github.com/marcoshack/taskwondo/internal/repository"
	"github.com/marcoshack/taskwondo/internal/service"
)

const (
	testIssuer   = "https://taskwondo.example.com"
	testSecret   = "test-remote-mcp-client-secret-0123456789abcdef"
	testRedirect = "http://127.0.0.1:43123/callback"
)

// dbTestsRequired reports whether a missing TASKWONDO_TEST_DATABASE_URL is a
// failure rather than a skip: in CI (any non-empty CI other than "false" or
// "0"), or when TASKWONDO_REQUIRE_DB_TESTS is "1" or "true".
func dbTestsRequired(getenv func(string) string) bool {
	switch strings.ToLower(strings.TrimSpace(getenv("TASKWONDO_REQUIRE_DB_TESTS"))) {
	case "1", "true":
		return true
	}
	ci := strings.ToLower(strings.TrimSpace(getenv("CI")))
	return ci != "" && ci != "false" && ci != "0"
}

func TestDBTestsRequired(t *testing.T) {
	for env, want := range map[[2]string]bool{
		{"", ""}: false, {"", "false"}: false, {"", "0"}: false, {"0", ""}: false,
		{"", "true"}: true, {"", "1"}: true, {"", "TRUE"}: true, {"1", ""}: true, {"true", ""}: true, {"1", "false"}: true,
	} {
		got := dbTestsRequired(func(k string) string {
			switch k {
			case "TASKWONDO_REQUIRE_DB_TESTS":
				return env[0]
			case "CI":
				return env[1]
			}
			return ""
		})
		if got != want {
			t.Errorf("REQUIRE=%q CI=%q: %v, want %v", env[0], env[1], got, want)
		}
	}
}

// openTestDB creates a fresh database on the server named by
// TASKWONDO_TEST_DATABASE_URL and returns a connection to it, unmigrated.
func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("TASKWONDO_TEST_DATABASE_URL")
	if dsn == "" {
		if dbTestsRequired(os.Getenv) {
			t.Fatal("TASKWONDO_TEST_DATABASE_URL is not set, and DB-backed tests are required here (CI or TASKWONDO_REQUIRE_DB_TESTS=1)")
		}
		t.Skip("TASKWONDO_TEST_DATABASE_URL not set; skipping DB-backed test")
	}
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("opening admin connection: %v", err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "tw_oauth_test_" + hex.EncodeToString(b)
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		admin.Close()
		t.Fatalf("creating test database: %v", err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parsing dsn: %v", err)
	}
	u.Path = "/" + name
	db, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatalf("opening test database: %v", err)
	}
	db.SetMaxOpenConns(20)
	t.Cleanup(func() {
		db.Close()
		_, _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)")
		admin.Close()
	})
	return db
}

func migratedDB(t *testing.T) *sql.DB {
	t.Helper()
	db := openTestDB(t)
	if err := database.Migrate(context.Background(), db); err != nil {
		t.Fatalf("migrating: %v", err)
	}
	return db
}

type fixture struct {
	t     *testing.T
	db    *sql.DB
	repo  *repository.OAuthServerRepository
	users *repository.UserRepository
	svc   *service.OAuthServerService
	user  *model.User
	now   time.Time
	mu    sync.Mutex
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db := migratedDB(t)
	f := &fixture{t: t, db: db, repo: repository.NewOAuthServerRepository(db), users: repository.NewUserRepository(db)}
	f.now = time.Now().UTC().Truncate(time.Microsecond)
	f.svc = service.NewOAuthServerService(f.repo, f.users, nil, service.OAuthServerConfig{
		Enabled:       true,
		Issuer:        testIssuer,
		MCPResource:   testIssuer + "/mcp",
		ClientSecrets: []string{testSecret},
	})
	f.svc.SetClock(f.clock)
	f.user = f.newUser("oauth-user@example.com")
	return f
}

func (f *fixture) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fixture) advance(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}

func (f *fixture) newUser(email string) *model.User {
	f.t.Helper()
	u := &model.User{ID: uuid.New(), Email: email, DisplayName: "OAuth User", GlobalRole: "user", IsActive: true}
	if err := f.users.Create(context.Background(), u); err != nil {
		f.t.Fatalf("creating user: %v", err)
	}
	return u
}

func pkcePair() (verifier, challenge string) {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	verifier = base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

// authorize runs Allow for the user and returns the code and its verifier.
func (f *fixture) authorize(user *model.User, clientID, redirect string) (code, verifier string) {
	f.t.Helper()
	verifier, challenge := pkcePair()
	to, err := f.svc.Authorize(context.Background(), &model.AuthInfo{UserID: user.ID}, service.AuthorizeRequest{
		ClientID: clientID, RedirectURI: redirect, ResponseType: "code", State: "st",
		CodeChallenge: challenge, CodeChallengeMethod: "S256",
		UserID: user.ID.String(),
	}, true)
	if err != nil {
		f.t.Fatalf("authorize: %v", err)
	}
	u, err := url.Parse(to)
	if err != nil || u.Query().Get("code") == "" {
		f.t.Fatalf("authorize redirect %q carries no code", to)
	}
	return u.Query().Get("code"), verifier
}

func (f *fixture) redeem(code, verifier, redirect, clientID string) (*service.TokenResponse, error) {
	return f.svc.Token(context.Background(), service.TokenRequest{
		GrantType: model.OAuthGrantAuthorizationCode, ClientID: clientID, Code: code,
		RedirectURI: redirect, CodeVerifier: verifier, UserAgent: "test-agent/1.0",
	})
}

func (f *fixture) signIn() *service.TokenResponse {
	f.t.Helper()
	code, verifier := f.authorize(f.user, model.OAuthClientMCP, testRedirect)
	tok, err := f.redeem(code, verifier, testRedirect, model.OAuthClientMCP)
	if err != nil {
		f.t.Fatalf("redeem: %v", err)
	}
	return tok
}

func (f *fixture) refresh(rt string) (*service.TokenResponse, error) {
	return f.svc.Token(context.Background(), service.TokenRequest{
		GrantType: model.OAuthGrantRefreshToken, ClientID: model.OAuthClientMCP, RefreshToken: rt,
	})
}

func (f *fixture) valid(access string) bool {
	_, err := f.svc.ValidateOAuthAccessToken(context.Background(), access)
	return err == nil
}

func isOAuthErr(err error, code string) bool {
	var oe *service.OAuthError
	return errors.As(err, &oe) && oe.Code == code
}

func (f *fixture) count(query string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.db.QueryRow(query, args...).Scan(&n); err != nil {
		f.t.Fatalf("count %q: %v", query, err)
	}
	return n
}

func TestDBOAuthMigrationsUpAndDown(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	if err := database.MigrateTo(ctx, db, 62); err != nil {
		t.Fatalf("migrating to 62: %v", err)
	}
	tableCount := func() int {
		var n int
		_ = db.QueryRow(`SELECT count(*) FROM information_schema.tables WHERE table_name LIKE 'oauth\_%' AND table_name <> 'oauth_accounts'`).Scan(&n)
		return n
	}
	if n := tableCount(); n != 0 {
		t.Fatalf("oauth server tables before 63: %d", n)
	}
	if err := database.MigrateTo(ctx, db, 63); err != nil {
		t.Fatalf("migrating to 63: %v", err)
	}
	if n := tableCount(); n != 5 {
		t.Fatalf("oauth server tables at 63: %d, want 5", n)
	}
	repo := repository.NewOAuthServerRepository(db)
	var clientType string
	if err := db.QueryRow(`SELECT client_type FROM oauth_clients WHERE id = 'taskwondo-mcp'`).Scan(&clientType); err != nil || clientType != "public" {
		t.Fatalf("seeded first-party client: %q %v", clientType, err)
	}
	if err := database.MigrateTo(ctx, db, 64); err != nil {
		t.Fatalf("migrating to 64: %v", err)
	}
	c, err := repo.GetClient(ctx, model.OAuthClientMCPRemote)
	if err != nil || c.ClientType != model.OAuthClientConfidential || !c.FirstParty ||
		len(c.AllowedGrantTypes) != 1 || c.AllowedGrantTypes[0] != model.OAuthGrantTokenExchange {
		t.Fatalf("seeded remote client: %+v %v", c, err)
	}
	mcp, err := repo.GetClient(ctx, model.OAuthClientMCP)
	if err != nil || len(mcp.RedirectURIs) != 2 || mcp.AllowedResources[0] != "api" {
		t.Fatalf("first-party client: %+v %v", mcp, err)
	}
	indexCount := func() int {
		var n int
		_ = db.QueryRow(`SELECT count(*) FROM pg_indexes WHERE indexname = 'idx_oauth_clients_registered_by_ip'`).Scan(&n)
		return n
	}
	if err := database.MigrateTo(ctx, db, 65); err != nil {
		t.Fatalf("migrating to 65: %v", err)
	}
	if n := indexCount(); n != 1 {
		t.Fatalf("registered_by_ip index at 65: %d", n)
	}
	if err := database.MigrateTo(ctx, db, 64); err != nil {
		t.Fatalf("migrating down to 64: %v", err)
	}
	if n := indexCount(); n != 0 {
		t.Fatalf("registered_by_ip index survives 65 down: %d", n)
	}
	// Run 64 down and up again, then 63 down: the schema must go back cleanly.
	if err := database.MigrateTo(ctx, db, 63); err != nil {
		t.Fatalf("migrating down to 63: %v", err)
	}
	var cols int
	_ = db.QueryRow(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'oauth_tokens' AND column_name IN ('actor_client_id', 'parent_token_hash')`).Scan(&cols)
	if cols != 0 {
		t.Fatalf("exchange columns survive 64 down: %d", cols)
	}
	if _, err := repo.GetClient(ctx, model.OAuthClientMCPRemote); !errors.Is(err, model.ErrNotFound) && err == nil {
		t.Fatalf("remote client survives 64 down")
	}
	if err := database.MigrateTo(ctx, db, 62); err != nil {
		t.Fatalf("migrating down to 62: %v", err)
	}
	if n := tableCount(); n != 0 {
		t.Fatalf("oauth server tables after 63 down: %d", n)
	}
	if err := database.Migrate(ctx, db); err != nil {
		t.Fatalf("migrating up again: %v", err)
	}
	if n := tableCount(); n != 5 {
		t.Fatalf("oauth server tables after re-up: %d", n)
	}
}

func TestDBOAuthConcurrentAllowOneLiveGrant(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	ids := make([]uuid.UUID, 16)
	errs := make([]error, 16)
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			g, err := f.repo.UpsertLiveGrant(ctx, &model.OAuthGrant{
				ID: uuid.New(), UserID: f.user.ID, ClientID: model.OAuthClientMCP,
				Resource: testIssuer + "/api", Scope: model.OAuthScope,
			})
			errs[i] = err
			if g != nil {
				ids[i] = g.ID
			}
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("upsert %d: %v", i, err)
		}
		if ids[i] != ids[0] {
			t.Fatalf("concurrent Allow produced two grants: %s and %s", ids[0], ids[i])
		}
	}
	if n := f.count(`SELECT count(*) FROM oauth_grants WHERE user_id = $1 AND revoked_at IS NULL`, f.user.ID); n != 1 {
		t.Fatalf("live grants = %d, want 1", n)
	}
	// Also through the service: concurrent Allow decisions share the grant.
	var wg2 sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg2.Add(1)
		go func() {
			defer wg2.Done()
			f.authorize(f.user, model.OAuthClientMCP, testRedirect)
		}()
	}
	wg2.Wait()
	if n := f.count(`SELECT count(*) FROM oauth_grants WHERE user_id = $1`, f.user.ID); n != 1 {
		t.Fatalf("grants after concurrent Allow = %d, want 1", n)
	}
}

func TestDBOAuthCodeRedemptionAndReuse(t *testing.T) {
	f := newFixture(t)
	other := f.signIn() // a second device that must survive everything below

	code, verifier := f.authorize(f.user, model.OAuthClientMCP, testRedirect)
	tok, err := f.redeem(code, verifier, testRedirect, model.OAuthClientMCP)
	if err != nil {
		t.Fatalf("redeem: %v", err)
	}
	if !strings.HasPrefix(tok.AccessToken, "twko_") || !strings.HasPrefix(tok.RefreshToken, "twkor_") || tok.ExpiresIn != 3600 {
		t.Fatalf("unexpected token response %+v", tok)
	}
	if !f.valid(tok.AccessToken) {
		t.Fatal("fresh access token refused")
	}
	var ua string
	_ = f.db.QueryRow(`SELECT s.user_agent FROM oauth_sessions s JOIN oauth_authorization_codes c ON c.session_id = s.id WHERE c.code_hash = $1`,
		service.HashOAuthSecret(code)).Scan(&ua)
	if ua != "test-agent/1.0" {
		t.Fatalf("session user agent = %q", ua)
	}

	// Reuse revokes the session the code created, and only that one.
	if _, err := f.redeem(code, verifier, testRedirect, model.OAuthClientMCP); !isOAuthErr(err, "invalid_grant") {
		t.Fatalf("reuse: %v", err)
	}
	if f.valid(tok.AccessToken) {
		t.Fatal("access token of a reused code still valid")
	}
	if !f.valid(other.AccessToken) {
		t.Fatal("reuse revoked another device's session")
	}
}

func TestDBOAuthBurnedCodeRevokesNothing(t *testing.T) {
	f := newFixture(t)
	other := f.signIn()

	code, verifier := f.authorize(f.user, model.OAuthClientMCP, testRedirect)
	wrong, _ := pkcePair()
	if _, err := f.redeem(code, wrong, testRedirect, model.OAuthClientMCP); !isOAuthErr(err, "invalid_grant") {
		t.Fatalf("wrong verifier: %v", err)
	}
	var redeemed sql.NullTime
	var session uuid.NullUUID
	_ = f.db.QueryRow(`SELECT redeemed_at, session_id FROM oauth_authorization_codes WHERE code_hash = $1`,
		service.HashOAuthSecret(code)).Scan(&redeemed, &session)
	if !redeemed.Valid || session.Valid {
		t.Fatalf("burned code: redeemed=%v session=%v", redeemed, session)
	}
	// The correct verifier no longer works, and the retry revokes nothing.
	if _, err := f.redeem(code, verifier, testRedirect, model.OAuthClientMCP); !isOAuthErr(err, "invalid_grant") {
		t.Fatalf("retry of burned code: %v", err)
	}
	if !f.valid(other.AccessToken) {
		t.Fatal("retry of a burned code revoked another session")
	}
	// Wrong redirect burns too.
	code2, verifier2 := f.authorize(f.user, model.OAuthClientMCP, testRedirect)
	if _, err := f.redeem(code2, verifier2, "http://127.0.0.1:1/callback", model.OAuthClientMCP); !isOAuthErr(err, "invalid_grant") {
		t.Fatalf("wrong redirect: %v", err)
	}
	if _, err := f.redeem(code2, verifier2, testRedirect, model.OAuthClientMCP); !isOAuthErr(err, "invalid_grant") {
		t.Fatalf("redeem after wrong redirect: %v", err)
	}
	if !f.valid(other.AccessToken) {
		t.Fatal("burned code revoked another session")
	}
}

func TestDBOAuthCodeExpiry(t *testing.T) {
	f := newFixture(t)
	code, verifier := f.authorize(f.user, model.OAuthClientMCP, testRedirect)
	f.advance(61 * time.Second)
	if _, err := f.redeem(code, verifier, testRedirect, model.OAuthClientMCP); !isOAuthErr(err, "invalid_grant") {
		t.Fatalf("expired code: %v", err)
	}
}

func TestDBOAuthConcurrentDoubleRedemption(t *testing.T) {
	f := newFixture(t)
	code, verifier := f.authorize(f.user, model.OAuthClientMCP, testRedirect)
	var wg sync.WaitGroup
	results := make([]*service.TokenResponse, 2)
	errs := make([]error, 2)
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = f.redeem(code, verifier, testRedirect, model.OAuthClientMCP)
		}(i)
	}
	close(start)
	wg.Wait()
	wins := 0
	var winner *service.TokenResponse
	for i := range errs {
		if errs[i] == nil {
			wins++
			winner = results[i]
		} else if !isOAuthErr(errs[i], "invalid_grant") {
			t.Fatalf("loser got %v, want invalid_grant", errs[i])
		}
	}
	if wins != 1 {
		t.Fatalf("%d redemptions succeeded, want exactly 1", wins)
	}
	// The loser saw the winner's session after the lock cleared and revoked it.
	if f.valid(winner.AccessToken) {
		t.Fatal("double redemption left the winner's session alive")
	}
	if n := f.count(`SELECT count(*) FROM oauth_sessions`); n != 1 {
		t.Fatalf("sessions = %d, want 1", n)
	}
}

func TestDBOAuthRefreshRotationGraceAndReplay(t *testing.T) {
	f := newFixture(t)
	other := f.signIn()
	tok := f.signIn()

	f.advance(time.Minute)
	next, err := f.refresh(tok.RefreshToken)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	var expires time.Time
	_ = f.db.QueryRow(`SELECT expires_at FROM oauth_tokens WHERE token_hash = $1`, service.HashOAuthSecret(next.RefreshToken)).Scan(&expires)
	if want := f.clock().Add(30 * 24 * time.Hour); !expires.Equal(want) {
		t.Fatalf("sliding refresh expiry = %v, want %v", expires, want)
	}

	// Within the grace window: refused, session kept.
	f.advance(5 * time.Second)
	if _, err := f.refresh(tok.RefreshToken); !isOAuthErr(err, "invalid_grant") {
		t.Fatalf("grace re-presentation: %v", err)
	}
	if !f.valid(next.AccessToken) {
		t.Fatal("a re-presentation inside the grace window revoked the session")
	}

	// After it: replay, the session dies, the other device survives.
	f.advance(10 * time.Second)
	if _, err := f.refresh(tok.RefreshToken); !isOAuthErr(err, "invalid_grant") {
		t.Fatalf("replay: %v", err)
	}
	if f.valid(next.AccessToken) {
		t.Fatal("replay did not revoke the session")
	}
	if _, err := f.refresh(next.RefreshToken); !isOAuthErr(err, "invalid_grant") {
		t.Fatalf("refresh in a revoked session: %v", err)
	}
	if !f.valid(other.AccessToken) {
		t.Fatal("replay revoked another session")
	}
	if _, err := f.refresh(other.RefreshToken); err != nil {
		t.Fatalf("other session refresh: %v", err)
	}
}

func TestDBOAuthConcurrentDoubleRefresh(t *testing.T) {
	f := newFixture(t)
	tok := f.signIn()
	var wg sync.WaitGroup
	results := make([]*service.TokenResponse, 2)
	errs := make([]error, 2)
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = f.refresh(tok.RefreshToken)
		}(i)
	}
	close(start)
	wg.Wait()
	wins := 0
	var winner *service.TokenResponse
	for i := range errs {
		if errs[i] == nil {
			wins++
			winner = results[i]
		} else if !isOAuthErr(errs[i], "invalid_grant") {
			t.Fatalf("loser got %v", errs[i])
		}
	}
	if wins != 1 {
		t.Fatalf("%d refreshes succeeded, want exactly 1", wins)
	}
	// The loser fell inside the grace window: the session survives.
	if !f.valid(winner.AccessToken) {
		t.Fatal("a concurrent double refresh revoked the session")
	}
}

func TestDBOAuthIdleSessionDies(t *testing.T) {
	f := newFixture(t)
	tok := f.signIn()
	f.advance(30*24*time.Hour + time.Second)
	if _, err := f.refresh(tok.RefreshToken); !isOAuthErr(err, "invalid_grant") {
		t.Fatalf("30-day idle refresh: %v", err)
	}
}

func TestDBOAuthRevocationCascade(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := f.signIn()
	b := f.signIn()

	views, err := f.repo.ListLiveGrants(ctx, f.user.ID)
	if err != nil || len(views) != 1 || len(views[0].Sessions) != 2 {
		t.Fatalf("list: %+v %v", views, err)
	}
	grantID := views[0].Grant.ID

	// RFC 7009 on an access token revokes only itself.
	if err := f.svc.Revoke(ctx, a.AccessToken, ""); err != nil {
		t.Fatalf("revoke access: %v", err)
	}
	if f.valid(a.AccessToken) {
		t.Fatal("revoked access token still valid")
	}
	if _, err := f.refresh(a.RefreshToken); err != nil {
		t.Fatalf("session of a revoked access token should live on: %v", err)
	}

	// A refresh token revokes its session; the grant lives while b does.
	views, _ = f.repo.ListLiveGrants(ctx, f.user.ID)
	if len(views[0].Sessions) != 2 {
		t.Fatalf("sessions = %d", len(views[0].Sessions))
	}
	if err := f.svc.Revoke(ctx, b.RefreshToken, model.OAuthClientMCP); err != nil {
		t.Fatalf("revoke refresh: %v", err)
	}
	if f.valid(b.AccessToken) {
		t.Fatal("session revoke left its access token valid")
	}
	views, _ = f.repo.ListLiveGrants(ctx, f.user.ID)
	if len(views) != 1 || len(views[0].Sessions) != 1 {
		t.Fatalf("after one session revoke: %+v", views)
	}
	// Revoking the last session revokes the grant.
	last := views[0].Sessions[0]
	if err := f.svc.RevokeSession(ctx, f.user.ID, grantID, last.ID); err != nil {
		t.Fatalf("revoke last session: %v", err)
	}
	views, _ = f.repo.ListLiveGrants(ctx, f.user.ID)
	if len(views) != 0 {
		t.Fatalf("grant survives its last session: %+v", views)
	}
	if err := f.svc.RevokeSession(ctx, f.user.ID, grantID, last.ID); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("second revoke: %v", err)
	}
	if err := f.svc.RevokeGrant(ctx, f.user.ID, grantID); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("revoke revoked grant: %v", err)
	}
	// Unknown tokens answer without error.
	if err := f.svc.Revoke(ctx, "twko_"+strings.Repeat("a", 64), ""); err != nil {
		t.Fatalf("unknown token revoke: %v", err)
	}
}

func TestDBOAuthRevokeGrantAndCredentialReset(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := f.signIn()
	views, _ := f.repo.ListLiveGrants(ctx, f.user.ID)
	other := f.newUser("someone-else@example.com")
	if err := f.svc.RevokeGrant(ctx, other.ID, views[0].Grant.ID); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("revoking another user's grant: %v", err)
	}
	if err := f.svc.RevokeGrant(ctx, f.user.ID, views[0].Grant.ID); err != nil {
		t.Fatalf("revoke grant: %v", err)
	}
	if f.valid(a.AccessToken) {
		t.Fatal("grant revoke left a token valid")
	}

	b := f.signIn()
	child := f.exchangeChild(f.user)
	if err := f.svc.RevokeAllForUser(ctx, f.user.ID); err != nil {
		t.Fatalf("revoke all: %v", err)
	}
	if f.valid(b.AccessToken) || f.valid(child) {
		t.Fatal("credential reset left a token valid")
	}
	if n := f.count(`SELECT count(*) FROM oauth_grants WHERE user_id = $1 AND revoked_at IS NULL`, f.user.ID); n != 0 {
		t.Fatalf("live grants after reset = %d", n)
	}
}

// registerConnector registers a dynamic client and signs the user in to it,
// returning the connector's MCP-resource access token.
func (f *fixture) connectorToken(user *model.User) *service.TokenResponse {
	f.t.Helper()
	c, err := f.svc.Register(context.Background(), service.RegisterRequest{
		ClientName: "Claude", RedirectURIs: []string{"https://connector.example.com/callback"},
	}, "198.51.100.7")
	if err != nil {
		f.t.Fatalf("register: %v", err)
	}
	code, verifier := f.authorize(user, c.ID, "https://connector.example.com/callback")
	tok, err := f.redeem(code, verifier, "https://connector.example.com/callback", c.ID)
	if err != nil {
		f.t.Fatalf("connector redeem: %v", err)
	}
	return tok
}

func basic(id, secret string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(id)+":"+url.QueryEscape(secret)))
}

func (f *fixture) exchange(subject string) (*service.TokenResponse, error) {
	return f.svc.Token(context.Background(), service.TokenRequest{
		AuthorizationHeader: basic(model.OAuthClientMCPRemote, testSecret),
		GrantType:           model.OAuthGrantTokenExchange,
		SubjectToken:        subject,
		SubjectTokenType:    model.OAuthTokenTypeAccessToken,
	})
}

func (f *fixture) exchangeChild(user *model.User) string {
	f.t.Helper()
	conn := f.connectorToken(user)
	child, err := f.exchange(conn.AccessToken)
	if err != nil {
		f.t.Fatalf("exchange: %v", err)
	}
	return child.AccessToken
}

func TestDBOAuthExchangeParentJoin(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	conn := f.connectorToken(f.user)

	// The connector's token is for the MCP resource: the API refuses it.
	if _, err := f.svc.ValidateOAuthAccessToken(ctx, conn.AccessToken); !errors.Is(err, model.ErrOAuthWrongResource) {
		t.Fatalf("connector token at the API: %v", err)
	}
	child, err := f.exchange(conn.AccessToken)
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	if child.ExpiresIn > 300 || child.RefreshToken != "" || child.IssuedTokenType != model.OAuthTokenTypeAccessToken {
		t.Fatalf("exchange response %+v", child)
	}
	info, err := f.svc.ValidateOAuthAccessToken(ctx, child.AccessToken)
	if err != nil || info.Actor != model.OAuthClientMCPRemote || !strings.HasPrefix(info.ClientID, "tc_") {
		t.Fatalf("child principal %+v %v", info, err)
	}
	// An exchanged token cannot itself be exchanged.
	if _, err := f.exchange(child.AccessToken); !isOAuthErr(err, "invalid_request") {
		t.Fatalf("exchanging a child: %v", err)
	}
	// Revoking the parent kills the child on its next request.
	if err := f.svc.Revoke(ctx, conn.AccessToken, ""); err != nil {
		t.Fatalf("revoke parent: %v", err)
	}
	if f.valid(child.AccessToken) {
		t.Fatal("child survives its revoked parent")
	}
	if _, err := f.exchange(conn.AccessToken); !isOAuthErr(err, "invalid_request") {
		t.Fatalf("exchange of a revoked subject: %v", err)
	}

	// Deleting a parent cascades to its children.
	conn2 := f.connectorToken(f.user)
	child2, err := f.exchange(conn2.AccessToken)
	if err != nil {
		t.Fatalf("exchange 2: %v", err)
	}
	if _, err := f.db.Exec(`DELETE FROM oauth_tokens WHERE token_hash = $1`, service.HashOAuthSecret(conn2.AccessToken)); err != nil {
		t.Fatalf("deleting parent: %v", err)
	}
	if n := f.count(`SELECT count(*) FROM oauth_tokens WHERE token_hash = $1`, service.HashOAuthSecret(child2.AccessToken)); n != 0 {
		t.Fatal("child survives the deletion of its parent")
	}
}

// Registration counts an address's never-consented clients of the last 24
// hours and refuses the one over OAUTH_REGISTER_MAX_PENDING_PER_IP; the
// count reads the registered_by_ip index.
func TestDBOAuthRegisterPendingCapPerIP(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	svc := service.NewOAuthServerService(f.repo, f.users, nil, service.OAuthServerConfig{
		Enabled: true, Issuer: testIssuer, MCPResource: testIssuer + "/mcp", ClientSecrets: []string{testSecret},
		RegisterMaxPendingPerIP: 2,
	})
	const ip, other = "198.51.100.7", "2001:db8:1:2::/64"
	cb := "https://connector.example.com/callback"
	register := func(from string) (*model.OAuthClient, error) {
		return svc.Register(ctx, service.RegisterRequest{RedirectURIs: []string{cb}}, from)
	}
	first, err := register(ip)
	if err != nil {
		t.Fatalf("register 1: %v", err)
	}
	second, err := register(ip)
	if err != nil {
		t.Fatalf("register 2: %v", err)
	}
	var oe *service.OAuthError
	if _, err := register(ip); !errors.As(err, &oe) || oe.Status != 503 || oe.Code != "temporarily_unavailable" || oe.RetryAfter == 0 {
		t.Fatalf("over the per-address cap: %v", err)
	}
	if _, err := register(other); err != nil {
		t.Fatalf("another address: %v", err)
	}
	if n := f.count(`SELECT count(*) FROM oauth_clients WHERE registered_by_ip = $1`, ip); n != 2 {
		t.Fatalf("clients from %s: %d", ip, n)
	}
	countFrom := func(addr string) int {
		n, err := f.repo.CountPendingDynamicClientsFromIP(ctx, addr, time.Now().Add(-service.PendingDynamicClientTTL))
		if err != nil {
			t.Fatalf("counting: %v", err)
		}
		return n
	}
	if n := countFrom(ip); n != 2 {
		t.Fatalf("pending from %s: %d", ip, n)
	}
	if n := countFrom(other); n != 1 {
		t.Fatalf("pending from %s: %d", other, n)
	}
	// A consented client and one older than 24 hours no longer count.
	f.authorize(f.user, first.ID, cb)
	if _, err := f.db.Exec(`UPDATE oauth_clients SET created_at = now() - interval '25 hours' WHERE id = $1`, second.ID); err != nil {
		t.Fatalf("aging: %v", err)
	}
	if n := countFrom(ip); n != 0 {
		t.Fatalf("pending from %s after consent and aging: %d", ip, n)
	}
	if _, err := register(ip); err != nil {
		t.Fatalf("register after room freed: %v", err)
	}

	// The planner can answer the count from the index (sequential scans
	// discouraged, since a handful of rows would always be scanned).
	conn, err := f.db.Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SET enable_seqscan = off`); err != nil {
		t.Fatalf("set: %v", err)
	}
	rows, err := conn.QueryContext(ctx, `EXPLAIN SELECT count(*) FROM oauth_clients c
		 WHERE c.registered_by_ip = $1 AND c.created_at > $2
		   AND c.first_party = false AND c.id LIKE 'tc\_%'
		   AND NOT EXISTS (SELECT 1 FROM oauth_grants g WHERE g.client_id = c.id)`, ip, time.Now().Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan: %v", err)
		}
		plan.WriteString(line + "\n")
	}
	if !strings.Contains(plan.String(), "idx_oauth_clients_registered_by_ip") {
		t.Fatalf("count does not use the registered_by_ip index:\n%s", plan.String())
	}
}

func TestDBOAuthCleanup(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	tok := f.signIn()
	conn := f.connectorToken(f.user)
	_ = conn
	// A never-consented dynamic client, registered 25 hours ago, and one
	// registered 23 hours ago that cleanup keeps.
	unused, err := f.svc.Register(ctx, service.RegisterRequest{RedirectURIs: []string{"https://x.example.com/cb"}}, "")
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := f.db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	fresh, err := f.svc.Register(ctx, service.RegisterRequest{RedirectURIs: []string{"https://y.example.com/cb"}}, "")
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	mustExec(`UPDATE oauth_clients SET created_at = now() - interval '25 hours' WHERE id = $1`, unused.ID)
	mustExec(`UPDATE oauth_clients SET created_at = now() - interval '23 hours' WHERE id = $1`, fresh.ID)
	// Only the fresh one counts toward the registration cap (the connector
	// has a grant, the old one is past its 24 hours).
	if n, err := f.repo.CountPendingDynamicClients(ctx, time.Now().Add(-service.PendingDynamicClientTTL)); err != nil || n != 1 {
		t.Fatalf("pending clients: %d %v", n, err)
	}
	// Age everything of the first-party session: tokens and codes expired two
	// days ago, the session revoked 31 days ago.
	mustExec(`UPDATE oauth_tokens SET expires_at = now() - interval '2 days'
	          WHERE session_id = (SELECT session_id FROM oauth_tokens WHERE token_hash = $1)`, service.HashOAuthSecret(tok.AccessToken))
	mustExec(`UPDATE oauth_authorization_codes SET expires_at = now() - interval '2 days'`)
	mustExec(`UPDATE oauth_sessions SET revoked_at = now() - interval '31 days'
	          WHERE grant_id IN (SELECT id FROM oauth_grants WHERE client_id = 'taskwondo-mcp')`)
	mustExec(`UPDATE oauth_grants SET revoked_at = now() - interval '31 days' WHERE client_id = 'taskwondo-mcp'`)

	for name, fn := range map[string]func(context.Context) (int64, error){
		"tokens": f.repo.DeleteExpiredTokens, "codes": f.repo.DeleteExpiredCodes,
	} {
		if n, err := fn(ctx); err != nil || n == 0 {
			t.Fatalf("delete %s: %d %v", name, n, err)
		}
	}
	if n, err := f.repo.DeleteDeadSessions(ctx); err != nil || n != 1 {
		t.Fatalf("delete sessions: %d %v", n, err)
	}
	if n, err := f.repo.DeleteDeadGrants(ctx); err != nil || n != 1 {
		t.Fatalf("delete grants: %d %v", n, err)
	}
	if n, err := f.repo.DeleteUnusedDynamicClients(ctx); err != nil || n != 1 {
		t.Fatalf("delete clients: %d %v", n, err)
	}
	// The connector (with a live grant), the fresh client and the first-party
	// clients remain.
	if n := f.count(`SELECT count(*) FROM oauth_clients`); n != 4 {
		t.Fatalf("clients left = %d, want 4", n)
	}
	if n := f.count(`SELECT count(*) FROM oauth_grants`); n != 1 {
		t.Fatalf("grants left = %d, want 1 (the connector's)", n)
	}
}

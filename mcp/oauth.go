package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// The first-party OAuth client, per the "Client migration guide" in
// docs/specs/oauth.md: discovery with a legacy fallback, authorization code +
// PKCE over a loopback redirect, rotating refresh under a cross-process lock.

// loginTimeout is how long a sign-in waits for the browser; a variable so a
// test can shorten it.
var loginTimeout = 5 * time.Minute

const (
	oauthScope         = "taskwondo"
	refreshEarly       = 60 * time.Second
	revokeTimeout      = 5 * time.Second
	discoveryBodyLimit = 256 << 10
)

var (
	// errSessionEnded is the tool result once the server answered
	// invalid_grant to a refresh: the session was revoked, replayed or idle.
	errSessionEnded = errors.New("Your Taskwondo session ended; run the login tool to sign in again.")
	// errNotSignedIn is precedence step 5.
	errNotSignedIn = errors.New("Not signed in. Run the login tool, or set TASKWONDO_API_KEY.")
	// errDiscoveryUnavailable: discovery got no answer, a 5xx or a 429. That
	// says nothing about whether the server supports OAuth, so the sign-in
	// stops instead of falling back to minting a permanent key.
	errDiscoveryUnavailable = errors.New("Taskwondo is not reachable right now; try again")
)

// oauthServer is what discovery learned about a server that supports
// first-party OAuth sign-in.
type oauthServer struct {
	issuer             string
	resource           string
	authEndpoint       string
	tokenEndpoint      string
	revocationEndpoint string
	issParamSupported  bool
}

// discoverOAuth decides between OAuth and the legacy flow. A nil server with a
// nil error means legacy: the server predates OAuth, has it off, sits behind a
// proxy that does not forward the well-known paths (a 404, or the web app's
// HTML), or advertises another issuer or endpoints off the issuer's origin
// (then notice explains it). No answer, a 5xx or a 429 is
// errDiscoveryUnavailable: a server having a bad moment is not a reason to
// mint a permanent key.
func discoverOAuth(ctx context.Context, httpc *http.Client, base string) (srv *oauthServer, notice string, err error) {
	var prm struct {
		Resource string `json:"resource"`
	}
	status, err := getJSON(ctx, httpc, base+"/.well-known/oauth-protected-resource/api", &prm)
	if err != nil || retryableStatus(status) {
		return nil, "", errDiscoveryUnavailable
	}
	if status != http.StatusOK || prm.Resource == "" {
		return nil, "", nil
	}
	resource, cerr := canonicalURL(prm.Resource)
	if cerr != nil || resource != base+"/api" {
		return nil, "", nil
	}

	var meta struct {
		Issuer                 string   `json:"issuer"`
		AuthorizationEndpoint  string   `json:"authorization_endpoint"`
		TokenEndpoint          string   `json:"token_endpoint"`
		RevocationEndpoint     string   `json:"revocation_endpoint"`
		GrantTypesSupported    []string `json:"grant_types_supported"`
		CodeChallengeMethods   []string `json:"code_challenge_methods_supported"`
		IssParameterSupported  bool     `json:"authorization_response_iss_parameter_supported"`
		ResponseTypesSupported []string `json:"response_types_supported"`
	}
	status, err = getJSON(ctx, httpc, base+"/.well-known/oauth-authorization-server", &meta)
	if err != nil || retryableStatus(status) {
		return nil, "", errDiscoveryUnavailable
	}
	if status != http.StatusOK || meta.Issuer == "" {
		return nil, "", nil
	}
	if meta.Issuer != base {
		return nil, fmt.Sprintf("This server's BASE_URL is %s; signing in with a permanent key instead. "+
			"Ask the administrator to fix BASE_URL, or set TASKWONDO_URL to it.", meta.Issuer), nil
	}
	if meta.GrantTypesSupported != nil && !contains(meta.GrantTypesSupported, "authorization_code") {
		return nil, "", nil
	}
	if meta.CodeChallengeMethods != nil && !contains(meta.CodeChallengeMethods, "S256") {
		return nil, "", nil
	}
	if !isHTTPURL(meta.AuthorizationEndpoint) || !isHTTPURL(meta.TokenEndpoint) {
		return nil, "", nil
	}
	// Every endpoint must live on the issuer's origin: the token endpoint
	// receives codes and refresh tokens, and the consent page must be the
	// server the user meant to sign in to.
	if !sameOrigin(meta.AuthorizationEndpoint, meta.Issuer) || !sameOrigin(meta.TokenEndpoint, meta.Issuer) ||
		(meta.RevocationEndpoint != "" && !sameOrigin(meta.RevocationEndpoint, meta.Issuer)) {
		return nil, fmt.Sprintf("This server advertises sign-in endpoints outside %s; signing in with a permanent key instead. "+
			"Ask the administrator to check BASE_URL and the proxy configuration.", meta.Issuer), nil
	}
	srv = &oauthServer{
		issuer:            meta.Issuer,
		resource:          resource,
		authEndpoint:      meta.AuthorizationEndpoint,
		tokenEndpoint:     meta.TokenEndpoint,
		issParamSupported: meta.IssParameterSupported,
	}
	if meta.RevocationEndpoint != "" {
		srv.revocationEndpoint = meta.RevocationEndpoint
	}
	return srv, "", nil
}

// retryableStatus is an answer that says the server is busy or broken, not
// what it supports.
func retryableStatus(status int) bool {
	return status == http.StatusTooManyRequests || status >= 500
}

// issuerEndpoint is a stored endpoint when it is on the issuer's origin, and
// otherwise the issuer's own path for it, so a tampered or stale token file
// cannot send a refresh token to another host.
func issuerEndpoint(stored, issuer, path string) string {
	if stored != "" && sameOrigin(stored, issuer) {
		return stored
	}
	return issuer + path
}

// withoutRedirects is httpc refusing to follow redirects: a token or revoke
// POST carries a code or a refresh token, and a 3xx must not forward it.
// The 3xx comes back as the answer, which the callers treat as an error.
func withoutRedirects(httpc *http.Client) *http.Client {
	c := http.Client{}
	if httpc != nil {
		c = *httpc
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &c
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

func isHTTPURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// getJSON fetches a JSON document. A non-JSON body (the SPA's HTML) leaves out
// zero and is not an error; only a transport failure is.
func getJSON(ctx context.Context, httpc *http.Client, target string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent())
	resp, err := httpc.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, discoveryBodyLimit))
	if err != nil {
		return 0, err
	}
	// Anything but a JSON body leaves out untouched: the caller sees empty fields.
	if mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mt == "" || mt == "application/json" {
		_ = json.Unmarshal(body, out)
	}
	return resp.StatusCode, nil
}

// randomURLToken is n random bytes, base64url without padding.
func randomURLToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// authorizationResult is what the loopback callback delivered.
type authorizationResult struct {
	code string
	err  error
}

// oauthErrorCode keeps an OAuth error code short and printable for a tool result.
func oauthErrorCode(s string) string {
	if s == "" {
		return "unknown_error"
	}
	return sanitizeErrorCode(s)
}

// newCallbackHandler serves /callback for one sign-in. Only a request whose
// state matches exactly, and whose iss is the discovered issuer, ends the
// wait; anything else gets a static 400 and the listener keeps waiting. No
// page interpolates a query parameter.
func newCallbackHandler(state, issuer string, requireIss bool, results chan<- authorizationResult) http.Handler {
	deliver := newOneShot(results)
	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query()
		gotState := q.Get("state")
		if len(q["state"]) != 1 || subtle.ConstantTimeCompare([]byte(gotState), []byte(state)) != 1 {
			writeStaticPage(w, http.StatusBadRequest, pageInvalidCallback)
			return
		}
		iss, hasIss := q["iss"]
		if (requireIss || hasIss) && (len(iss) != 1 || iss[0] != issuer) {
			writeStaticPage(w, http.StatusBadRequest, pageInvalidCallback)
			return
		}
		var res authorizationResult
		page := pageSignedIn
		switch {
		case q.Get("error") != "":
			res.err = fmt.Errorf("authorization was not granted (%s)", oauthErrorCode(q.Get("error")))
			page = pageSignInFailed
		case q.Get("code") == "":
			res.err = errors.New("the server sent no authorization code")
			page = pageSignInFailed
		default:
			res.code = q.Get("code")
		}
		deliver(w, res, page)
	})
	return mux
}

// newOneShot returns a function that answers the first callback with its
// page and then hands its result to the waiting sign-in; later callbacks get
// the "already done" page. The page is written and flushed before the result
// is delivered, so the listener's shutdown cannot cut the browser off.
func newOneShot(results chan<- authorizationResult) func(http.ResponseWriter, authorizationResult, string) {
	var mu sync.Mutex
	done := false
	return func(w http.ResponseWriter, res authorizationResult, page string) {
		mu.Lock()
		first := !done
		done = true
		mu.Unlock()
		if !first {
			writeStaticPage(w, http.StatusOK, pageAlreadyDone)
			return
		}
		writeStaticPage(w, http.StatusOK, page)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		results <- res
	}
}

// shutdownSoon stops a loopback listener, letting the last page finish.
func shutdownSoon(srv *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}

// tokenResponse is a token endpoint answer, success or RFC 6749 error.
type tokenResponse struct {
	AccessToken      secret `json:"access_token"`
	TokenType        string `json:"token_type"`
	ExpiresIn        int64  `json:"expires_in"`
	RefreshToken     secret `json:"refresh_token"`
	Scope            string `json:"scope"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// tokenError is an OAuth error answer from the token endpoint.
type tokenError struct {
	status int
	code   string
}

func (e *tokenError) Error() string {
	return fmt.Sprintf("token endpoint answered HTTP %d (%s)", e.status, oauthErrorCode(e.code))
}

// postTokenForm calls the token endpoint and checks a success answer carries
// a first-party token pair.
func postTokenForm(ctx context.Context, httpc *http.Client, endpoint string, form url.Values) (*tokenResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent())
	resp, err := withoutRedirects(httpc).Do(req)
	if err != nil {
		return nil, fmt.Errorf("token request failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, discoveryBodyLimit))
	if err != nil {
		return nil, fmt.Errorf("read token response: %w", err)
	}
	var tr tokenResponse
	parseErr := json.Unmarshal(body, &tr)
	if resp.StatusCode != http.StatusOK {
		code := ""
		if parseErr == nil {
			code = tr.Error
		}
		return nil, &tokenError{status: resp.StatusCode, code: code}
	}
	if parseErr != nil || !strings.HasPrefix(string(tr.AccessToken), accessTokenPrefix) ||
		!strings.HasPrefix(string(tr.RefreshToken), refreshTokenPrefix) || tr.ExpiresIn <= 0 {
		return nil, errors.New("the token endpoint sent an unusable answer")
	}
	return &tr, nil
}

// isInvalidGrant reports a refusal that means the session is gone.
func isInvalidGrant(err error) bool {
	var te *tokenError
	return errors.As(err, &te) && te.status == http.StatusBadRequest && te.code == "invalid_grant"
}

// revokeRefreshToken revokes a session, best effort.
func revokeRefreshToken(ctx context.Context, httpc *http.Client, tf *tokenFile) {
	if tf == nil || tf.RefreshToken == "" {
		return
	}
	if !isHTTPURL(tf.Issuer) {
		return
	}
	endpoint := issuerEndpoint(tf.RevocationEndpoint, tf.Issuer, "/api/v1/oauth/revoke")
	ctx, cancel := context.WithTimeout(ctx, revokeTimeout)
	defer cancel()
	form := url.Values{
		"token":           {string(tf.RefreshToken)},
		"token_type_hint": {"refresh_token"},
		"client_id":       {tf.ClientID},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", userAgent())
	if resp, err := withoutRedirects(httpc).Do(req); err == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
	}
}

// oauthLogin runs the authorization code flow with PKCE over a loopback
// redirect and returns the new token file (not yet stored).
func oauthLogin(ctx context.Context, httpc *http.Client, base string, srv *oauthServer, open browserOpener) (*tokenFile, error) {
	state := randomURLToken(32)
	verifier := randomURLToken(32)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen: %w", err)
	}
	redirectURI := fmt.Sprintf("http://127.0.0.1:%d/callback", ln.Addr().(*net.TCPAddr).Port)

	results := make(chan authorizationResult, 1)
	cb := &http.Server{
		Handler:           newCallbackHandler(state, srv.issuer, srv.issParamSupported, results),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() { _ = cb.Serve(ln) }()
	defer shutdownSoon(cb)

	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {firstPartyClientID},
		"redirect_uri":          {redirectURI},
		"state":                 {state},
		"code_challenge":        {pkceChallenge(verifier)},
		"code_challenge_method": {"S256"},
		"scope":                 {oauthScope},
		"resource":              {srv.resource},
	}
	sep := "?"
	if strings.Contains(srv.authEndpoint, "?") {
		sep = "&"
	}
	authURL := srv.authEndpoint + sep + q.Encode()
	if err := open(authURL); err != nil {
		return nil, fmt.Errorf("open browser: %w (please visit manually: %s)", err, authURL)
	}

	waitCtx, cancel := context.WithTimeout(ctx, loginTimeout)
	defer cancel()
	var res authorizationResult
	select {
	case res = <-results:
	case <-waitCtx.Done():
		return nil, errors.New("login timed out after 5 minutes")
	}
	if res.err != nil {
		return nil, res.err
	}

	tr, err := postTokenForm(ctx, httpc, srv.tokenEndpoint, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {res.code},
		"client_id":     {firstPartyClientID},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
		"resource":      {srv.resource},
	})
	if err != nil {
		return nil, fmt.Errorf("redeem authorization code: %w", err)
	}
	scope := tr.Scope
	if scope == "" {
		scope = oauthScope
	}
	return &tokenFile{
		URL:                base,
		Issuer:             srv.issuer,
		ClientID:           firstPartyClientID,
		Resource:           srv.resource,
		Scope:              scope,
		AccessToken:        tr.AccessToken,
		AccessExpiresAt:    time.Now().Add(time.Duration(tr.ExpiresIn) * time.Second).UTC().Truncate(time.Second),
		RefreshToken:       tr.RefreshToken,
		TokenEndpoint:      srv.tokenEndpoint,
		RevocationEndpoint: srv.revocationEndpoint,
	}, nil
}

// oauthTokenSource signs requests with the token file's access token and
// refreshes it under the cross-process lock.
type oauthTokenSource struct {
	store *tokenStore
	base  string
	httpc *http.Client
	now   func() time.Time

	mu sync.Mutex
	tf *tokenFile
}

func newOAuthTokenSource(store *tokenStore, base string, tf *tokenFile, httpc *http.Client) *oauthTokenSource {
	return &oauthTokenSource{store: store, base: base, tf: tf, httpc: httpc, now: time.Now}
}

func (s *oauthTokenSource) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tf.AccessToken == "" || !s.now().Add(refreshEarly).Before(s.tf.AccessExpiresAt) {
		if err := s.refreshLocked(ctx, ""); err != nil {
			return "", err
		}
	}
	return string(s.tf.AccessToken), nil
}

// Unauthorized refreshes once after the API refused token.
func (s *oauthTokenSource) Unauthorized(ctx context.Context, token string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refreshLocked(ctx, token)
}

// refreshLocked takes the file lock, re-reads the file, and refreshes only if
// the refresh token on disk is still the one this process holds: another
// process may already have rotated it. rejected is an access token the API
// refused ("" when refreshing ahead of expiry).
func (s *oauthTokenSource) refreshLocked(ctx context.Context, rejected string) error {
	unlock, err := s.store.lock(ctx)
	if err != nil {
		if errors.Is(err, errLockTimeout) {
			return err
		}
		return fmt.Errorf("could not lock the token file: %w; try again", err)
	}
	defer unlock()

	disk, err := s.store.load()
	if err != nil {
		return err
	}
	if disk == nil || !sameURL(disk.URL, s.base) || !disk.hasTokens() {
		return errSessionEnded
	}
	if disk.RefreshToken != s.tf.RefreshToken {
		// Another process refreshed; use its pair if it is still good.
		s.tf = disk
		if string(disk.AccessToken) != rejected && s.now().Add(refreshEarly).Before(disk.AccessExpiresAt) {
			return nil
		}
	}

	endpoint := issuerEndpoint(disk.TokenEndpoint, disk.Issuer, "/api/v1/oauth/token")
	clientID := disk.ClientID
	if clientID == "" {
		clientID = firstPartyClientID
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {string(disk.RefreshToken)},
		"client_id":     {clientID},
	}
	if disk.Resource != "" {
		form.Set("resource", disk.Resource)
	}
	tr, err := postTokenForm(ctx, s.httpc, endpoint, form)
	if err != nil {
		if isInvalidGrant(err) {
			tomb := disk.tombstone()
			if saveErr := s.store.save(tomb); saveErr != nil {
				return fmt.Errorf("%v (and the token file could not be updated: %v)", errSessionEnded, saveErr)
			}
			s.tf = tomb
			return errSessionEnded
		}
		return fmt.Errorf("could not refresh the Taskwondo sign-in (%v); try again", err)
	}
	next := *disk
	next.AccessToken = tr.AccessToken
	next.RefreshToken = tr.RefreshToken
	next.AccessExpiresAt = s.now().Add(time.Duration(tr.ExpiresIn) * time.Second).UTC().Truncate(time.Second)
	if tr.Scope != "" {
		next.Scope = tr.Scope
	}
	if err := s.store.save(&next); err != nil {
		return fmt.Errorf("could not store the refreshed sign-in: %w", err)
	}
	s.tf = &next
	return nil
}

// sameURL compares two base URLs in canonical form.
func sameURL(a, b string) bool {
	ca, err1 := canonicalURL(a)
	cb, err2 := canonicalURL(b)
	return err1 == nil && err2 == nil && ca == cb
}

// --- callback pages ---

// The callback pages are fixed text: nothing from the request is placed in
// them, so a crafted redirect cannot inject markup.
var (
	pageSignedIn        = staticPage(true, "You're all set!", "You are now signed in. You can close this tab.")
	pageSignInFailed    = staticPage(false, "Sign-in failed", "The sign-in did not complete. Return to your assistant and try again.")
	pageInvalidCallback = staticPage(false, "Invalid sign-in response", "This response does not belong to the sign-in in progress.")
	pageAlreadyDone     = staticPage(true, "Already done", "This sign-in has already finished. You can close this tab.")
)

func writeStaticPage(w http.ResponseWriter, status int, page string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, page)
}

// staticPage builds a callback page in the app's light theme from fixed text.
func staticPage(success bool, heading, subtitle string) string {
	iconColor, icon := "#dc2626", `<circle cx="12" cy="12" r="10"/><line x1="15" y1="9" x2="9" y2="15"/><line x1="9" y1="9" x2="15" y2="15"/>`
	iconBg := "rgba(239, 68, 68, 0.1)"
	if success {
		iconColor, icon = "#059669", `<path d="M22 11.08V12a10 10 0 1 1-5.93-9.14"/><polyline points="22 4 12 14.01 9 11.01"/>`
		iconBg = "rgba(16, 185, 129, 0.1)"
	}
	return `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>` + heading + ` — Taskwondo</title>
<style>
  *, *::before, *::after { box-sizing: border-box; margin: 0; padding: 0; }
  body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, "Helvetica Neue", Arial, sans-serif;
    background-color: #f9fafb; min-height: 100vh; display: flex; align-items: center; justify-content: center; padding: 1rem; }
  .card { background: #ffffff; border: 1px solid #e5e7eb; border-radius: 0.5rem; box-shadow: 0 1px 3px rgba(0, 0, 0, 0.1);
    padding: 2.5rem 2rem; max-width: 28rem; width: 100%; text-align: center; }
  .icon-wrap { width: 5rem; height: 5rem; margin: 0 auto 1.5rem; border-radius: 50%; background: ` + iconBg + `;
    display: flex; align-items: center; justify-content: center; }
  h1 { color: #111827; font-size: 1.25rem; font-weight: 600; margin-bottom: 0.5rem; }
  .subtitle { color: #6b7280; font-size: 0.875rem; line-height: 1.5; }
  .brand { color: #6b7280; font-size: 0.75rem; margin-top: 1.5rem; }
</style>
</head>
<body>
  <div class="card">
    <div class="icon-wrap"><svg width="48" height="48" viewBox="0 0 24 24" fill="none" stroke="` + iconColor + `" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">` + icon + `</svg></div>
    <h1>` + heading + `</h1>
    <p class="subtitle">` + subtitle + `</p>
    <p class="brand">Taskwondo</p>
  </div>
</body>
</html>`
}

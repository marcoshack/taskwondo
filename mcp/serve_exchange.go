package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

const (
	tokenExchangeGrant   = "urn:ietf:params:oauth:grant-type:token-exchange"
	accessTokenTypeURN   = "urn:ietf:params:oauth:token-type:access_token"
	remoteClientID       = "taskwondo-mcp-remote"
	subjectInvalidDesc   = "subject_token invalid"
	exchangeCacheMax     = 4096
	exchangeCacheMargin  = 30 * time.Second
	exchangeRefusedTTL   = 30 * time.Second
	exchangeHTTPTimeout  = 15 * time.Second
	exchangeResponseMax  = 64 << 10
	exchangeErrorCodeMax = 64
)

var (
	// errSubjectRefused: the API refused the connector's token. The connector
	// must refresh or sign in again, so this is the one outcome that is a 401.
	errSubjectRefused = errors.New("the access token is not valid")
	// errExchangeUnavailable: any other outcome. An outage or a
	// misconfiguration is a 503, never a 401.
	errExchangeUnavailable = errors.New("token exchange unavailable")
)

var accessTokenShape = regexp.MustCompile(`^twko_[0-9a-f]{64}$`)

type subjectKey [sha256.Size]byte

type cachedExchange struct {
	token       string
	usableUntil time.Time
}

type exchangeCall struct {
	done  chan struct{}
	token string
	ttl   time.Duration
	err   error
}

// tokenExchanger trades connector tokens (subjects) for short-lived API tokens
// with RFC 8693 token exchange, authenticated as the confidential client with
// client_secret_basic. The exchange is the subject's validation. Results are
// cached under the SHA-256 of the subject, never the subject itself.
type tokenExchanger struct {
	tokenURL string
	clientID string
	secret   secret
	http     *http.Client
	log      zerolog.Logger
	now      func() time.Time

	mu       sync.Mutex
	cache    map[subjectKey]cachedExchange
	refused  map[subjectKey]time.Time
	inflight map[subjectKey]*exchangeCall
}

func newTokenExchanger(apiURL string, clientSecret secret, log zerolog.Logger) *tokenExchanger {
	return &tokenExchanger{
		tokenURL: strings.TrimRight(apiURL, "/") + "/api/v1/oauth/token",
		clientID: remoteClientID,
		secret:   clientSecret,
		// Never follow a redirect: the request carries the client secret.
		http: &http.Client{
			Timeout:       exchangeHTTPTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		log:      log,
		now:      time.Now,
		cache:    map[subjectKey]cachedExchange{},
		refused:  map[subjectKey]time.Time{},
		inflight: map[subjectKey]*exchangeCall{},
	}
}

func hashSubject(subject string) subjectKey { return sha256.Sum256([]byte(subject)) }

// token returns an API token for subject, from the cache when it has one with
// more than the margin left, otherwise by exchanging. Concurrent requests for
// the same subject share one exchange.
func (e *tokenExchanger) token(ctx context.Context, subject string) (string, error) {
	key := hashSubject(subject)
	e.mu.Lock()
	now := e.now()
	if until, ok := e.refused[key]; ok {
		if now.Before(until) {
			e.mu.Unlock()
			return "", errSubjectRefused
		}
		delete(e.refused, key)
	}
	if c, ok := e.cache[key]; ok {
		if now.Before(c.usableUntil) {
			e.mu.Unlock()
			return c.token, nil
		}
		delete(e.cache, key)
	}
	if call, ok := e.inflight[key]; ok {
		e.mu.Unlock()
		select {
		case <-call.done:
			return call.token, call.err
		case <-ctx.Done():
			return "", errExchangeUnavailable
		}
	}
	call := &exchangeCall{done: make(chan struct{})}
	e.inflight[key] = call
	e.mu.Unlock()

	// The exchange runs detached from the caller's cancellation so the result
	// still reaches the other waiters; its own timeout bounds it.
	call.token, call.ttl, call.err = e.exchange(context.WithoutCancel(ctx), subject)

	e.mu.Lock()
	delete(e.inflight, key)
	now = e.now()
	switch {
	case call.err == nil && call.ttl > exchangeCacheMargin:
		e.storeLocked(key, cachedExchange{token: call.token, usableUntil: now.Add(call.ttl - exchangeCacheMargin)}, now)
	case errors.Is(call.err, errSubjectRefused):
		e.refuseLocked(key, now.Add(exchangeRefusedTTL), now)
	}
	e.mu.Unlock()
	close(call.done)
	return call.token, call.err
}

// forget drops subject's cached token when it is still the one that was
// refused, so the next token call exchanges again.
func (e *tokenExchanger) forget(subject, refusedToken string) {
	key := hashSubject(subject)
	e.mu.Lock()
	defer e.mu.Unlock()
	if c, ok := e.cache[key]; ok && c.token == refusedToken {
		delete(e.cache, key)
	}
}

func (e *tokenExchanger) storeLocked(key subjectKey, entry cachedExchange, now time.Time) {
	if _, exists := e.cache[key]; !exists && len(e.cache) >= exchangeCacheMax {
		for k, c := range e.cache {
			if !now.Before(c.usableUntil) {
				delete(e.cache, k)
			}
		}
		for len(e.cache) >= exchangeCacheMax {
			var oldest subjectKey
			var oldestUntil time.Time
			first := true
			for k, c := range e.cache {
				if first || c.usableUntil.Before(oldestUntil) {
					oldest, oldestUntil, first = k, c.usableUntil, false
				}
			}
			delete(e.cache, oldest)
		}
	}
	e.cache[key] = entry
}

func (e *tokenExchanger) refuseLocked(key subjectKey, until, now time.Time) {
	if _, exists := e.refused[key]; !exists && len(e.refused) >= exchangeCacheMax {
		for k, u := range e.refused {
			if !now.Before(u) {
				delete(e.refused, k)
			}
		}
		for len(e.refused) >= exchangeCacheMax {
			var oldest subjectKey
			var oldestUntil time.Time
			first := true
			for k, u := range e.refused {
				if first || u.Before(oldestUntil) {
					oldest, oldestUntil, first = k, u, false
				}
			}
			delete(e.refused, oldest)
		}
	}
	e.refused[key] = until
}

type exchangeResponse struct {
	AccessToken      string      `json:"access_token"`
	TokenType        string      `json:"token_type"`
	ExpiresIn        json.Number `json:"expires_in"`
	Error            string      `json:"error"`
	ErrorDescription string      `json:"error_description"`
}

// exchange performs one token exchange. Only the API's exact "subject_token
// invalid" answer is errSubjectRefused; everything else that is not a usable
// token is errExchangeUnavailable with one log line naming the status and the
// error code, never a token or the secret.
func (e *tokenExchanger) exchange(ctx context.Context, subject string) (string, time.Duration, error) {
	form := url.Values{
		"grant_type":         {tokenExchangeGrant},
		"subject_token":      {subject},
		"subject_token_type": {accessTokenTypeURN},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		e.log.Error().Msg("token exchange got no answer")
		return "", 0, errExchangeUnavailable
	}
	// RFC 6749 section 2.3.1: both parts form-urlencoded before Basic encoding.
	req.SetBasicAuth(url.QueryEscape(e.clientID), url.QueryEscape(string(e.secret)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent())

	resp, err := e.http.Do(req)
	if err != nil {
		e.log.Error().Msg("token exchange got no answer")
		return "", 0, errExchangeUnavailable
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, exchangeResponseMax))
	if err != nil {
		e.log.Error().Msg("token exchange got no answer")
		return "", 0, errExchangeUnavailable
	}

	var parsed exchangeResponse
	parseErr := json.Unmarshal(body, &parsed)

	if resp.StatusCode == http.StatusOK && parseErr == nil {
		secs, numErr := parsed.ExpiresIn.Int64()
		if numErr == nil && secs > 0 && accessTokenShape.MatchString(parsed.AccessToken) &&
			strings.EqualFold(parsed.TokenType, "Bearer") {
			return parsed.AccessToken, time.Duration(secs) * time.Second, nil
		}
		e.log.Error().Msgf("token exchange refused: HTTP %d error=%s", resp.StatusCode, "invalid_response")
		return "", 0, errExchangeUnavailable
	}
	if resp.StatusCode == http.StatusBadRequest && parseErr == nil &&
		parsed.Error == "invalid_request" && parsed.ErrorDescription == subjectInvalidDesc {
		return "", 0, errSubjectRefused
	}
	code := "unparseable"
	if parseErr == nil && parsed.Error != "" {
		code = sanitizeErrorCode(parsed.Error)
	}
	e.log.Error().Msgf("token exchange refused: HTTP %d error=%s", resp.StatusCode, code)
	return "", 0, errExchangeUnavailable
}

// sanitizeErrorCode keeps an OAuth error code printable and short for a log.
func sanitizeErrorCode(code string) string {
	var sb strings.Builder
	for _, r := range code {
		if sb.Len() >= exchangeErrorCodeMax {
			break
		}
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.' {
			sb.WriteRune(r)
		} else {
			sb.WriteByte('?')
		}
	}
	return sb.String()
}

// requestOutcome is what a tool call learned about the request's credential.
// When a mid-call re-exchange is refused, or the API refuses a token it just
// issued, the HTTP reply becomes the 401 or 503 instead of the JSON-RPC reply.
type requestOutcome struct {
	mu     sync.Mutex
	status int
}

func (o *requestOutcome) fail(err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if errors.Is(err, errSubjectRefused) {
		o.status = http.StatusUnauthorized
	} else if o.status == 0 {
		o.status = http.StatusServiceUnavailable
	}
}

func (o *requestOutcome) get() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.status
}

// exchangedTokenSource gives a tool the exchanged API token for its request's
// bearer. It holds the subject privately: a tool only ever sees exchanged
// tokens, through the API client.
type exchangedTokenSource struct {
	ex      *tokenExchanger
	subject secret
	outcome *requestOutcome
}

func (s *exchangedTokenSource) Token(ctx context.Context) (string, error) {
	tok, err := s.ex.token(ctx, string(s.subject))
	if err != nil {
		s.outcome.fail(err)
		return "", err
	}
	return tok, nil
}

// Unauthorized drops the refused token and exchanges again; the API client
// then retries its request once with the new token.
func (s *exchangedTokenSource) Unauthorized(ctx context.Context, token string) error {
	s.ex.forget(string(s.subject), token)
	if _, err := s.Token(ctx); err != nil {
		return err
	}
	return nil
}

// RetryRefused is called when the API refused the token it had just issued
// for the retry: nothing a client can fix, so the reply is a 503.
func (s *exchangedTokenSource) RetryRefused(context.Context) {
	s.outcome.fail(errExchangeUnavailable)
}

// exchangedCredentials is serve mode's credential resolver: the API inside the
// deployment, the request's exchanged token, and no default namespace.
type exchangedCredentials struct {
	apiURL string
	source *exchangedTokenSource
}

func (c exchangedCredentials) resolve(context.Context) (*apiCredentials, error) {
	return &apiCredentials{baseURL: c.apiURL, tokens: c.source, kind: credentialExchanged}, nil
}

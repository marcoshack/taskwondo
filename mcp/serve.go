package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mark3labs/mcp-go/server"
	"github.com/rs/zerolog"
)

// serveConfig is serve mode's configuration, read from the environment.
type serveConfig struct {
	apiURL             string
	resourceURL        string
	issuer             string
	clientSecret       secret
	addr               string
	rateLimit          int
	rateBurst          int
	trustedProxies     []netip.Prefix
	trustedProxyHops   int
	maxAttachmentBytes int64
	maxConcurrentLarge int
}

// stdioOnlyVariables configure the local server and are ignored in serve mode.
var stdioOnlyVariables = []string{"TASKWONDO_URL", "TASKWONDO_API_KEY", "TASKWONDO_NAMESPACE", "TASKWONDO_CONFIG_DIR"}

// defaultTrustedProxies is loopback plus Docker's private range, where the
// bundled nginx is.
const defaultTrustedProxies = "127.0.0.0/8,::1/128,172.16.0.0/12"

var clientSecretShape = regexp.MustCompile(`^[A-Za-z0-9_-]{32,}$`)

// loadServeConfig reads and validates the environment. A missing or malformed
// required variable is an error: a half-configured container would otherwise
// fail later, more quietly, and per user. Errors never contain the secret.
func loadServeConfig(getenv func(string) string) (*serveConfig, []string, error) {
	var warnings []string
	for _, name := range stdioOnlyVariables {
		if getenv(name) != "" {
			warnings = append(warnings, name+" is set but ignored in serve mode")
		}
	}

	cfg := &serveConfig{}

	apiURL := strings.TrimSpace(getenv("TASKWONDO_API_URL"))
	if apiURL == "" {
		return nil, warnings, errors.New("TASKWONDO_API_URL is required")
	}
	canonAPI, err := canonicalURL(apiURL)
	if err != nil {
		return nil, warnings, fmt.Errorf("TASKWONDO_API_URL %w", err)
	}
	cfg.apiURL = canonAPI

	resource := strings.TrimSpace(getenv("TASKWONDO_MCP_RESOURCE_URL"))
	if resource == "" {
		return nil, warnings, errors.New("TASKWONDO_MCP_RESOURCE_URL is required")
	}
	if cfg.resourceURL, err = canonicalURL(resource); err != nil {
		return nil, warnings, fmt.Errorf("TASKWONDO_MCP_RESOURCE_URL %w", err)
	}

	if issuer := strings.TrimSpace(getenv("TASKWONDO_MCP_ISSUER")); issuer != "" {
		if cfg.issuer, err = canonicalURL(issuer); err != nil {
			return nil, warnings, fmt.Errorf("TASKWONDO_MCP_ISSUER %w", err)
		}
	} else {
		cfg.issuer = urlOrigin(cfg.resourceURL)
	}

	sec := getenv("TASKWONDO_MCP_CLIENT_SECRET")
	if sec == "" {
		return nil, warnings, errors.New("TASKWONDO_MCP_CLIENT_SECRET is required")
	}
	if !clientSecretShape.MatchString(sec) {
		return nil, warnings, errors.New("TASKWONDO_MCP_CLIENT_SECRET is malformed: it must be at least 32 characters from A-Z, a-z, 0-9, '_' and '-'")
	}
	cfg.clientSecret = secret(sec)

	cfg.addr = strings.TrimSpace(getenv("TASKWONDO_MCP_ADDR"))
	if cfg.addr == "" {
		cfg.addr = ":8090"
	}
	if _, _, err := net.SplitHostPort(cfg.addr); err != nil {
		return nil, warnings, fmt.Errorf("TASKWONDO_MCP_ADDR %q is not a host:port listen address", cfg.addr)
	}

	if cfg.rateLimit, err = positiveIntEnv(getenv, "TASKWONDO_MCP_RATE_LIMIT", 300); err != nil {
		return nil, warnings, err
	}
	if cfg.rateBurst, err = positiveIntEnv(getenv, "TASKWONDO_MCP_RATE_BURST", 60); err != nil {
		return nil, warnings, err
	}

	proxies := getenv("TASKWONDO_MCP_TRUSTED_PROXIES")
	if strings.TrimSpace(proxies) == "" {
		proxies = defaultTrustedProxies
	}
	if cfg.trustedProxies, err = parseTrustedProxies(proxies); err != nil {
		return nil, warnings, fmt.Errorf("TASKWONDO_MCP_TRUSTED_PROXIES: %w", err)
	}
	if cfg.trustedProxyHops, err = positiveIntEnv(getenv, "TASKWONDO_MCP_TRUSTED_PROXY_HOPS", 1); err != nil {
		return nil, warnings, err
	}

	maxBytes, err := positiveIntEnv(getenv, "TASKWONDO_MCP_MAX_ATTACHMENT_BYTES", int(defaultMaxAttachmentBytes))
	if err != nil {
		return nil, warnings, err
	}
	cfg.maxAttachmentBytes = int64(maxBytes)

	if cfg.maxConcurrentLarge, err = positiveIntEnv(getenv, "TASKWONDO_MCP_MAX_CONCURRENT_ATTACHMENTS", defaultMaxLarge); err != nil {
		return nil, warnings, err
	}

	return cfg, warnings, nil
}

func positiveIntEnv(getenv func(string) string, name string, def int) (int, error) {
	raw := strings.TrimSpace(getenv(name))
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}
	return n, nil
}

// requestBodyLimit is the attachment cap in base64 plus room for the JSON-RPC
// envelope.
func (c *serveConfig) requestBodyLimit() int64 {
	return c.maxAttachmentBytes*4/3 + 1<<20
}

// metadataURL is where the resource's protected-resource metadata lives
// (RFC 9728 section 3.1: the well-known path inserted before the resource path).
func (c *serveConfig) metadataURL() string {
	return urlOrigin(c.resourceURL) + "/.well-known/oauth-protected-resource" + urlPath(c.resourceURL)
}

// remoteServer is the HTTP side of serve mode.
type remoteServer struct {
	cfg       *serveConfig
	log       zerolog.Logger
	exchanger *tokenExchanger
	// ipLimiter pays for requests that did not authenticate; subjectLimiter
	// for authenticated ones, per connector token.
	ipLimiter      *rateLimiter
	subjectLimiter *rateLimiter
	large          *largeGate
	// bodyReadTimeout bounds how long a request's body may take to arrive.
	bodyReadTimeout time.Duration
	challenge       challenger
	mcp             http.Handler
	metadata        []byte
}

func newRemoteServer(cfg *serveConfig, log zerolog.Logger) *remoteServer {
	mcpServer := newMCPServer(modeServe, nil, nil)
	streamable := server.NewStreamableHTTPServer(mcpServer,
		server.WithStateLess(true),
		server.WithDisableStreaming(true),
	)
	metadata, _ := json.Marshal(map[string]any{
		"resource":                 cfg.resourceURL,
		"authorization_servers":    []string{cfg.issuer},
		"scopes_supported":         []string{"taskwondo"},
		"bearer_methods_supported": []string{"header"},
		"resource_name":            "Taskwondo",
	})
	return &remoteServer{
		cfg:             cfg,
		log:             log,
		exchanger:       newTokenExchanger(cfg.apiURL, cfg.clientSecret, log),
		ipLimiter:       newRateLimiter(cfg.rateLimit, cfg.rateBurst),
		subjectLimiter:  newRateLimiter(cfg.rateLimit, cfg.rateBurst),
		large:           newLargeGate(cfg.maxConcurrentLarge),
		bodyReadTimeout: bodyReadTimeout,
		challenge:       challenger{metadataURL: cfg.metadataURL()},
		mcp:             streamable,
		metadata:        metadata,
	}
}

// handler routes the endpoints of serve mode; everything else is 404.
func (s *remoteServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", s.serveMCP)
	mux.HandleFunc("/.well-known/oauth-protected-resource", s.serveMetadata)
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", s.serveMetadata)
	if p := urlPath(s.cfg.resourceURL); p != "" && p != "/mcp" {
		mux.HandleFunc("/.well-known/oauth-protected-resource"+p, s.serveMetadata)
	}
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "ok")
	})
	return mux
}

func (s *remoteServer) serveMetadata(w http.ResponseWriter, r *http.Request) {
	setCORSHeaders(w)
	switch r.Method {
	case http.MethodOptions:
		writePreflight(w, "GET, OPTIONS")
	case http.MethodGet, http.MethodHead:
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(s.metadata)
	default:
		w.Header().Set("Allow", "GET, OPTIONS")
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// serveMCP is POST/GET/DELETE /mcp: CORS, then the per-IP check, then the
// bearer's shape, then the exchange that validates it, then the per-subject
// limit, and only then MCP.
//
// Every request takes a token from its IP's bucket before anything else, so
// an IP that spent it is refused before any exchange, and concurrent bad
// bearers cannot overshoot it. A request that authenticates gets the token
// back and is charged to its subject's bucket instead: many users behind one
// address (an office, a connector platform's egress) do not throttle each
// other, while a flood of bad bearers from one address still runs dry.
func (s *remoteServer) serveMCP(w http.ResponseWriter, r *http.Request) {
	setCORSHeaders(w)
	if r.Method == http.MethodOptions {
		writePreflight(w, "POST, GET, DELETE, OPTIONS")
		return
	}

	ipKey := rateLimitKey(clientIP(r, s.cfg.trustedProxies, s.cfg.trustedProxyHops))
	if ok, wait := s.ipLimiter.allow(ipKey); !ok {
		writeRateLimited(w, retryAfterSeconds(wait))
		return
	}

	bearer, present := bearerFromRequest(r)
	if !present {
		s.challenge.unauthorized(w, false)
		return
	}
	if !wellShapedAccessToken(bearer) {
		s.challenge.unauthorized(w, true)
		return
	}
	if _, err := s.exchanger.token(r.Context(), bearer); err != nil {
		// An outage keeps the token too: every request that did not
		// authenticate does, so a flood of well-shaped bearers during one is
		// still bounded.
		if errors.Is(err, errSubjectRefused) {
			s.challenge.unauthorized(w, true)
		} else {
			writeUnavailable(w)
		}
		return
	}
	s.ipLimiter.refund(ipKey)
	subjectHash := hashSubject(bearer)
	subjectKey := hex.EncodeToString(subjectHash[:])
	if ok, wait := s.subjectLimiter.allow(subjectKey); !ok {
		writeRateLimited(w, retryAfterSeconds(wait))
		return
	}

	if r.Method != http.MethodPost {
		// No server-to-client stream and no sessions to end.
		w.Header().Set("Allow", "POST, OPTIONS")
		writeEnvelopeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "only POST is supported on this endpoint")
		return
	}

	setBodyDeadline(w, r, s.bodyReadTimeout)

	// A large request holds its slot until its reply is written; a subject
	// holds at most one.
	slot := &largeSlot{gate: s.large, subject: subjectKey}
	defer slot.release()
	body, prefix, err := openBody(r.Context(), w, r, s.cfg.requestBodyLimit(), slot)
	switch {
	case errors.Is(err, errServerBusy):
		writeBusy(w, prefix)
		return
	case body.tooLarge:
		s.writeTooLarge(w)
		return
	case err != nil:
		writeEnvelopeError(w, http.StatusBadRequest, "BAD_REQUEST", "could not read the request body")
		return
	}

	outcome := &requestOutcome{}
	source := &exchangedTokenSource{ex: s.exchanger, subject: secret(bearer), outcome: outcome}
	ctx := withCredentials(r.Context(), exchangedCredentials{apiURL: s.cfg.apiURL, source: source})
	ctx = s.log.WithContext(ctx)
	ctx = withServeInfo(ctx, &serveInfo{maxAttachmentBytes: s.cfg.maxAttachmentBytes, webBaseURL: s.cfg.issuer})
	ctx = withLargeSlot(ctx, slot)
	inner := r.WithContext(ctx)
	inner.Body = body

	// The reply is held until the call is over: a tool that learned mid-call
	// that the credential is dead turns it into the 401 or the 503.
	rec := newBufferedResponse()
	s.mcp.ServeHTTP(rec, inner)

	switch {
	case body.tooLarge:
		s.writeTooLarge(w)
	case outcome.get() == http.StatusUnauthorized:
		s.challenge.unauthorized(w, true)
	case outcome.get() == http.StatusServiceUnavailable:
		writeUnavailable(w)
	default:
		rec.copyTo(w)
	}
}

func (s *remoteServer) writeTooLarge(w http.ResponseWriter) {
	writeEnvelopeError(w, http.StatusRequestEntityTooLarge, "REQUEST_TOO_LARGE",
		fmt.Sprintf("request body larger than %d bytes", s.cfg.requestBodyLimit()))
}

// bufferedResponse collects a handler's reply so it can be replaced.
type bufferedResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func newBufferedResponse() *bufferedResponse {
	return &bufferedResponse{header: http.Header{}}
}

func (b *bufferedResponse) Header() http.Header { return b.header }

func (b *bufferedResponse) WriteHeader(status int) {
	if b.status == 0 {
		b.status = status
	}
}

func (b *bufferedResponse) Write(p []byte) (int, error) {
	if b.status == 0 {
		b.status = http.StatusOK
	}
	return b.body.Write(p)
}

// Flush is a no-op: nothing streams in stateless mode.
func (b *bufferedResponse) Flush() {}

func (b *bufferedResponse) copyTo(w http.ResponseWriter) {
	dst := w.Header()
	for k, v := range b.header {
		if strings.EqualFold(k, "Access-Control-Allow-Origin") || strings.EqualFold(k, "Access-Control-Expose-Headers") {
			continue
		}
		dst[k] = v
	}
	status := b.status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	_, _ = w.Write(b.body.Bytes())
}

// runServe is `taskwondo-mcp serve`.
func runServe(getenv func(string) string) error {
	log := zerolog.New(os.Stderr).With().Timestamp().Logger()

	cfg, warnings, err := loadServeConfig(getenv)
	for _, w := range warnings {
		log.Warn().Msg(w)
	}
	if err != nil {
		log.Error().Msgf("taskwondo-mcp serve: %v", err)
		return err
	}

	rs := newRemoteServer(cfg, log)
	srv := &http.Server{
		Addr:              cfg.addr,
		Handler:           rs.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      5 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}

	ln, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		log.Error().Msgf("taskwondo-mcp serve: listen: %v", err)
		return err
	}
	log.Info().Str("addr", ln.Addr().String()).Str("resource", cfg.resourceURL).Str("issuer", cfg.issuer).
		Msg("taskwondo-mcp serve: listening")
	log.Info().Msg("token exchange enabled as client " + remoteClientID)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		log.Info().Msg("taskwondo-mcp serve: shutting down")
		return srv.Shutdown(shutdownCtx)
	}
}

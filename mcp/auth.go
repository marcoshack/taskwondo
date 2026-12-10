package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// ConfigDir returns the configuration directory path.
func ConfigDir() string {
	if dir := os.Getenv("TASKWONDO_CONFIG_DIR"); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".", ".config", "taskwondo")
	}
	return filepath.Join(home, ".config", "taskwondo")
}

func isWindows() bool { return runtime.GOOS == "windows" }

// credentialKind says where a stdio credential came from.
type credentialKind int

const (
	credentialEnvKey credentialKind = iota + 1
	credentialOAuth
	credentialLegacyKey
	credentialExchanged
)

// localState is everything the stdio server reads to decide how to sign a
// request, before precedence is applied.
type localState struct {
	configDir   string
	envURL      string
	envKey      string
	envNS       string
	creds       map[string]string // url, api_key, namespace from credentials.json
	credsExists bool
	tokens      *tokenFile
	store       *tokenStore
	// base is the canonical resolved URL ("" when none is configured).
	base string
}

// readLocalState reads the environment, credentials.json and the token file,
// and resolves the base URL: TASKWONDO_URL, else credentials.json's url, else
// the token file's (an older build's logout may have deleted credentials.json).
func readLocalState() (*localState, error) {
	st := &localState{
		configDir: ConfigDir(),
		envURL:    strings.TrimSpace(os.Getenv("TASKWONDO_URL")),
		envKey:    os.Getenv("TASKWONDO_API_KEY"),
		envNS:     os.Getenv("TASKWONDO_NAMESPACE"),
		creds:     map[string]string{},
	}
	st.store = newTokenStore(st.configDir)
	raw, err := loadCredentialsRaw(st.configDir)
	if err != nil {
		return nil, err
	}
	if raw != nil {
		st.credsExists = true
		for _, k := range []string{"url", "api_key", "namespace"} {
			st.creds[k] = rawString(raw, k)
		}
	}
	if st.tokens, err = st.store.load(); err != nil {
		return nil, err
	}

	resolved := st.envURL
	if resolved == "" {
		resolved = st.creds["url"]
	}
	if resolved == "" && st.tokens != nil {
		resolved = st.tokens.URL
	}
	if resolved != "" {
		if st.base, err = canonicalURL(resolved); err != nil {
			return nil, fmt.Errorf("invalid Taskwondo URL %q: %w", resolved, err)
		}
	}
	return st, nil
}

// tokenFileForBase is the token file when it belongs to the resolved URL; a
// file for another server is never used, so its tokens are never sent here.
func (st *localState) tokenFileForBase() *tokenFile {
	if st.tokens != nil && st.base != "" && sameURL(st.tokens.URL, st.base) {
		return st.tokens
	}
	return nil
}

// legacyKey is credentials.json's api_key when that file's own url is the
// resolved one: a key is never sent to another server.
func (st *localState) legacyKey() string {
	if st.creds["api_key"] == "" || st.base == "" || !sameURL(st.creds["url"], st.base) {
		return ""
	}
	return st.creds["api_key"]
}

func (st *localState) namespace() string {
	if st.envNS != "" {
		return st.envNS
	}
	return st.creds["namespace"]
}

// stdioCredentials applies the credential precedence of docs/specs/oauth.md:
//  1. TASKWONDO_API_KEY, non-empty; OAuth is not attempted.
//  2. The token file for the resolved URL, when it holds tokens.
//  3. The same file signed out: the legacy key is not used.
//  4. credentials.json's api_key, only without a token file for the URL and
//     when the file's own url is the resolved one.
//  5. Not signed in.
type stdioCredentials struct {
	httpc *http.Client
}

func newStdioCredentials() *stdioCredentials {
	return &stdioCredentials{httpc: &http.Client{Timeout: 30 * time.Second}}
}

func (c *stdioCredentials) resolve(_ context.Context) (*apiCredentials, error) {
	st, err := readLocalState()
	if err != nil {
		return nil, fmt.Errorf("authentication error: %w", err)
	}
	if st.base == "" {
		return nil, errors.New("TASKWONDO_URL not set. Set the environment variable or run the login tool first")
	}
	out := &apiCredentials{baseURL: st.base, defaultNamespace: st.namespace()}
	if st.envKey != "" {
		out.tokens, out.kind = staticToken{value: secret(st.envKey)}, credentialEnvKey
		return out, nil
	}
	if tf := st.tokenFileForBase(); tf != nil {
		if !tf.hasTokens() {
			return nil, errNotSignedIn
		}
		httpc := c.httpc
		if httpc == nil {
			httpc = &http.Client{Timeout: 30 * time.Second}
		}
		out.tokens, out.kind = newOAuthTokenSource(st.store, st.base, tf, httpc), credentialOAuth
		return out, nil
	}
	if key := st.legacyKey(); key != "" {
		out.tokens, out.kind = staticToken{value: secret(key)}, credentialLegacyKey
		return out, nil
	}
	return nil, errNotSignedIn
}

// --- browser ---

// browserOpener opens a URL in the user's browser.
type browserOpener func(string) error

func withBrowser(ctx context.Context, open browserOpener) context.Context {
	return context.WithValue(ctx, ctxKeyBrowser, open)
}

func browserFrom(ctx context.Context) browserOpener {
	if open, ok := ctx.Value(ctxKeyBrowser).(browserOpener); ok {
		return open
	}
	return openBrowser
}

// openBrowser opens an http(s) URL in the user's browser. The URL is always
// one argv element handed to a program that opens it, never a command line a
// shell parses: "cmd /c start" would read the & between query parameters as
// a command separator.
func openBrowser(target string) error {
	wsl := runtime.GOOS == "linux" && isWSL()
	name, args, err := browserCommand(runtime.GOOS, wsl, exec.LookPath, target)
	if err != nil {
		return err
	}
	return exec.Command(name, args...).Start()
}

// browserCommand builds the program and arguments that open target. It runs
// nothing, so a test can check the argv for any platform.
//
//   - Windows: rundll32 url.dll,FileProtocolHandler <url>, which hands the URL
//     to the default handler without a shell.
//   - WSL: wslview when installed, else the Windows rundll32.exe through
//     interop, the same way.
//   - Linux: xdg-open <url>. macOS: open <url>.
func browserCommand(goos string, wsl bool, lookPath func(string) (string, error), target string) (string, []string, error) {
	u, err := url.Parse(target)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", nil, errors.New("refusing to open a URL that is not http or https")
	}
	switch goos {
	case "windows":
		return "rundll32", []string{"url.dll,FileProtocolHandler", target}, nil
	case "darwin":
		return "open", []string{target}, nil
	case "linux":
		if !wsl {
			return "xdg-open", []string{target}, nil
		}
		if lookPath != nil {
			if p, err := lookPath("wslview"); err == nil {
				return p, []string{target}, nil
			}
		}
		return "rundll32.exe", []string{"url.dll,FileProtocolHandler", target}, nil
	default:
		return "", nil, fmt.Errorf("no way to open a browser on %s", goos)
	}
}

func isWSL() bool {
	data, err := os.ReadFile("/proc/version")
	if err != nil {
		return false
	}
	s := string(data)
	return strings.Contains(s, "microsoft") || strings.Contains(s, "WSL")
}

// --- legacy CLI consent flow ---

// legacyBrowserLogin is the flow for servers without OAuth: the CLI consent
// page mints a permanent API key and redirects it to the loopback listener.
// The listener's pages are static and reflect nothing from the request.
func legacyBrowserLogin(ctx context.Context, base string, open browserOpener) (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("listen: %w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port

	results := make(chan authorizationResult, 1)
	deliver := newOneShot(results)
	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		var res authorizationResult
		page := pageSignedIn
		switch {
		case q.Get("error") != "":
			res.err = errors.New("authorization denied")
			page = pageSignInFailed
		case q.Get("key") == "":
			res.err = errors.New("no API key received")
			page = pageSignInFailed
		default:
			res.code = q.Get("key")
		}
		deliver(w, res, page)
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer shutdownSoon(srv)

	authURL := fmt.Sprintf("%s/auth/cli/authorize?callback_port=%d&client_name=claude-code", base, port)
	if err := open(authURL); err != nil {
		return "", fmt.Errorf("open browser: %w (please visit manually: %s)", err, authURL)
	}

	waitCtx, cancel := context.WithTimeout(ctx, loginTimeout)
	defer cancel()
	select {
	case res := <-results:
		return res.code, res.err
	case <-waitCtx.Done():
		return "", errors.New("login timed out after 5 minutes")
	}
}

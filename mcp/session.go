package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// toolMode says which transport a tool is registered for. The two modes share
// every handler; they differ only in the tools listed under "Tool surface in
// remote mode" in docs/specs/remote_mcp.md.
type toolMode int

const (
	modeStdio toolMode = iota
	modeServe
)

// tokenSource hands out the bearer the API client sends. It is asked on every
// API request, so a long-running call picks up a fresh token after an expiry.
type tokenSource interface {
	// Token returns the bearer to send now.
	Token(ctx context.Context) (string, error)
	// Unauthorized is called when the API answered 401 to token. A nil error
	// means a fresh Token is worth one retry; a non-nil error is returned to
	// the caller as the failure of the request.
	Unauthorized(ctx context.Context, token string) error
}

// retryRefusalObserver is told when the API also refused the renewed token.
type retryRefusalObserver interface {
	RetryRefused(ctx context.Context)
}

// staticToken is a fixed credential, such as a twk_ API key. It cannot be
// renewed, so a 401 is final.
type staticToken struct{ value secret }

func (s staticToken) Token(context.Context) (string, error) { return string(s.value), nil }

func (s staticToken) Unauthorized(context.Context, string) error { return errNoRetry }

func (s staticToken) Format(f fmt.State, _ rune) { fmt.Fprintf(f, "staticToken{%s}", s.value) }

// errNoRetry tells the API client to report the original 401.
var errNoRetry = errors.New("credential cannot be renewed")

// apiCredentials is what a tool needs to reach the API: where, with what, and
// the namespace to use when nothing else picks one.
type apiCredentials struct {
	baseURL          string
	tokens           tokenSource
	defaultNamespace string
	kind             credentialKind
}

// credentialResolver produces the credentials for one tool call. In stdio mode
// it reads the environment and the user's config directory; in serve mode it
// wraps the token exchanged for the request's bearer.
type credentialResolver interface {
	resolve(ctx context.Context) (*apiCredentials, error)
}

// toolSession is the per-session state a tool may change. In stdio mode there
// is one for the process, set by set_namespace; in serve mode there is none,
// because a stateless server has nowhere to keep it.
type toolSession struct {
	mu        sync.Mutex
	namespace string
}

func (s *toolSession) Namespace() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.namespace
}

func (s *toolSession) SetNamespace(ns string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.namespace = ns
}

type ctxKey int

const (
	ctxKeyMode ctxKey = iota
	ctxKeyCredentials
	ctxKeySession
	ctxKeyNamespaceArg
	ctxKeyServeInfo
	ctxKeyBrowser
	ctxKeyLargeSlot
)

func withMode(ctx context.Context, m toolMode) context.Context {
	return context.WithValue(ctx, ctxKeyMode, m)
}

func modeFrom(ctx context.Context) toolMode {
	m, _ := ctx.Value(ctxKeyMode).(toolMode)
	return m
}

func withCredentials(ctx context.Context, r credentialResolver) context.Context {
	return context.WithValue(ctx, ctxKeyCredentials, r)
}

func credentialsFrom(ctx context.Context) credentialResolver {
	r, _ := ctx.Value(ctxKeyCredentials).(credentialResolver)
	return r
}

func withSession(ctx context.Context, s *toolSession) context.Context {
	return context.WithValue(ctx, ctxKeySession, s)
}

func sessionFrom(ctx context.Context) *toolSession {
	s, _ := ctx.Value(ctxKeySession).(*toolSession)
	return s
}

func withNamespaceArg(ctx context.Context, ns string) context.Context {
	return context.WithValue(ctx, ctxKeyNamespaceArg, ns)
}

func namespaceArgFrom(ctx context.Context) string {
	ns, _ := ctx.Value(ctxKeyNamespaceArg).(string)
	return ns
}

// namespaceSlugPattern mirrors the API's slug rule; "default" also matches.
var namespaceSlugPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,29}$`)

// validNamespaceArg reports whether ns is safe to place in an API path.
func validNamespaceArg(ns string) bool {
	return namespaceSlugPattern.MatchString(ns)
}

// explicitNamespace is the namespace chosen for this call, if any: the tool's
// namespace argument first, then the session's active namespace.
func explicitNamespace(ctx context.Context) string {
	if ns := namespaceArgFrom(ctx); ns != "" {
		return ns
	}
	return sessionFrom(ctx).Namespace()
}

// getClient returns an API client for this call, or an error when the caller
// is not signed in. It never reads a global: the credential and namespace come
// from the context.
func getClient(ctx context.Context) (*Client, error) {
	resolver := credentialsFrom(ctx)
	if resolver == nil {
		return nil, errors.New("not authenticated")
	}
	creds, err := resolver.resolve(ctx)
	if err != nil {
		return nil, err
	}
	ns := creds.defaultNamespace
	if explicit := explicitNamespace(ctx); explicit != "" {
		ns = explicit
	}
	return newClientWithSource(ctx, creds.baseURL, creds.tokens, ns), nil
}

// getClientForDisplayID returns a client with the namespace resolved from the display ID.
// It uses the search endpoint to find which namespace the work item belongs to,
// then sets the client's namespace accordingly.
//
// When the same display ID exists in multiple namespaces, the function returns a
// non-empty prompt string asking the caller to pick one. Callers should check the
// prompt first and return it as a tool result text if set.
func getClientForDisplayID(ctx context.Context, displayID string) (client *Client, projectKey string, itemNumber int, prompt string, err error) {
	client, err = getClient(ctx)
	if err != nil {
		return nil, "", 0, "", err
	}
	projectKey, itemNumber, err = parseDisplayID(displayID)
	if err != nil {
		return nil, "", 0, "", err
	}
	// A namespace chosen for this call (argument or set_namespace) wins without a search.
	if explicitNamespace(ctx) != "" {
		return client, projectKey, itemNumber, "", nil
	}
	results, err := client.Search(displayID, "work_item", 5)
	if err == nil {
		var namespaces []string
		for _, r := range results {
			if r.ProjectKey == projectKey && r.ItemNumber != nil && *r.ItemNumber == itemNumber {
				namespaces = append(namespaces, r.NamespaceSlug)
			}
		}
		if len(namespaces) == 1 {
			client.namespace = namespaces[0]
		} else if len(namespaces) > 1 {
			return nil, "", 0, ambiguousNamespacePrompt(ctx, displayID, namespaces), nil
		}
	}
	return client, projectKey, itemNumber, "", nil
}

func ambiguousNamespacePrompt(ctx context.Context, displayID string, namespaces []string) string {
	if modeFrom(ctx) == modeServe {
		quoted := make([]string, len(namespaces))
		for i, ns := range namespaces {
			quoted[i] = "`" + ns + "`"
		}
		return fmt.Sprintf("%s exists in namespaces %s; call the tool again with `namespace` set to one of them.",
			displayID, joinWithAnd(quoted))
	}
	return fmt.Sprintf(
		"Found %s in multiple namespaces: %s. "+
			"Please use the set_namespace tool to select which namespace you want to work with, "+
			"or pass the namespace argument, then retry your request.",
		displayID, strings.Join(namespaces, ", "),
	)
}

func joinWithAnd(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	case 2:
		return items[0] + " and " + items[1]
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}

// toolContextMiddleware puts the mode, the session and the call's namespace
// argument on the context of every tool call. In serve mode it also refuses a
// call whose context carries no credential, so a request that somehow bypassed
// the bearer check is never served with some other credential.
//
// local is the credential resolver for stdio mode; it must be nil in serve
// mode, where the only credential is the one the HTTP layer put on the context.
func toolContextMiddleware(mode toolMode, session *toolSession, local credentialResolver, namespaced map[string]bool) server.ToolHandlerMiddleware {
	return func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
		return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			ctx = withMode(ctx, mode)
			if session != nil {
				ctx = withSession(ctx, session)
			}
			if mode == modeServe {
				if credentialsFrom(ctx) == nil {
					return mcp.NewToolResultError("Not authenticated."), nil
				}
				// A tool that holds a file in memory waits for a large slot.
				if slot := largeSlotFrom(ctx); slot != nil && largeTools[request.Params.Name] {
					if err := slot.acquire(ctx); err != nil {
						return mcp.NewToolResultError(serverBusyMessage), nil
					}
				}
			} else if local != nil {
				ctx = withCredentials(ctx, local)
			}
			if namespaced[request.Params.Name] {
				if ns := request.GetString("namespace", ""); ns != "" {
					if !validNamespaceArg(ns) {
						return mcp.NewToolResultError(fmt.Sprintf("Invalid namespace %q. Use list_namespaces to see available namespaces.", ns)), nil
					}
					ctx = withNamespaceArg(ctx, ns)
				}
			}
			return next(ctx, request)
		}
	}
}

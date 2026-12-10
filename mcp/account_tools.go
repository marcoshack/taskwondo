package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

// --- Account tools: whoami, login, logout ---

const (
	legacyKeyWhoamiNote = "Signed in with a permanent API key. Run the login tool to switch to browser sign-in; " +
		"you can then delete the old key under Preferences > Authentication > API Keys."
	legacyKeyLeftNote = "An older permanent API key is still stored for this server; delete it under " +
		"Preferences > Authentication > API Keys if you no longer need it."
	envKeyNote = "TASKWONDO_API_KEY is set in the environment, so tools keep using that key."
)

func whoamiTool() mcp.Tool {
	return mcp.NewTool("whoami",
		mcp.WithDescription("Show the currently authenticated Taskwondo user and instance URL"),
	)
}

func loginTool() mcp.Tool {
	return mcp.NewTool("login",
		mcp.WithDescription("Log in to Taskwondo via browser-based authorization flow. Opens a browser window for the user to authorize access."),
	)
}

func logoutTool() mcp.Tool {
	return mcp.NewTool("logout",
		mcp.WithDescription("Sign this device out of Taskwondo"),
	)
}

func handleWhoami(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	resolver := credentialsFrom(ctx)
	if resolver == nil {
		return mcp.NewToolResultError("not authenticated"), nil
	}
	creds, err := resolver.resolve(ctx)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	client := newClientWithSource(ctx, creds.baseURL, creds.tokens, "")
	user, err := client.GetMe()
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Failed to get user info: %v", err)), nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Logged in as: %s (%s)\nRole: %s\nInstance: %s",
		user.DisplayName, user.Email, user.GlobalRole, creds.baseURL)
	if ns := sessionFrom(ctx).Namespace(); ns != "" && ns != "default" {
		fmt.Fprintf(&sb, "\nActive namespace: %s", ns)
	}
	switch creds.kind {
	case credentialOAuth:
		sb.WriteString("\nCredential: browser sign-in")
	case credentialEnvKey:
		sb.WriteString("\nCredential: API key from TASKWONDO_API_KEY")
	case credentialLegacyKey:
		sb.WriteString("\n" + legacyKeyWhoamiNote)
	}
	return mcp.NewToolResultText(sb.String()), nil
}

// handleWhoamiRemote is serve mode's whoami: the account, and the connector
// the user consented to as the credential source.
func handleWhoamiRemote(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	client, err := getClient(ctx)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	user, err := client.GetMe()
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Failed to get user info: %v", err)), nil
	}
	connection := "OAuth connection"
	if user.OAuthClient != nil && user.OAuthClient.ClientName != "" {
		connection = fmt.Sprintf("OAuth connection (%s)", user.OAuthClient.ClientName)
	}
	return mcp.NewToolResultText(fmt.Sprintf("Logged in as: %s (%s)\nRole: %s\nInstance: %s\nCredential: %s",
		user.DisplayName, user.Email, user.GlobalRole, serveInfoFrom(ctx).webBaseURL, connection)), nil
}

func handleLogin(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	st, err := readLocalState()
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Login failed: %v", err)), nil
	}
	if st.base == "" {
		return mcp.NewToolResultError("TASKWONDO_URL environment variable is required for login"), nil
	}
	httpc := &http.Client{Timeout: 30 * time.Second}

	srv, notice, err := discoverOAuth(ctx, httpc, st.base)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Login failed: %v", err)), nil
	}
	var text string
	if srv == nil {
		text, err = loginLegacy(ctx, st)
	} else {
		text, err = loginOAuth(ctx, httpc, st, srv)
	}
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Login failed: %v", err)), nil
	}
	if notice != "" {
		text = notice + "\n" + text
	}
	if st.envKey != "" {
		text += "\n" + envKeyNote
	}
	return mcp.NewToolResultText(text), nil
}

// loginOAuth signs in with the authorization code flow and stores the tokens.
//
// Signing in again ends the previous session on this server instead of
// leaving it dangling, but only once the new pair is stored: a denied,
// abandoned or timed-out sign-in leaves the existing session as it was.
func loginOAuth(ctx context.Context, httpc *http.Client, st *localState, srv *oauthServer) (string, error) {
	tf, err := oauthLogin(ctx, httpc, st.base, srv, browserFrom(ctx))
	if err != nil {
		return "", err
	}
	user, err := newClientWithSource(ctx, st.base, staticToken{value: tf.AccessToken}, "").GetMe()
	if err != nil {
		return "", fmt.Errorf("signed in but verification failed: %w", err)
	}

	unlock, err := st.store.lock(ctx)
	if err != nil {
		return "", err
	}
	defer unlock()
	// Read under the lock: another process may have rotated the pair since.
	prev, _ := st.store.load()
	if prev != nil && prev.extra != nil {
		tf.extra = prev.extra
	}
	if err := st.store.save(tf); err != nil {
		return "", fmt.Errorf("store sign-in: %w", err)
	}
	if err := updateCredentials(st.configDir, func(raw map[string]json.RawMessage) {
		setRawString(raw, "url", st.base)
	}); err != nil {
		return "", fmt.Errorf("update credentials: %w", err)
	}
	// Only a session for this same server is ended; another server's token
	// is never sent anywhere.
	if prev.hasTokens() && sameURL(prev.URL, st.base) && prev.RefreshToken != tf.RefreshToken {
		revokeRefreshToken(ctx, httpc, prev)
	}

	text := fmt.Sprintf("Successfully logged in as %s (%s) with your browser.\n"+
		"This device is listed under Preferences > Authentication > Connected apps.", user.DisplayName, user.Email)
	if st.legacyKey() != "" {
		text += "\n" + legacyKeyLeftNote
	}
	return text, nil
}

// loginLegacy is the CLI consent flow for servers without OAuth sign-in.
func loginLegacy(ctx context.Context, st *localState) (string, error) {
	key, err := legacyBrowserLogin(ctx, st.base, browserFrom(ctx))
	if err != nil {
		return "", err
	}
	user, err := newClientWithSource(ctx, st.base, staticToken{value: secret(key)}, "").GetMe()
	if err != nil {
		return "", fmt.Errorf("login succeeded but verification failed: %w", err)
	}
	if err := updateCredentials(st.configDir, func(raw map[string]json.RawMessage) {
		setRawString(raw, "url", st.base)
		setRawString(raw, "api_key", key)
	}); err != nil {
		return "", fmt.Errorf("save credentials: %w", err)
	}
	// A signed-out token file for this server would hide the new key.
	if tf := st.tokenFileForBase(); tf != nil {
		if err := os.Remove(st.store.path()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("clear the old sign-in: %w", err)
		}
	}
	return fmt.Sprintf("Successfully logged in as %s (%s)\nCredentials saved to %s",
		user.DisplayName, user.Email, st.configDir), nil
}

func handleLogout(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	st, err := readLocalState()
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Failed to sign out: %v", err)), nil
	}

	var text string
	switch tf := st.tokenFileForBase(); {
	case tf.hasTokens():
		unlock, err := st.store.lock(ctx)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to sign out: %v", err)), nil
		}
		disk, err := st.store.load()
		if err == nil && disk != nil && sameURL(disk.URL, st.base) {
			tf = disk
		}
		revokeRefreshToken(ctx, &http.Client{Timeout: revokeTimeout}, tf)
		err = st.store.save(tf.tombstone())
		unlock()
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to sign out: %v", err)), nil
		}
		text = "Signed out on this device."
		if st.legacyKey() != "" {
			text += "\n" + legacyKeyLeftNote
		}
	case tf != nil:
		text = "Already signed out on this device."
		if st.legacyKey() != "" {
			text += "\n" + legacyKeyLeftNote
		}
	case st.legacyKey() != "":
		if err := updateCredentials(st.configDir, func(raw map[string]json.RawMessage) {
			delete(raw, "api_key")
		}); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to clear credentials: %v", err)), nil
		}
		text = "Logged out. The API key was removed from this device; it stays valid on the server until you " +
			"delete it under Preferences > Authentication > API Keys."
	default:
		text = "Not signed in."
	}
	if st.envKey != "" {
		text += "\n" + envKeyNote
	}
	return mcp.NewToolResultText(text), nil
}

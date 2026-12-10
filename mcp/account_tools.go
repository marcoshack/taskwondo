package main

import (
	"context"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"
)

// --- Account tools: whoami, login, logout ---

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
		mcp.WithDescription("Log out from Taskwondo by clearing stored credentials"),
	)
}

func handleWhoami(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	client, err := getClient(ctx)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	user, err := client.GetMe()
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Failed to get user info: %v", err)), nil
	}

	nsInfo := ""
	if ns := sessionFrom(ctx).Namespace(); ns != "" && ns != "default" {
		nsInfo = fmt.Sprintf("\nActive namespace: %s", ns)
	}
	result := fmt.Sprintf("Logged in as: %s (%s)\nRole: %s\nInstance: %s%s",
		user.DisplayName, user.Email, user.GlobalRole, client.baseURL, nsInfo)
	return mcp.NewToolResultText(result), nil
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

func handleLogin(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	baseURL, _, _, _ := ResolveAuth()
	if baseURL == "" {
		return mcp.NewToolResultError("TASKWONDO_URL environment variable is required for login"), nil
	}

	creds, err := BrowserLogin(baseURL)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Login failed: %v", err)), nil
	}

	// Verify the key works
	client := NewClient(creds.URL, creds.APIKey, "")
	user, err := client.GetMe()
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Login succeeded but verification failed: %v", err)), nil
	}

	return mcp.NewToolResultText(fmt.Sprintf("Successfully logged in as %s (%s)\nCredentials saved to %s",
		user.DisplayName, user.Email, ConfigDir())), nil
}

func handleLogout(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if err := DeleteCredentials(); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Failed to clear credentials: %v", err)), nil
	}
	return mcp.NewToolResultText("Logged out. Credentials removed."), nil
}

package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
)

// --- Namespace tools ---

// setNamespaceTool exists in stdio mode only: a stateless server has nowhere to
// keep an active namespace, so remote callers pass the namespace argument.
func setNamespaceTool() mcp.Tool {
	return mcp.NewTool("set_namespace",
		mcp.WithDescription("Set the active namespace for subsequent API calls. Use 'default' to switch back to the default namespace. All project and work item operations will be scoped to the active namespace."),
		mcp.WithString("namespace", mcp.Required(), mcp.Description("Namespace slug, e.g. 'myteam' or 'default'")),
	)
}

func listNamespacesTool() mcp.Tool {
	return mcp.NewTool("list_namespaces",
		mcp.WithDescription("List all namespaces the current user belongs to. Shows namespace slug, display name, and whether it's the default namespace."),
	)
}

func handleSetNamespace(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	namespace, err := request.RequireString("namespace")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	session := sessionFrom(ctx)
	if session == nil {
		return mcp.NewToolResultError("This server keeps no active namespace; pass the namespace argument to each tool instead."), nil
	}

	if namespace != "default" {
		client, err := getClient(ctx)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		namespaces, listErr := client.ListNamespaces()
		if listErr != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to list namespaces: %v", listErr)), nil
		}
		found := false
		for _, ns := range namespaces {
			if ns.Slug == namespace {
				found = true
				break
			}
		}
		if !found {
			return mcp.NewToolResultError(fmt.Sprintf("Namespace %q not found. Use list_namespaces to see available namespaces.", namespace)), nil
		}
	}

	session.SetNamespace(namespace)

	if namespace == "default" {
		return mcp.NewToolResultText("Switched to default namespace."), nil
	}
	return mcp.NewToolResultText(fmt.Sprintf("Active namespace set to: %s", namespace)), nil
}

func handleListNamespaces(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	client, err := getClient(ctx)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	namespaces, err := client.ListNamespaces()
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Failed to list namespaces: %v", err)), nil
	}

	if len(namespaces) == 0 {
		return mcp.NewToolResultText("No namespaces found."), nil
	}

	var sb strings.Builder
	currentNs := ""
	if modeFrom(ctx) == modeServe {
		sb.WriteString("# Namespaces\n\nPass a slug as the `namespace` argument of a tool to work in that namespace.\n\n")
	} else {
		currentNs = sessionFrom(ctx).Namespace()
		if currentNs == "" {
			currentNs = "default"
		}
		fmt.Fprintf(&sb, "# Namespaces (active: %s)\n\n", currentNs)
	}
	for _, ns := range namespaces {
		defaultFlag := ""
		if ns.IsDefault {
			defaultFlag = " (default)"
		}
		activeFlag := ""
		if currentNs != "" && (ns.Slug == currentNs || (currentNs == "default" && ns.IsDefault)) {
			activeFlag = " *active*"
		}
		fmt.Fprintf(&sb, "- **%s** — %s%s%s\n", ns.Slug, ns.DisplayName, defaultFlag, activeFlag)
	}
	return mcp.NewToolResultText(sb.String()), nil
}

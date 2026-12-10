package main

import (
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// toolDef is one tool as each mode sees it. Every difference between the stdio
// and the serve-mode tool surface lives in this table and in the mode-aware
// definition functions it calls.
type toolDef struct {
	// tool returns the tool's definition for a mode.
	tool func(toolMode) mcp.Tool
	// stdio and serve are the handlers per mode; nil means not registered.
	stdio server.ToolHandlerFunc
	serve server.ToolHandlerFunc
	// namespaced tools work in a namespace and take the optional namespace argument.
	namespaced bool
}

// same adapts a definition that does not depend on the mode.
func same(def func() mcp.Tool) func(toolMode) mcp.Tool {
	return func(toolMode) mcp.Tool { return def() }
}

// both registers one handler in both modes.
func both(name func() mcp.Tool, h server.ToolHandlerFunc, namespaced bool) toolDef {
	return toolDef{tool: same(name), stdio: h, serve: h, namespaced: namespaced}
}

func toolDefs() []toolDef {
	return []toolDef{
		// Account tools. login and logout manage local credential files, which a
		// remote server has none of: the connector's OAuth flow is its sign-in.
		{tool: same(whoamiTool), stdio: handleWhoami, serve: handleWhoamiRemote},
		{tool: same(loginTool), stdio: handleLogin},
		{tool: same(logoutTool), stdio: handleLogout},

		// Work item tools
		both(getWorkItemTool, handleGetWorkItem, true),
		both(listWorkItemsTool, handleListWorkItems, true),
		both(createWorkItemTool, handleCreateWorkItem, true),
		both(updateWorkItemTool, handleUpdateWorkItem, true),

		// Comment tools
		both(addCommentTool, handleAddComment, true),
		both(listCommentsTool, handleListComments, true),

		// Activity / relation tools
		both(listEventsTool, handleListEvents, true),
		both(createRelationTool, handleCreateRelation, true),
		both(listRelationsTool, handleListRelations, true),

		// Attachment tools. Serve mode moves file content inline and never
		// touches a local path.
		both(listAttachmentsTool, handleListAttachments, true),
		{tool: uploadAttachmentTool, stdio: handleUploadAttachmentFile, serve: handleUploadAttachmentInline, namespaced: true},
		{tool: downloadAttachmentTool, stdio: handleDownloadAttachmentFile, serve: handleDownloadAttachmentInline, namespaced: true},

		// Project tools
		both(listProjectsTool, handleListProjects, true),
		both(getProjectTool, handleGetProject, true),

		// Time tracking tools
		both(logTimeTool, handleLogTime, true),
		both(listTimeEntriesTool, handleListTimeEntries, true),
		both(updateTimeEntryTool, handleUpdateTimeEntry, true),
		both(deleteTimeEntryTool, handleDeleteTimeEntry, true),

		// Workflow tools
		both(listStatusesTool, handleListStatuses, true),

		// Extended work item tools
		both(deleteWorkItemTool, handleDeleteWorkItem, true),
		both(updateCommentTool, handleUpdateComment, true),
		both(deleteCommentTool, handleDeleteComment, true),
		both(deleteRelationTool, handleDeleteRelation, true),
		both(deleteAttachmentTool, handleDeleteAttachment, true),

		// Project management tools
		both(createProjectTool, handleCreateProject, true),
		both(updateProjectTool, handleUpdateProject, true),
		both(deleteProjectTool, handleDeleteProject, true),
		both(listMembersTool, handleListMembers, true),
		both(addMemberTool, handleAddMember, true),
		both(updateMemberRoleTool, handleUpdateMemberRole, true),
		both(removeMemberTool, handleRemoveMember, true),

		// User tools
		both(searchUsersTool, handleSearchUsers, false),

		// Milestone tools
		both(listMilestonesTool, handleListMilestones, true),
		both(createMilestoneTool, handleCreateMilestone, true),
		both(getMilestoneTool, handleGetMilestone, true),
		both(updateMilestoneTool, handleUpdateMilestone, true),
		both(deleteMilestoneTool, handleDeleteMilestone, true),

		// Queue tools
		both(listQueuesTool, handleListQueues, true),
		both(createQueueTool, handleCreateQueue, true),
		both(getQueueTool, handleGetQueue, true),
		both(updateQueueTool, handleUpdateQueue, true),
		both(deleteQueueTool, handleDeleteQueue, true),

		// Namespace tools. A stateless server has nowhere to keep an active
		// namespace, so set_namespace is stdio only.
		{tool: same(setNamespaceTool), stdio: handleSetNamespace},
		both(listNamespacesTool, handleListNamespaces, false),

		// Inbox tools
		both(listInboxTool, handleListInbox, false),
		both(addToInboxTool, handleAddToInbox, true),
		both(removeFromInboxTool, handleRemoveFromInbox, false),
		both(reorderInboxTool, handleReorderInbox, false),
		both(inboxCountTool, handleInboxCount, false),
		both(clearCompletedInboxTool, handleClearCompletedInbox, false),
	}
}

// namespaceArgOption adds the optional namespace argument to a tool.
var namespaceArgOption = mcp.WithString("namespace",
	mcp.Description("Optional namespace slug (from list_namespaces) to work in for this call. Without it, display IDs are looked up across your namespaces and other tools use the default namespace."))

// serverTools returns the tools registered in a mode, and the names of the
// namespaced ones.
func serverTools(m toolMode) ([]server.ServerTool, map[string]bool) {
	var out []server.ServerTool
	namespaced := map[string]bool{}
	for _, d := range toolDefs() {
		h := d.stdio
		if m == modeServe {
			h = d.serve
		}
		if h == nil {
			continue
		}
		t := d.tool(m)
		if d.namespaced {
			namespaceArgOption(&t)
			namespaced[t.Name] = true
		}
		out = append(out, server.ServerTool{Tool: t, Handler: h})
	}
	return out, namespaced
}

// newMCPServer builds the MCP server for a mode. In stdio mode session is the
// process-wide session and local resolves the user's credentials; in serve mode
// both are nil.
func newMCPServer(m toolMode, session *toolSession, local credentialResolver) *server.MCPServer {
	tools, namespaced := serverTools(m)
	s := server.NewMCPServer(
		"taskwondo",
		version,
		server.WithToolCapabilities(false),
		server.WithToolHandlerMiddleware(toolContextMiddleware(m, session, local, namespaced)),
		server.WithRecovery(),
	)
	s.AddTools(tools...)
	return s
}

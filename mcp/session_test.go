package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// fakeAPI stands in for the Taskwondo API. It records every request and
// answers from handlers registered per "METHOD /path".
type fakeAPI struct {
	*httptest.Server
	mu       sync.Mutex
	requests []recordedRequest
	routes   map[string]http.HandlerFunc
}

type recordedRequest struct {
	Method string
	Path   string
	Auth   string
	UA     string
}

func newFakeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := &fakeAPI{routes: map[string]http.HandlerFunc{}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, recordedRequest{Method: r.Method, Path: r.URL.Path, Auth: r.Header.Get("Authorization"), UA: r.Header.Get("User-Agent")})
		h, ok := f.routes[r.Method+" "+r.URL.Path]
		if !ok {
			h, ok = f.routes[r.URL.Path]
		}
		f.mu.Unlock()
		if !ok {
			http.Error(w, `{"error":{"code":"NOT_FOUND","message":"not found"}}`, http.StatusNotFound)
			return
		}
		h(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeAPI) handle(pattern string, h http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routes[pattern] = h
}

func (f *fakeAPI) seen() []recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedRequest(nil), f.requests...)
}

func (f *fakeAPI) paths() []string {
	var out []string
	for _, r := range f.seen() {
		out = append(out, r.Method+" "+r.Path)
	}
	return out
}

// dataHandler answers {"data": payload}.
func dataHandler(t *testing.T, payload any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { writeData(t, w, payload) }
}

// callTool sends a tools/call through the MCP server, middleware included.
func callTool(t *testing.T, s *server.MCPServer, ctx context.Context, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	msg, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp := s.HandleMessage(ctx, msg)
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("decode response %s: %v", raw, err)
	}
	if envelope.Error != nil {
		t.Fatalf("tools/call %s: JSON-RPC error %s", name, envelope.Error.Message)
	}
	result, err := mcp.ParseCallToolResult(&envelope.Result)
	if err != nil {
		t.Fatalf("parse result %s: %v", envelope.Result, err)
	}
	return result
}

func allText(result *mcp.CallToolResult) string {
	var sb strings.Builder
	for _, c := range result.Content {
		if text, ok := c.(mcp.TextContent); ok {
			sb.WriteString(text.Text)
		}
	}
	return sb.String()
}

func stdioServerFor(t *testing.T, api *fakeAPI, session *toolSession) *server.MCPServer {
	t.Helper()
	t.Setenv("TASKWONDO_URL", api.URL)
	t.Setenv("TASKWONDO_API_KEY", "twk_test")
	t.Setenv("TASKWONDO_NAMESPACE", "")
	t.Setenv("TASKWONDO_CONFIG_DIR", t.TempDir())
	return newMCPServer(modeStdio, session, newStdioCredentials())
}

func TestNamespaceArgumentOverridesActiveNamespace(t *testing.T) {
	api := newFakeAPI(t)
	api.handle("/api/v1/acme/projects", dataHandler(t, []Project{}))
	api.handle("/api/v1/beta/projects", dataHandler(t, []Project{}))
	s := stdioServerFor(t, api, &toolSession{namespace: "acme"})

	callTool(t, s, context.Background(), "list_projects", nil)
	callTool(t, s, context.Background(), "list_projects", map[string]any{"namespace": "beta"})

	got := api.paths()
	want := []string{"GET /api/v1/acme/projects", "GET /api/v1/beta/projects"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("paths = %v, want %v", got, want)
	}
}

func TestNamespaceArgumentSkipsDisplayIDSearch(t *testing.T) {
	api := newFakeAPI(t)
	api.handle("/api/v1/beta/projects/TF/items/7/comments", dataHandler(t, []Comment{}))
	s := stdioServerFor(t, api, &toolSession{})

	result := callTool(t, s, context.Background(), "list_comments", map[string]any{"display_id": "TF-7", "namespace": "beta"})
	if result.IsError {
		t.Fatalf("unexpected error: %s", allText(result))
	}
	for _, p := range api.paths() {
		if strings.Contains(p, "/search") {
			t.Fatalf("searched although a namespace was given: %v", api.paths())
		}
	}
}

func TestNamespaceArgumentRejectsPathCharacters(t *testing.T) {
	api := newFakeAPI(t)
	s := stdioServerFor(t, api, &toolSession{})

	for _, ns := range []string{"../admin", "a/b", "UPPER", "x", "acme%2f"} {
		result := callTool(t, s, context.Background(), "list_projects", map[string]any{"namespace": ns})
		if !result.IsError {
			t.Errorf("namespace %q accepted", ns)
		}
	}
	if len(api.seen()) != 0 {
		t.Fatalf("API called with an invalid namespace: %v", api.paths())
	}
}

func TestSetNamespaceIsPerProcessSession(t *testing.T) {
	api := newFakeAPI(t)
	api.handle("/api/v1/namespaces", dataHandler(t, []Namespace{{Slug: "acme"}}))
	api.handle("/api/v1/acme/projects", dataHandler(t, []Project{}))
	session := &toolSession{}
	s := stdioServerFor(t, api, session)

	result := callTool(t, s, context.Background(), "set_namespace", map[string]any{"namespace": "acme"})
	if result.IsError {
		t.Fatalf("set_namespace: %s", allText(result))
	}
	if session.Namespace() != "acme" {
		t.Fatalf("session namespace = %q", session.Namespace())
	}
	callTool(t, s, context.Background(), "list_projects", nil)
	if p := api.paths(); p[len(p)-1] != "GET /api/v1/acme/projects" {
		t.Fatalf("paths = %v", p)
	}
}

func TestAmbiguousDisplayIDPrompts(t *testing.T) {
	two := 141
	results := []SearchResult{
		{ProjectKey: "TF", ItemNumber: &two, NamespaceSlug: "acme"},
		{ProjectKey: "TF", ItemNumber: &two, NamespaceSlug: "personal"},
	}
	api := newFakeAPI(t)
	api.handle("/api/v1/search", dataHandler(t, map[string]any{"fts": map[string]any{"results": results}}))
	s := stdioServerFor(t, api, &toolSession{})

	text := allText(callTool(t, s, context.Background(), "get_work_item", map[string]any{"display_id": "TF-141"}))
	if !strings.Contains(text, "set_namespace") || !strings.Contains(text, "acme, personal") {
		t.Fatalf("stdio prompt = %q", text)
	}

	ctx := withMode(context.Background(), modeServe)
	got := ambiguousNamespacePrompt(ctx, "TF-141", []string{"acme", "personal"})
	want := "TF-141 exists in namespaces `acme` and `personal`; call the tool again with `namespace` set to one of them."
	if got != want {
		t.Fatalf("serve prompt = %q, want %q", got, want)
	}
}

func TestStdioToolSurface(t *testing.T) {
	tools, namespaced := serverTools(modeStdio)
	byName := map[string]mcp.Tool{}
	for _, st := range tools {
		byName[st.Tool.Name] = st.Tool
	}
	for _, name := range []string{"login", "logout", "set_namespace", "whoami"} {
		if _, ok := byName[name]; !ok {
			t.Errorf("stdio lacks %s", name)
		}
	}
	if _, ok := byName["upload_attachment"].InputSchema.Properties["file_path"]; !ok {
		t.Error("stdio upload_attachment lost file_path")
	}
	for name := range namespaced {
		if _, ok := byName[name].InputSchema.Properties["namespace"]; !ok {
			t.Errorf("%s lacks the namespace argument", name)
		}
	}
	for _, name := range []string{"get_work_item", "list_projects", "create_work_item", "add_to_inbox"} {
		if !namespaced[name] {
			t.Errorf("%s should take the namespace argument", name)
		}
	}
	if namespaced["set_namespace"] || namespaced["list_namespaces"] {
		t.Error("namespace tools must not take the override argument")
	}
}

func TestJoinWithAnd(t *testing.T) {
	cases := map[string][]string{"": nil, "a": {"a"}, "a and b": {"a", "b"}, "a, b and c": {"a", "b", "c"}}
	for want, in := range cases {
		if got := joinWithAnd(in); got != want {
			t.Errorf("joinWithAnd(%v) = %q, want %q", in, got, want)
		}
	}
}

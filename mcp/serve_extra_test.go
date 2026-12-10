package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func TestExchangeCachesAreBounded(t *testing.T) {
	e := newTokenExchanger("http://api.invalid", testClientSecret, zerolog.Nop())
	now := time.Unix(1_800_000_000, 0)
	e.mu.Lock()
	for i := 0; i < exchangeCacheMax+10; i++ {
		key := hashSubject(fmt.Sprint(i))
		e.storeLocked(key, cachedExchange{token: "t", usableUntil: now.Add(time.Duration(i+1) * time.Second)}, now)
		e.refuseLocked(key, now.Add(time.Duration(i+1)*time.Second), now)
	}
	if len(e.cache) != exchangeCacheMax || len(e.refused) != exchangeCacheMax {
		t.Fatalf("cache %d refused %d, want %d each", len(e.cache), len(e.refused), exchangeCacheMax)
	}
	// The entries closest to expiry went first.
	if _, ok := e.cache[hashSubject("0")]; ok {
		t.Fatal("soonest-expiring entry kept")
	}
	if _, ok := e.cache[hashSubject(fmt.Sprint(exchangeCacheMax + 9))]; !ok {
		t.Fatal("newest entry evicted")
	}
	// Expired entries are evicted before live ones.
	later := now.Add(time.Duration(exchangeCacheMax+20) * time.Second)
	e.storeLocked(hashSubject("fresh"), cachedExchange{token: "t", usableUntil: later.Add(time.Hour)}, later)
	e.refuseLocked(hashSubject("fresh"), later.Add(time.Hour), later)
	if len(e.cache) != 1 || len(e.refused) != 1 {
		t.Fatalf("expired entries kept: cache %d refused %d", len(e.cache), len(e.refused))
	}
	e.mu.Unlock()
}

func TestRunServeRefusesBadConfig(t *testing.T) {
	t.Setenv("TASKWONDO_API_URL", "")
	t.Setenv("TASKWONDO_MCP_RESOURCE_URL", "/mcp")
	t.Setenv("TASKWONDO_MCP_CLIENT_SECRET", "")
	if code := run([]string{"serve"}, io.Discard); code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
}

func TestStdioAttachmentFileTools(t *testing.T) {
	api := newFakeAPI(t)
	var uploaded string
	api.handle("POST /api/v1/default/projects/TF/items/2/attachments", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(1 << 20)
		f, h, err := r.FormFile("file")
		if err == nil {
			b, _ := io.ReadAll(f)
			uploaded = h.Filename + ":" + string(b)
		}
		writeData(t, w, Attachment{ID: "a1", Filename: h.Filename})
	})
	api.handle("GET /api/v1/default/projects/TF/items/2/attachments/a1", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "downloaded body")
	})
	s := stdioServerFor(t, api, &toolSession{namespace: "default"})

	dir := t.TempDir()
	src := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(src, []byte("local content"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := callTool(t, s, t.Context(), "upload_attachment", map[string]any{"display_id": "TF-2", "file_path": src})
	if r.IsError || uploaded != "notes.txt:local content" {
		t.Fatalf("upload: %s / %q", allText(r), uploaded)
	}
	r = callTool(t, s, t.Context(), "upload_attachment", map[string]any{"display_id": "TF-2", "file_path": filepath.Join(dir, "missing")})
	if !r.IsError {
		t.Fatal("missing file accepted")
	}

	dst := filepath.Join(dir, "out.txt")
	r = callTool(t, s, t.Context(), "download_attachment", map[string]any{"display_id": "TF-2", "attachment_id": "a1", "file_path": dst})
	if r.IsError {
		t.Fatalf("download: %s", allText(r))
	}
	got, _ := os.ReadFile(dst)
	if string(got) != "downloaded body" || !strings.Contains(allText(r), "15 bytes") {
		t.Fatalf("download wrote %q, said %q", got, allText(r))
	}
}

func TestStaticTokenNeverRetries(t *testing.T) {
	api := newFakeAPI(t)
	api.handle("/api/v1/default/projects", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"code":"UNAUTHORIZED","message":"invalid API key"}}`, http.StatusUnauthorized)
	})
	s := stdioServerFor(t, api, &toolSession{})
	r := callTool(t, s, t.Context(), "list_projects", nil)
	if !r.IsError || !strings.Contains(allText(r), "invalid API key") {
		t.Fatalf("result = %s", allText(r))
	}
	if n := len(api.seen()); n != 1 {
		t.Fatalf("requests = %d, want 1", n)
	}
	for _, req := range api.seen() {
		if !strings.HasPrefix(req.UA, "taskwondo-mcp/dev (") {
			t.Fatalf("User-Agent = %q", req.UA)
		}
	}
}

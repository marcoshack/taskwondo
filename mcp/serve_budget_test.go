package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// blockingUpload makes the attachment route wait until release is closed, so
// a test can hold the large-request budget.
func blockingUpload(t *testing.T, h *remoteHarness) (entered chan struct{}, release chan struct{}) {
	t.Helper()
	entered, release = make(chan struct{}, 8), make(chan struct{})
	h.api.handle("POST /api/v1/acme/projects/TF/items/3/attachments", func(w http.ResponseWriter, _ *http.Request) {
		entered <- struct{}{}
		<-release
		writeData(t, w, Attachment{ID: "att-1", Filename: "f.bin", SizeBytes: 1})
	})
	return entered, release
}

func uploadArgs(content []byte) map[string]any {
	return map[string]any{
		"display_id": "TF-3", "namespace": "acme", "filename": "f.bin",
		"content_base64": base64.StdEncoding.EncodeToString(content),
	}
}

func TestLargeRequestsShareABudget(t *testing.T) {
	h := newRemoteHarness(t, func(c *serveConfig) { c.maxConcurrentLarge = 1 })
	h.rs.large.wait = 200 * time.Millisecond
	entered, release := blockingUpload(t, h)
	h.api.handle("GET /api/v1/acme/projects/TF/items/3/attachments", func(w http.ResponseWriter, _ *http.Request) {
		writeData(t, w, []Attachment{{ID: "att-9", Filename: "a.txt", ContentType: "text/plain", SizeBytes: 2}})
	})
	h.api.handle("GET /api/v1/acme/projects/TF/items/3/attachments/att-9", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("hi"))
	})

	// A small upload holds the only slot: the tool, not its body size, decides.
	var wg sync.WaitGroup
	wg.Add(1)
	var first string
	go func() {
		defer wg.Done()
		first = h.callToolAsync(subjectToken("holder"), "upload_attachment", uploadArgs([]byte("x")))
	}()
	<-entered

	// Another upload, a download, and a large body for any tool wait, then
	// get the busy tool error.
	if r := h.callTool(t, subjectToken("second"), "upload_attachment", uploadArgs([]byte("y"))); !r.IsError || allText(r) != serverBusyMessage {
		t.Fatalf("second upload = %q", allText(r))
	}
	if r := h.callTool(t, subjectToken("second"), "download_attachment", map[string]any{
		"display_id": "TF-3", "namespace": "acme", "attachment_id": "att-9",
	}); !r.IsError || allText(r) != serverBusyMessage {
		t.Fatalf("download = %q", allText(r))
	}
	bigComment := map[string]any{"display_id": "TF-3", "namespace": "acme", "body": strings.Repeat("a", largeBodyThreshold+10)}
	if r := h.callTool(t, subjectToken("second"), "add_comment", bigComment); !r.IsError || allText(r) != serverBusyMessage {
		t.Fatalf("large add_comment = %q", allText(r))
	}
	// Small requests do not wait.
	start := time.Now()
	if resp, body := h.post(t, "Bearer "+subjectToken("small"), initializeBody()); resp.StatusCode != http.StatusOK {
		t.Fatalf("initialize while busy = %d %s", resp.StatusCode, body)
	}
	if time.Since(start) > 150*time.Millisecond {
		t.Fatal("a small request waited for the large budget")
	}

	close(release)
	wg.Wait()
	if strings.Contains(first, serverBusyMessage) {
		t.Fatalf("first upload = %q", first)
	}
	// The slot is free again once the reply is written.
	if r := h.callTool(t, subjectToken("third"), "download_attachment", map[string]any{
		"display_id": "TF-3", "namespace": "acme", "attachment_id": "att-9",
	}); r.IsError {
		t.Fatalf("download after release = %q", allText(r))
	}
}

// A request waiting for a slot proceeds as soon as one frees up.
func TestLargeRequestWaitsForASlot(t *testing.T) {
	h := newRemoteHarness(t, func(c *serveConfig) { c.maxConcurrentLarge = 1 })
	entered, release := blockingUpload(t, h)
	var wg sync.WaitGroup
	results := make([]string, 2)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = h.callToolAsync(subjectToken("u"+string(rune('a'+i))), "upload_attachment", uploadArgs([]byte("x")))
		}(i)
	}
	<-entered
	select {
	case <-entered:
		t.Fatal("two large requests ran at once with a budget of one")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	wg.Wait()
	for i, r := range results {
		if strings.Contains(r, serverBusyMessage) || !strings.Contains(r, "Uploaded") {
			t.Fatalf("upload %d = %q", i, r)
		}
	}
}

// When the id is not in the part of a large body already read, a busy
// request cannot get a tool error and gets a 503 instead.
func TestBusyLargeBodyWithoutAnEarlyIDIs503(t *testing.T) {
	h := newRemoteHarness(t, func(c *serveConfig) { c.maxConcurrentLarge = 1 })
	h.rs.large.wait = 100 * time.Millisecond
	entered, release := blockingUpload(t, h)
	defer close(release)
	go h.callToolAsync(subjectToken("holder"), "upload_attachment", uploadArgs([]byte("x")))
	<-entered

	body := []byte(`{"jsonrpc":"2.0","method":"tools/call","params":{"name":"add_comment","arguments":{"body":"` +
		strings.Repeat("a", largeBodyThreshold+10) + `"}},"id":7}`)
	resp, out := h.post(t, "Bearer "+subjectToken("late-id"), body)
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" ||
		!strings.Contains(string(out), "busy") {
		t.Fatalf("status = %d %s", resp.StatusCode, out)
	}
	assertCORS(t, resp)
}

func TestBusyReplyCarriesTheRequestID(t *testing.T) {
	for _, id := range []string{`7`, `"abc"`} {
		prefix := []byte(`{"jsonrpc":"2.0","id":` + id + `,"method":"tools/call","params":{"name":"x","arguments":{"a":"` + strings.Repeat("z", 100))
		rec := newBufferedResponse()
		writeBusy(rec, prefix)
		var reply struct {
			ID     json.RawMessage `json:"id"`
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(rec.body.Bytes(), &reply); err != nil {
			t.Fatal(err)
		}
		if rec.status != http.StatusOK || string(reply.ID) != id || !reply.Result.IsError || reply.Result.Content[0].Text != serverBusyMessage {
			t.Fatalf("reply = %d %s", rec.status, rec.body.Bytes())
		}
	}
}

func TestPeekRPC(t *testing.T) {
	cases := []struct {
		prefix, id, method string
	}{
		{`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{}}`, `1`, "tools/call"},
		{`{"method":"tools/call","id":"x-1","params":{"a":"cut off`, `"x-1"`, "tools/call"},
		{`{"jsonrpc":"2.0","method":"tools/call","params":{"a":"cut off`, ``, "tools/call"},
		{`{"id":null,"method":"tools/call"}`, ``, "tools/call"},
		{`{"id":{"x":1},"method":"tools/call"}`, ``, "tools/call"},
		{`[{"id":1}]`, ``, ""},
		{`garbage`, ``, ""},
		{``, ``, ""},
	}
	for _, tc := range cases {
		id, method := peekRPC([]byte(tc.prefix))
		if string(id) != tc.id || method != tc.method {
			t.Errorf("peekRPC(%q) = %q %q, want %q %q", tc.prefix, id, method, tc.id, tc.method)
		}
	}
}

// callToolAsync is callTool for a goroutine: it reports failures as text
// instead of failing the test from outside the test goroutine.
func (h *remoteHarness) callToolAsync(bearer, name string, args map[string]any) string {
	req, err := http.NewRequest(http.MethodPost, h.srv.URL+"/mcp", bytes.NewReader(toolCallBody(name, args)))
	if err != nil {
		return "request: " + err.Error()
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "request: " + err.Error()
	}
	defer resp.Body.Close()
	var envelope struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil || resp.StatusCode != http.StatusOK {
		return "bad reply"
	}
	var texts []string
	for _, c := range envelope.Result.Content {
		texts = append(texts, c.Text)
	}
	return strings.Join(texts, "\n")
}

func TestDecodeBase64Variants(t *testing.T) {
	content := []byte{0xfb, 0xff, 0xfe, 'h', 'i', 0x00, 0x01}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		s := enc.EncodeToString(content)
		for _, in := range []string{s, s[:4] + "\r\n" + s[4:] + "\n"} {
			got, err := decodeBase64(in)
			if err != nil || !bytes.Equal(got, content) {
				t.Errorf("decode %q = %v %v", in, got, err)
			}
		}
	}
	for _, bad := range []string{"%%%", "ab+-cd==", "a"} {
		if _, err := decodeBase64(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

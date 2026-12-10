package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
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

func (g *largeGate) inUseNow() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.inUse
}

// A subject holds at most one large slot: its second concurrent large
// request waits without taking another, so another subject still gets one.
func TestOneSubjectHoldsAtMostOneLargeSlot(t *testing.T) {
	h := newRemoteHarness(t, func(c *serveConfig) { c.maxConcurrentLarge = 2 })
	h.rs.large.wait = 5 * time.Second
	entered, release := blockingUpload(t, h)

	var wg sync.WaitGroup
	results := make([]string, 3)
	upload := func(i int, subject string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = h.callToolAsync(subjectToken(subject), "upload_attachment", uploadArgs([]byte("x")))
		}()
	}
	// The greedy subject sends two uploads at once.
	upload(0, "greedy")
	upload(1, "greedy")
	<-entered
	select {
	case <-entered:
		t.Fatal("one subject holds two large slots")
	case <-time.After(150 * time.Millisecond):
	}
	if got := h.rs.large.inUseNow(); got != 1 {
		t.Fatalf("slots in use = %d, want 1 (the waiting request must not take one)", got)
	}
	// Another subject gets the free slot at once.
	upload(2, "other")
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("another subject's upload did not get a slot")
	}
	close(release)
	wg.Wait()
	for i, r := range results {
		if !strings.Contains(r, "Uploaded") {
			t.Fatalf("upload %d = %q", i, r)
		}
	}
	if got := h.rs.large.inUseNow(); got != 0 {
		t.Fatalf("slots in use after all = %d", got)
	}
}

// A subject looping two parallel uploads never stops another subject's
// uploads from getting a slot.
func TestGreedySubjectCannotStarveAnother(t *testing.T) {
	h := newRemoteHarness(t, func(c *serveConfig) { c.maxConcurrentLarge = 2 })
	h.rs.large.wait = 300 * time.Millisecond
	h.api.handle("POST /api/v1/acme/projects/TF/items/3/attachments", func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(20 * time.Millisecond)
		writeData(t, w, Attachment{ID: "att-1", Filename: "f.bin", SizeBytes: 1})
	})
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				h.callToolAsync(subjectToken("greedy"), "upload_attachment", uploadArgs([]byte("x")))
			}
		}()
	}
	defer func() {
		close(stop)
		wg.Wait()
	}()
	for i := 0; i < 10; i++ {
		if r := h.callTool(t, subjectToken("other"), "upload_attachment", uploadArgs([]byte("y"))); r.IsError {
			t.Fatalf("other subject's upload %d = %q", i, allText(r))
		}
	}
}

func TestLargeGateUnit(t *testing.T) {
	g := newLargeGate(2)
	g.wait = 50 * time.Millisecond
	a1, a2, b := &largeSlot{gate: g, subject: "a"}, &largeSlot{gate: g, subject: "a"}, &largeSlot{gate: g, subject: "b"}
	if err := a1.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := a1.acquire(context.Background()); err != nil || g.inUseNow() != 1 {
		t.Fatalf("re-acquire: %v, in use %d", err, g.inUseNow())
	}
	if err := a2.acquire(context.Background()); !errors.Is(err, errServerBusy) || g.inUseNow() != 1 {
		t.Fatalf("second slot for a: %v, in use %d", err, g.inUseNow())
	}
	if err := b.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	// a's second request proceeds once a's first lets go.
	g.wait = 2 * time.Second
	done := make(chan error, 1)
	go func() { done <- a2.acquire(context.Background()) }()
	time.Sleep(20 * time.Millisecond)
	a1.release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := &largeSlot{gate: g, subject: "c"}
	if err := c.acquire(ctx); !errors.Is(err, errServerBusy) {
		t.Fatalf("cancelled wait = %v", err)
	}
	a2.release()
	b.release()
	b.release()
	if g.inUseNow() != 0 || len(g.holders) != 0 {
		t.Fatalf("after release: in use %d, holders %v", g.inUseNow(), g.holders)
	}
}

// slowBodyPost sends a POST whose body is head followed by nothing until the
// returned stop is called. done gets the status, or -1 on a transport error.
func slowBodyPost(h *remoteHarness, bearer string, head []byte) (done chan int, stop func()) {
	pr, pw := io.Pipe()
	done = make(chan int, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, h.srv.URL+"/mcp", pr)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- -1
			return
		}
		resp.Body.Close()
		done <- resp.StatusCode
	}()
	go func() { _, _ = pw.Write(head) }()
	return done, func() { pw.Close() }
}

// A trickled body is cut off at the read deadline and gives back the large
// slot it took.
func TestSlowBodyIsCutOffAndFreesItsSlot(t *testing.T) {
	h := newRemoteHarness(t, func(c *serveConfig) { c.maxConcurrentLarge = 1 })
	h.rs.bodyReadTimeout = 300 * time.Millisecond

	// Small: stalls before the body is complete.
	done, stop := slowBodyPost(h, subjectToken("slow-small"), []byte(`{"jsonrpc":"2.0",`))
	defer stop()
	select {
	case code := <-done:
		if code != -1 && code != http.StatusBadRequest {
			t.Fatalf("slow small body = %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a stalled body was not cut off")
	}

	// Large: past the threshold, so it holds the only slot, then stalls.
	head := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"add_comment","arguments":{"body":"` +
		strings.Repeat("a", largeBodyThreshold+10))
	done, stop2 := slowBodyPost(h, subjectToken("slow-large"), head)
	defer stop2()
	deadline := time.Now().Add(2 * time.Second)
	for h.rs.large.inUseNow() != 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if h.rs.large.inUseNow() != 1 {
		t.Fatal("the large body never took a slot")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a stalled large body was not cut off")
	}
	deadline = time.Now().Add(2 * time.Second)
	for h.rs.large.inUseNow() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := h.rs.large.inUseNow(); got != 0 {
		t.Fatalf("slot still held after the deadline: %d", got)
	}
	h.api.handle("POST /api/v1/acme/projects/TF/items/3/attachments", func(w http.ResponseWriter, _ *http.Request) {
		writeData(t, w, Attachment{ID: "att-1", Filename: "f.bin", SizeBytes: 1})
	})
	if r := h.callTool(t, subjectToken("next"), "upload_attachment", uploadArgs([]byte("x"))); r.IsError {
		t.Fatalf("upload after the slow body = %q", allText(r))
	}
}

// The read deadline is lifted once the body is in, so a tool call that runs
// longer than it is not cut.
func TestLongToolCallOutlivesTheBodyDeadline(t *testing.T) {
	h := newRemoteHarness(t, nil)
	h.rs.bodyReadTimeout = 200 * time.Millisecond
	h.api.handle("POST /api/v1/acme/projects/TF/items/3/attachments", func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(700 * time.Millisecond)
		writeData(t, w, Attachment{ID: "att-1", Filename: "f.bin", SizeBytes: 1})
	})
	for _, size := range []int{1, largeBodyThreshold} {
		if r := h.callTool(t, subjectToken("patient"), "upload_attachment", uploadArgs(bytes.Repeat([]byte("x"), size))); r.IsError {
			t.Fatalf("long upload of %d bytes = %q", size, allText(r))
		}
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

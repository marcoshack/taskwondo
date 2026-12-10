package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"
)

// Serve mode bounds its memory by letting only a few large requests run at
// once. A request is large when its body is over largeBodyThreshold, or when
// it calls a tool that moves an attachment inline; each holds a whole file
// (and its base64 form, and the JSON around it) in memory for the call.

const (
	largeBodyThreshold = 1 << 20
	largeSlotWait      = 30 * time.Second
	serverBusyMessage  = "The server is busy; try again."
	defaultMaxLarge    = 2
)

// largeTools are the tools that hold an attachment in memory in serve mode.
var largeTools = map[string]bool{"upload_attachment": true, "download_attachment": true}

var errServerBusy = errors.New("server busy")

// largeGate is the server-wide budget of large requests in flight. A subject
// (one connector token) holds at most one slot at a time: its second
// concurrent large request waits without taking another, so one client
// running uploads in parallel cannot keep everyone else out.
type largeGate struct {
	mu      sync.Mutex
	size    int
	inUse   int
	holders map[string]bool
	// changed is closed and replaced whenever a slot is released, waking
	// every waiter to try again.
	changed chan struct{}
	wait    time.Duration
}

func newLargeGate(n int) *largeGate {
	return &largeGate{size: n, holders: map[string]bool{}, changed: make(chan struct{}), wait: largeSlotWait}
}

// tryTake takes a slot for subject if one is free and the subject holds
// none. Otherwise it returns the channel that is closed on the next release.
func (g *largeGate) tryTake(subject string) (bool, <-chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inUse < g.size && !g.holders[subject] {
		g.inUse++
		g.holders[subject] = true
		return true, nil
	}
	return false, g.changed
}

func (g *largeGate) give(subject string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.inUse--
	delete(g.holders, subject)
	close(g.changed)
	g.changed = make(chan struct{})
}

// largeSlot is one request's claim on the gate. It is taken at most once per
// request, by whichever comes first (the body read or the tool), and held
// until the reply is written, so the reply's copy of a download counts too.
type largeSlot struct {
	gate    *largeGate
	subject string
	mu      sync.Mutex
	held    bool
}

func (s *largeSlot) acquire(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held {
		return nil
	}
	t := time.NewTimer(s.gate.wait)
	defer t.Stop()
	for {
		ok, changed := s.gate.tryTake(s.subject)
		if ok {
			s.held = true
			return nil
		}
		select {
		case <-changed:
		case <-t.C:
			return errServerBusy
		case <-ctx.Done():
			return errServerBusy
		}
	}
}

func (s *largeSlot) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held {
		s.gate.give(s.subject)
		s.held = false
	}
}

func withLargeSlot(ctx context.Context, s *largeSlot) context.Context {
	return context.WithValue(ctx, ctxKeyLargeSlot, s)
}

func largeSlotFrom(ctx context.Context) *largeSlot {
	s, _ := ctx.Value(ctxKeyLargeSlot).(*largeSlot)
	return s
}

// limitedBody is the request body with the size cap. It remembers hitting the
// cap so the reply can become the 413, whatever the MCP layer made of the
// short read.
type limitedBody struct {
	r        io.Reader
	closer   io.Closer
	tooLarge bool
}

func (b *limitedBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		b.tooLarge = true
	}
	return n, err
}

func (b *limitedBody) Close() error { return b.closer.Close() }

// openBody reads the first largeBodyThreshold bytes of the request. When the
// body goes on past them, the request takes a large slot before the rest is
// read, so at most the gate's size of large bodies is ever in memory. The
// returned body replays the prefix and streams the rest, without another
// copy; prefix is what was read, for a busy reply.
func openBody(ctx context.Context, w http.ResponseWriter, r *http.Request, limit int64, slot *largeSlot) (body *limitedBody, prefix []byte, err error) {
	capped := &limitedBody{r: http.MaxBytesReader(w, r.Body, limit), closer: r.Body}
	head := make([]byte, 0, min(largeBodyThreshold+1, max(r.ContentLength, 512)))
	buf := bytes.NewBuffer(head)
	if _, err := io.CopyN(buf, capped, largeBodyThreshold+1); err != nil && !errors.Is(err, io.EOF) {
		return capped, buf.Bytes(), err
	}
	prefix = buf.Bytes()
	if len(prefix) > largeBodyThreshold {
		if err := slot.acquire(ctx); err != nil {
			return capped, prefix, err
		}
	}
	return &limitedBody{r: io.MultiReader(bytes.NewReader(prefix), capped), closer: r.Body, tooLarge: capped.tooLarge}, prefix, nil
}

// writeBusy answers a request the gate turned away. A tools/call whose id is
// in the part of the body already read gets a tool error, which an assistant
// shows and retries; anything else gets a 503 with Retry-After.
func writeBusy(w http.ResponseWriter, prefix []byte) {
	id, method := peekRPC(prefix)
	if id == nil || method != "tools/call" {
		w.Header().Set("Retry-After", "5")
		writeEnvelopeError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "the server is busy; try again shortly")
		return
	}
	reply, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result": map[string]any{
			"content": []map[string]string{{"type": "text", "text": serverBusyMessage}},
			"isError": true,
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(reply)
}

// peekRPC reads a JSON-RPC request's id and method from the start of its
// body, which may be cut off; members after the first one that does not fit
// are not seen.
func peekRPC(prefix []byte) (id json.RawMessage, method string) {
	dec := json.NewDecoder(bytes.NewReader(prefix))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, ""
	}
	for dec.More() && (id == nil || method == "") {
		tok, err := dec.Token()
		if err != nil {
			return nil, ""
		}
		key, _ := tok.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			break
		}
		switch key {
		case "id":
			if len(raw) > 0 && (raw[0] == '"' || raw[0] == '-' || (raw[0] >= '0' && raw[0] <= '9')) {
				id = raw
			}
		case "method":
			_ = json.Unmarshal(raw, &method)
		}
	}
	return id, method
}

// bodyReadTimeout is how long a request's body may take to arrive, counted
// from when the handler starts.
const bodyReadTimeout = 60 * time.Second

// setBodyDeadline bounds the time the rest of r's body may take, so a body
// trickled in cannot hold a large slot. net/http clears the connection's read
// deadline itself when the body reaches its end (it starts its background
// read then), so a tool call that runs past the deadline is not cut; a
// request without a body is left alone, since that background read is
// already running and the deadline would cancel the request.
func setBodyDeadline(w http.ResponseWriter, r *http.Request, d time.Duration) {
	if r.Body == nil || r.Body == http.NoBody {
		return
	}
	// A writer that is not a real connection (a test recorder) cannot bound
	// anything; the error is ignored.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(d))
}

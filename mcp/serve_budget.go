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

// largeGate is the server-wide budget of large requests in flight.
type largeGate struct {
	slots chan struct{}
	wait  time.Duration
}

func newLargeGate(n int) *largeGate {
	return &largeGate{slots: make(chan struct{}, n), wait: largeSlotWait}
}

// largeSlot is one request's claim on the gate. It is taken at most once per
// request, by whichever comes first (the body read or the tool), and held
// until the reply is written, so the reply's copy of a download counts too.
type largeSlot struct {
	gate *largeGate
	mu   sync.Mutex
	held bool
}

func (s *largeSlot) acquire(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held {
		return nil
	}
	t := time.NewTimer(s.gate.wait)
	defer t.Stop()
	select {
	case s.gate.slots <- struct{}{}:
		s.held = true
		return nil
	case <-t.C:
		return errServerBusy
	case <-ctx.Done():
		return errServerBusy
	}
}

func (s *largeSlot) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held {
		<-s.gate.slots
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

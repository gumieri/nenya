package mcp

// Pins for the part-2a transport injection (7915dcf5 slice 2): an
// OAuth-armed transport's bearer rides EVERY outgoing MCP request — the
// legacy SSE handshake and the message POST — and overrides a static
// Authorization header, because for an OAuth-armed server the token IS the
// credential (NENYA-183: no unauthenticated degradation). A nil hook leaves
// the wire byte-identical to today's behavior. RED at compile level
// pre-wiring; mutations after GREEN drop the behavior and watch each pin
// go red.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// TestHTTPTransportBearerOverridesStaticHeader pins the setHeaders
// precedence: the bearer hook wins over a static Authorization header, and
// a nil hook leaves the static headers untouched.
func TestHTTPTransportBearerOverridesStaticHeader(t *testing.T) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://mcp.example/sse", nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	tr := NewHTTPTransport(TransportConfig{
		URL: "http://mcp.example/sse",
		Headers: map[string]string{
			"Authorization": "Bearer static-configured",
			"X-Tenant":      "tenant-a",
		},
		BearerToken: func() (string, bool) { return "at-pin-oauth", true },
	})
	if err := tr.setHeaders(req); err != nil {
		t.Fatalf("setHeaders (armed): %v", err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer at-pin-oauth" {
		t.Fatalf("the armed bearer must override the static credential, got %q", got)
	}
	if got := req.Header.Get("X-Tenant"); got != "tenant-a" {
		t.Fatalf("static headers survive alongside the bearer, got %q", got)
	}

	plain := NewHTTPTransport(TransportConfig{
		URL:     "http://mcp.example/sse",
		Headers: map[string]string{"Authorization": "Bearer static-configured"},
	})
	req2, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://mcp.example/sse", nil)
	if err := plain.setHeaders(req2); err != nil {
		t.Fatalf("setHeaders (nil hook): %v", err)
	}
	if got := req2.Header.Get("Authorization"); got != "Bearer static-configured" {
		t.Fatalf("a nil hook must not touch the static credential, got %q", got)
	}
}

// bearerFixture is a minimal legacy MCP server: the /sse handshake emits the
// endpoint event and serves pushed JSON-RPC responses; /message accepts
// POSTs and answers 202 while the response rides the stream. Every
// request's Authorization header is recorded for the pins.
type bearerFixture struct {
	server *httptest.Server
	pushCh chan Response
	mu     sync.Mutex
	auths  []string
}

func newBearerFixture(t *testing.T, hook func() (string, bool)) (*bearerFixture, *HTTPTransport) {
	t.Helper()
	fx := &bearerFixture{pushCh: make(chan Response, 8)}
	var msgURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/sse", func(w http.ResponseWriter, r *http.Request) {
		fx.mu.Lock()
		fx.auths = append(fx.auths, "GET "+r.Header.Get("Authorization"))
		fx.mu.Unlock()
		flusher := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()
		_, _ = fmt.Fprintf(w, "event: endpoint\ndata: {\"endpoint\":%q}\n\n", msgURL)
		flusher.Flush()
		for {
			select {
			case resp := <-fx.pushCh:
				encoded, _ := json.Marshal(resp)
				_, _ = fmt.Fprintf(w, "data:%s\n\n", encoded)
				flusher.Flush()
			case <-r.Context().Done():
				return
			}
		}
	})
	mux.HandleFunc("/message", func(w http.ResponseWriter, r *http.Request) {
		fx.mu.Lock()
		fx.auths = append(fx.auths, "POST "+r.Header.Get("Authorization"))
		fx.mu.Unlock()
		var req Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid JSON-RPC", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		fx.pushCh <- Response{JSONRPC: JSONRPCVersion2, ID: req.ID, Result: map[string]string{"echo": req.Method}}
	})
	fx.server = httptest.NewServer(mux)
	t.Cleanup(fx.server.Close)
	msgURL = fx.server.URL + "/message"
	tr := NewHTTPTransport(TransportConfig{
		URL:         fx.server.URL + "/sse",
		BearerToken: hook,
	})
	// LIFO: the transport close runs before the server cleanup, tearing
	// down the SSE connection so server.Close's active-connection wait can
	// drain (the /sse handler exits on the request context's cancellation).
	t.Cleanup(func() { _ = tr.Close() })
	return fx, tr
}

func (fx *bearerFixture) seenAuths() []string {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	return append([]string(nil), fx.auths...)
}

// TestTransportArmedHookWithoutTokenFailsClosed pins the round-1 finding 2
// refusal: an ARMED hook that yields no token refuses the request outright
// — the endpoint sees ZERO hits, and neither the handshake nor a message
// POST degrades into a static or absent credential (NENYA-183). Recovery
// re-authorization is the only way forward.
func TestTransportArmedHookWithoutTokenFailsClosed(t *testing.T) {
	fx, tr := newBearerFixture(t, func() (string, bool) { return "", false })
	if err := tr.Connect(context.Background()); err == nil {
		t.Fatal("an armed hook yielding no token must refuse the handshake")
	}
	if hits := len(fx.seenAuths()); hits != 0 {
		t.Fatalf("the endpoint must see zero requests from an armed-but-unarmed transport, got %d", hits)
	}

	fx2, tr2 := newBearerFixture(t, func() (string, bool) { return "   ", true })
	if err := tr2.Connect(context.Background()); err == nil {
		t.Fatal("an armed hook yielding a blank token must refuse the handshake")
	}
	if hits := len(fx2.seenAuths()); hits != 0 {
		t.Fatalf("a blank bearer must refuse too, endpoint hits: %d", hits)
	}
}

// TestHTTPTransportBearerOnWire pins the injection through the real request
// paths: the SSE handshake GET and the message POST both carry the armed
// bearer; the nil-hook control sends none (the pre-wiring wire).
func TestHTTPTransportBearerOnWire(t *testing.T) {
	fx, tr := newBearerFixture(t, func() (string, bool) { return "at-pin-oauth", true })
	if err := tr.Connect(context.Background()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if _, err := tr.SendRequest(context.Background(), "ping", nil); err != nil {
		t.Fatalf("SendRequest: %v", err)
	}
	auths := fx.seenAuths()
	if len(auths) < 2 {
		t.Fatalf("expected the handshake and a message request, got %v", auths)
	}
	for _, a := range auths {
		if a != "GET Bearer at-pin-oauth" && a != "POST Bearer at-pin-oauth" {
			t.Fatalf("an OAuth-armed request carried %q", a)
		}
	}

	fx2, tr2 := newBearerFixture(t, nil)
	if err := tr2.Connect(context.Background()); err != nil {
		t.Fatalf("Connect (control): %v", err)
	}
	if _, err := tr2.SendRequest(context.Background(), "ping", nil); err != nil {
		t.Fatalf("SendRequest (control): %v", err)
	}
	for _, a := range fx2.seenAuths() {
		if strings.Contains(a, "at-pin-oauth") {
			t.Fatalf("a nil hook must add no bearer, got %q", a)
		}
	}
}

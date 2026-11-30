package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// PIN (NENYA-369): TestClientStreamableTransportRoundTrip pins Streamable
// HTTP transport support for mcp_servers. Pre-fix this test cannot even
// compile (ClientConfig has no Transport field and no Streamable transport
// exists); post-fix it must pass end-to-end against a local fixture.
//
// streamableFixture is a minimal MCP Streamable HTTP server: JSON-RPC over
// POST, Mcp-Session-Id issued at initialize and REQUIRED on every
// subsequent request (so a passing round-trip proves header replay), and
// DELETE terminates the session (counted so Close can be asserted).
type streamableFixture struct {
	srv     *httptest.Server
	mu      sync.Mutex
	session string
	inits   int
	deletes int
	// poisoned simulates the server dropping the session: non-initialize
	// requests answer 404 until the next initialize re-establishes one.
	poisoned bool
	// sseReplies makes tools/call respond as text/event-stream frames
	// (with a server-pushed notification frame first) instead of JSON.
	sseReplies bool
	// Knobs for the negative-path and framing tests:
	sseInit    bool // initialize replies as SSE frames
	reply202   bool // tools/call answers 202 (response undeliverable)
	mismatchID bool // tools/call replies with a different request id
	junkSSE    bool // a non-JSON data frame precedes the SSE response
	badAccept  int  // counted POSTs missing the negotiated Accept header
}

const fixtureSession = "sess-pin-1"

// fixtureMaxBody bounds fixture request-body reads (test-local; distinct
// from the transport's response caps).
const fixtureMaxBody = 1 << 20

func newStreamableFixture(t *testing.T) *streamableFixture {
	t.Helper()
	f := &streamableFixture{}
	writeJSON := func(w http.ResponseWriter, id any, result map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(Response{JSONRPC: JSONRPCVersion2, ID: id, Result: result})
	}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			f.mu.Lock()
			f.deletes++
			f.mu.Unlock()
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// Every POST must carry the negotiated Accept header (the
		// Streamable HTTP negotiation itself).
		if acc := r.Header.Get("Accept"); !strings.Contains(acc, "application/json") || !strings.Contains(acc, "text/event-stream") {
			f.mu.Lock()
			f.badAccept++
			f.mu.Unlock()
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, fixtureMaxBody))
		if err != nil {
			http.Error(w, "read failed", http.StatusBadRequest)
			return
		}
		var req Request
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}

		if req.Method == "initialize" {
			f.mu.Lock()
			f.session = fixtureSession
			f.inits++
			f.poisoned = false // a fresh handshake re-establishes the session
			f.mu.Unlock()
			w.Header().Set("Mcp-Session-Id", fixtureSession)
			if f.sseInit {
				// SSE-framed initialize reply (with a non-JSON junk frame
				// first when the knob is set): must parse like any other.
				w.Header().Set("Content-Type", "text/event-stream")
				if f.junkSSE {
					_, _ = fmt.Fprint(w, "data: not json at all\n\n")
				}
				initResp := Response{JSONRPC: JSONRPCVersion2, ID: req.ID, Result: map[string]any{
					"protocolVersion": "2025-03-26",
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]any{"name": "pin-fixture", "version": "0.0.1"},
				}}
				b, _ := json.Marshal(initResp)
				_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
				return
			}
			writeJSON(w, req.ID, map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "pin-fixture", "version": "0.0.1"},
			})
			return
		}

		// Every non-initialize request must replay the session header.
		if r.Header.Get("Mcp-Session-Id") != fixtureSession {
			http.Error(w, "missing or wrong Mcp-Session-Id", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		poisoned := f.poisoned
		sseReplies := f.sseReplies
		reply202 := f.reply202
		mismatchID := f.mismatchID
		junkSSE := f.junkSSE
		f.mu.Unlock()
		if poisoned {
			// Spec: 404 on a sessioned request means the session is gone.
			http.Error(w, "session not found", http.StatusNotFound)
			return
		}

		switch req.Method {
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeJSON(w, req.ID, map[string]any{
				"tools": []map[string]any{{
					"name":        "pin_tool",
					"description": "pin fixture tool",
					"inputSchema": map[string]any{"type": "object"},
				}},
			})
		case "tools/call":
			if reply202 {
				// A request answered 202: the response would ride the
				// optional GET server stream, which the transport does not
				// run — it must surface an error, not wait out the timeout.
				w.WriteHeader(http.StatusAccepted)
				return
			}
			respID := any(req.ID)
			if mismatchID {
				respID = "not-my-request"
			}
			if sseReplies {
				w.Header().Set("Content-Type", "text/event-stream")
				if junkSSE {
					_, _ = fmt.Fprint(w, "data: not json at all\n\n")
				}
				// A server-pushed notification first: must be skipped.
				_, _ = fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"progress\",\"params\":{}}\n\n")
				callResp := Response{JSONRPC: JSONRPCVersion2, ID: respID, Result: map[string]any{
					"content": []map[string]any{{"type": "text", "text": "pin-ok"}},
					"isError": false,
				}}
				b, _ := json.Marshal(callResp)
				_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
				return
			}
			writeJSON(w, respID, map[string]any{
				"content": []map[string]any{{"type": "text", "text": "pin-ok"}},
				"isError": false,
			})
		default:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(Response{JSONRPC: JSONRPCVersion2, ID: req.ID,
				Error: &Error{Code: ErrCodeMethodNotFound, Message: "method not found: " + req.Method}})
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func TestClientStreamableTransportRoundTrip(t *testing.T) {
	f := newStreamableFixture(t)
	client := NewClient(ClientConfig{
		Name:           "pin",
		URL:            f.srv.URL,
		Transport:      "streamable",
		ConnectTimeout: 2 * time.Second,
		RequestTimeout: 2 * time.Second,
	})
	defer func() { _ = client.Close() }()

	ctx := context.Background()
	if err := client.Initialize(ctx); err != nil {
		t.Fatalf("initialize failed: %v", err)
	}
	if !client.Ready() {
		t.Fatal("client not ready after initialize")
	}

	tools, err := client.RefreshTools(ctx)
	if err != nil {
		t.Fatalf("tools/list failed: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "pin_tool" {
		t.Fatalf("tools = %+v, want exactly [pin_tool]", tools)
	}

	res, err := client.CallTool(ctx, "pin_tool", map[string]any{"q": "x"})
	if err != nil {
		t.Fatalf("tools/call failed: %v", err)
	}
	if len(res.Content) != 1 || res.Content[0].Text != "pin-ok" {
		t.Fatalf("call result = %+v, want one text block pin-ok", res.Content)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inits < 1 || f.session != fixtureSession {
		t.Fatalf("fixture state: inits=%d session=%q", f.inits, f.session)
	}
}

func TestClientStreamableTransportCloseDeletesSession(t *testing.T) {
	f := newStreamableFixture(t)
	client := NewClient(ClientConfig{
		Name:           "pin",
		URL:            f.srv.URL,
		Transport:      "streamable",
		ConnectTimeout: 2 * time.Second,
		RequestTimeout: 2 * time.Second,
	})
	if err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("initialize failed: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deletes != 1 {
		t.Fatalf("DELETE count = %d, want exactly 1", f.deletes)
	}
}

// TestStreamableTransportSSEFramedResponse covers the Accept-side of the
// negotiation: a server that replies to tools/call with text/event-stream
// frames must be parsed, with server-pushed notifications interleaved
// before the response skipped.
func TestStreamableTransportSSEFramedResponse(t *testing.T) {
	f := newStreamableFixture(t)
	f.mu.Lock()
	f.sseReplies = true
	f.mu.Unlock()

	client := NewClient(ClientConfig{
		Name:           "pin",
		URL:            f.srv.URL,
		Transport:      "streamable",
		ConnectTimeout: 2 * time.Second,
		RequestTimeout: 2 * time.Second,
	})
	defer func() { _ = client.Close() }()

	ctx := context.Background()
	if err := client.Initialize(ctx); err != nil {
		t.Fatalf("initialize failed: %v", err)
	}
	if _, err := client.RefreshTools(ctx); err != nil {
		t.Fatalf("tools/list failed: %v", err)
	}
	res, err := client.CallTool(ctx, "pin_tool", map[string]any{"q": "x"})
	if err != nil {
		t.Fatalf("tools/call failed: %v", err)
	}
	if len(res.Content) != 1 || res.Content[0].Text != "pin-ok" {
		t.Fatalf("call result = %+v, want one text block pin-ok", res.Content)
	}
}

// TestStreamableTransportSessionExpiredRecovers pins the recovery path: a
// 404 on a sessioned request (server dropped the session) triggers the
// client's single-flight re-initialize and the call replays successfully
// on the fresh session.
func TestStreamableTransportSessionExpiredRecovers(t *testing.T) {
	f := newStreamableFixture(t)
	client := NewClient(ClientConfig{
		Name:           "pin",
		URL:            f.srv.URL,
		Transport:      "streamable",
		ConnectTimeout: 2 * time.Second,
		RequestTimeout: 2 * time.Second,
	})
	defer func() { _ = client.Close() }()

	ctx := context.Background()
	if err := client.Initialize(ctx); err != nil {
		t.Fatalf("initialize failed: %v", err)
	}
	if _, err := client.RefreshTools(ctx); err != nil {
		t.Fatalf("tools/list failed: %v", err)
	}
	f.mu.Lock()
	f.poisoned = true
	f.mu.Unlock()

	res, err := client.CallTool(ctx, "pin_tool", map[string]any{"q": "x"})
	if err != nil {
		t.Fatalf("tools/call did not recover from session expiry: %v", err)
	}
	if len(res.Content) != 1 || res.Content[0].Text != "pin-ok" {
		t.Fatalf("call result = %+v, want one text block pin-ok", res.Content)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inits < 2 {
		t.Fatalf("initialize count = %d, want the recovery re-handshake (>= 2)", f.inits)
	}
}

// legacySSEFixture is a minimal legacy HTTP+SSE server (GET /sse endpoint
// event + POST /message) that refuses POSTs on its SSE endpoint with 405 —
// the shape of a legacy-only server the "auto" negotiation must fall back
// from. `poison` makes the next tools/call fail at the transport level
// (HTTP 400) to force a client recovery; the next initialize clears it.
type legacySSEFixture struct {
	srv    *httptest.Server
	mu     sync.Mutex
	probes int
	poison bool
	inits  int

	respCh chan Response
}

func newLegacySSEFixture(t *testing.T) *legacySSEFixture {
	t.Helper()
	f := &legacySSEFixture{respCh: make(chan Response, 16)}
	dispatch := func(req Request) Response {
		switch req.Method {
		case "initialize":
			return Response{JSONRPC: JSONRPCVersion2, ID: req.ID, Result: map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities":    map[string]any{},
				"serverInfo":      map[string]any{"name": "legacy-fixture", "version": "0.0.1"},
			}}
		case "tools/list":
			return Response{JSONRPC: JSONRPCVersion2, ID: req.ID, Result: map[string]any{
				"tools": []map[string]any{{"name": "pin_tool", "description": "legacy", "inputSchema": map[string]any{"type": "object"}}},
			}}
		case "tools/call":
			return Response{JSONRPC: JSONRPCVersion2, ID: req.ID, Result: map[string]any{
				"content": []map[string]any{{"type": "text", "text": "pin-ok"}}, "isError": false,
			}}
		case "notifications/initialized":
			return Response{}
		default:
			return Response{JSONRPC: JSONRPCVersion2, ID: req.ID,
				Error: &Error{Code: ErrCodeMethodNotFound, Message: "method not found: " + req.Method}}
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/sse", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			// A legacy-only server's SSE endpoint does not accept POSTs:
			// this is the rejection the "auto" negotiation falls back from.
			f.mu.Lock()
			f.probes++
			f.mu.Unlock()
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("response writer not a flusher")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		endpointJSON, _ := json.Marshal(map[string]string{"endpoint": f.srv.URL + "/message"})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", endpointJSON)
		flusher.Flush()
		for {
			select {
			case <-r.Context().Done():
				return
			case resp := <-f.respCh:
				if resp.ID == nil && resp.Result == nil && resp.Error == nil {
					continue // notifications carry no reply frame
				}
				b, _ := json.Marshal(resp)
				_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
				flusher.Flush()
			}
		}
	})
	mux.HandleFunc("/message", func(w http.ResponseWriter, r *http.Request) {
		var req Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid JSON-RPC", http.StatusBadRequest)
			return
		}
		if req.Method == "initialize" {
			f.mu.Lock()
			f.inits++
			f.poison = false
			f.mu.Unlock()
		}
		if req.Method == "tools/call" {
			f.mu.Lock()
			poison := f.poison
			f.mu.Unlock()
			if poison {
				http.Error(w, "session expired", http.StatusBadRequest)
				return
			}
		}
		resp := dispatch(req)
		if resp.ID == nil && resp.Result == nil && resp.Error == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		f.respCh <- resp
		w.WriteHeader(http.StatusAccepted)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// TestClientTransportAutoFallsBackToSSE pins the auto negotiation: the
// client probes Streamable HTTP exactly once (a POST to the configured
// legacy-only server's SSE endpoint, rejected 405 before any session),
// falls back to the legacy SSE transport, and completes the full handshake
// and round-trip over it.
func TestClientTransportAutoFallsBackToSSE(t *testing.T) {
	f := newLegacySSEFixture(t)
	client := NewClient(ClientConfig{
		Name:           "pin",
		URL:            f.srv.URL + "/sse",
		Transport:      TransportAuto,
		ConnectTimeout: 2 * time.Second,
		RequestTimeout: 2 * time.Second,
	})
	defer func() { _ = client.Close() }()

	ctx := context.Background()
	if err := client.Initialize(ctx); err != nil {
		t.Fatalf("initialize failed after auto fallback: %v", err)
	}
	if _, err := client.RefreshTools(ctx); err != nil {
		t.Fatalf("tools/list failed: %v", err)
	}
	res, err := client.CallTool(ctx, "pin_tool", map[string]any{"q": "x"})
	if err != nil {
		t.Fatalf("tools/call failed: %v", err)
	}
	if len(res.Content) != 1 || res.Content[0].Text != "pin-ok" {
		t.Fatalf("call result = %+v, want one text block pin-ok", res.Content)
	}

	// The legacy fixture's /sse endpoint saw the probe (counted on its
	// POST rejection); the fallback then completed over the same endpoint.
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.probes != 1 {
		t.Fatalf("streamable probe count = %d, want exactly 1", f.probes)
	}
}

// TestClientTransportAutoRemembersFallbackAcrossRecovery pins the
// negotiated-kind persistence: after the auto fallback, a session recovery
// must rebuild the LEGACY SSE transport — the Streamable probe is never
// re-fired (probes stays 1) and the recovery handshake completes.
func TestClientTransportAutoRemembersFallbackAcrossRecovery(t *testing.T) {
	f := newLegacySSEFixture(t)
	client := NewClient(ClientConfig{
		Name:           "pin",
		URL:            f.srv.URL + "/sse",
		Transport:      TransportAuto,
		ConnectTimeout: 2 * time.Second,
		RequestTimeout: 2 * time.Second,
	})
	defer func() { _ = client.Close() }()

	ctx := context.Background()
	if err := client.Initialize(ctx); err != nil {
		t.Fatalf("initialize failed after auto fallback: %v", err)
	}
	if _, err := client.RefreshTools(ctx); err != nil {
		t.Fatalf("tools/list failed: %v", err)
	}

	// Poison the legacy session: the next tools/call fails at the transport
	// level, forcing the CallTool recovery path (re-initialize + replay).
	f.mu.Lock()
	f.poison = true
	f.mu.Unlock()

	res, err := client.CallTool(ctx, "pin_tool", map[string]any{"q": "x"})
	if err != nil {
		t.Fatalf("tools/call did not recover after fallback: %v", err)
	}
	if len(res.Content) != 1 || res.Content[0].Text != "pin-ok" {
		t.Fatalf("call result = %+v, want one text block pin-ok", res.Content)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.probes != 1 {
		t.Fatalf("streamable probe count = %d, want exactly 1 (recovery must not re-probe)", f.probes)
	}
	if f.inits < 2 {
		t.Fatalf("initialize count = %d, want the recovery re-handshake (>= 2)", f.inits)
	}
}

// TestStreamableTransportSSEFramedInitialize covers an initialize reply
// delivered as SSE frames, including a non-JSON junk frame before it.
func TestStreamableTransportSSEFramedInitialize(t *testing.T) {
	f := newStreamableFixture(t)
	f.mu.Lock()
	f.sseInit = true
	f.junkSSE = true
	f.mu.Unlock()

	client := NewClient(ClientConfig{
		Name:           "pin",
		URL:            f.srv.URL,
		Transport:      "streamable",
		ConnectTimeout: 2 * time.Second,
		RequestTimeout: 2 * time.Second,
	})
	defer func() { _ = client.Close() }()

	if err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("initialize failed: %v", err)
	}
}

// TestStreamableTransportRejects202OnRequest pins the honest 202-on-request
// failure: without the optional GET server stream there is no way to
// deliver the response, so the transport must error immediately instead of
// waiting out RequestTimeout.
func TestStreamableTransportRejects202OnRequest(t *testing.T) {
	f := newStreamableFixture(t)
	f.mu.Lock()
	f.reply202 = true
	f.mu.Unlock()

	client := NewClient(ClientConfig{
		Name:           "pin",
		URL:            f.srv.URL,
		Transport:      "streamable",
		ConnectTimeout: 2 * time.Second,
		RequestTimeout: 2 * time.Second,
	})
	defer func() { _ = client.Close() }()

	ctx := context.Background()
	if err := client.Initialize(ctx); err != nil {
		t.Fatalf("initialize failed: %v", err)
	}
	if _, err := client.RefreshTools(ctx); err != nil {
		t.Fatalf("tools/list failed: %v", err)
	}
	start := time.Now()
	_, err := client.CallTool(ctx, "pin_tool", map[string]any{"q": "x"})
	if err == nil {
		t.Fatal("tools/call accepted a 202 reply, want an error")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("202 handling waited %v instead of failing fast", elapsed)
	}
	if !strings.Contains(err.Error(), "no server stream") {
		t.Fatalf("error %q does not name the undeliverable-response cause", err)
	}
}

// TestStreamableTransportIDMismatchSurfaces pins the JSON-body id-mismatch
// behavior: a POST body IS this request's reply, so a mismatched id is a
// broken server surfaced immediately (documented legacy divergence).
func TestStreamableTransportIDMismatchSurfaces(t *testing.T) {
	f := newStreamableFixture(t)
	f.mu.Lock()
	f.mismatchID = true
	f.mu.Unlock()

	client := NewClient(ClientConfig{
		Name:           "pin",
		URL:            f.srv.URL,
		Transport:      "streamable",
		ConnectTimeout: 2 * time.Second,
		RequestTimeout: 2 * time.Second,
	})
	defer func() { _ = client.Close() }()

	ctx := context.Background()
	if err := client.Initialize(ctx); err != nil {
		t.Fatalf("initialize failed: %v", err)
	}
	if _, err := client.RefreshTools(ctx); err != nil {
		t.Fatalf("tools/list failed: %v", err)
	}
	if _, err := client.CallTool(ctx, "pin_tool", map[string]any{"q": "x"}); err == nil || !strings.Contains(err.Error(), "id mismatch") {
		t.Fatalf("err = %v, want an id-mismatch error", err)
	}
}

// TestStreamableTransportSSEJunkFrameSkipped covers the junk-frame skip: a
// non-JSON data frame before the SSE-framed response must not break the
// parse (it is skipped like an unrelated server push).
func TestStreamableTransportSSEJunkFrameSkipped(t *testing.T) {
	f := newStreamableFixture(t)
	f.mu.Lock()
	f.sseReplies = true
	f.junkSSE = true
	f.mu.Unlock()

	client := NewClient(ClientConfig{
		Name:           "pin",
		URL:            f.srv.URL,
		Transport:      "streamable",
		ConnectTimeout: 2 * time.Second,
		RequestTimeout: 2 * time.Second,
	})
	defer func() { _ = client.Close() }()

	ctx := context.Background()
	if err := client.Initialize(ctx); err != nil {
		t.Fatalf("initialize failed: %v", err)
	}
	if _, err := client.RefreshTools(ctx); err != nil {
		t.Fatalf("tools/list failed: %v", err)
	}
	res, err := client.CallTool(ctx, "pin_tool", map[string]any{"q": "x"})
	if err != nil {
		t.Fatalf("tools/call failed: %v", err)
	}
	if len(res.Content) != 1 || res.Content[0].Text != "pin-ok" {
		t.Fatalf("call result = %+v, want one text block pin-ok", res.Content)
	}
}

// TestStreamableTransportConcurrentRequests pins concurrent SendRequest
// safety: parallel tool calls each carry the replayed session header (the
// fixture rejects wrong sessions) and each get their own response back.
func TestStreamableTransportConcurrentRequests(t *testing.T) {
	f := newStreamableFixture(t)
	client := NewClient(ClientConfig{
		Name:           "pin",
		URL:            f.srv.URL,
		Transport:      "streamable",
		ConnectTimeout: 2 * time.Second,
		RequestTimeout: 2 * time.Second,
	})
	defer func() { _ = client.Close() }()

	ctx := context.Background()
	if err := client.Initialize(ctx); err != nil {
		t.Fatalf("initialize failed: %v", err)
	}
	if _, err := client.RefreshTools(ctx); err != nil {
		t.Fatalf("tools/list failed: %v", err)
	}

	const workers = 8
	errCh := make(chan error, workers)
	for i := 0; i < workers; i++ {
		go func() {
			res, err := client.CallTool(ctx, "pin_tool", map[string]any{"q": "x"})
			if err != nil {
				errCh <- err
				return
			}
			if len(res.Content) != 1 || res.Content[0].Text != "pin-ok" {
				errCh <- fmt.Errorf("call result = %+v", res.Content)
				return
			}
			errCh <- nil
		}()
	}
	for i := 0; i < workers; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("concurrent call failed: %v", err)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.badAccept != 0 {
		t.Fatalf("%d requests missed the negotiated Accept header", f.badAccept)
	}
}

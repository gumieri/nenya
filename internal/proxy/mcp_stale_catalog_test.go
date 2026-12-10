package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/mcp"
)

// Gateway Hardening II (work item c255b375): an MCP outage must not blank the
// tool surface mid-session. The last-known catalog is served MARKED STALE
// (WARN + /statsz status + counter), the next tool call lazily reconnects
// (the client's existing single-flight Recover), and servers that are
// PROVABLY gone (404/410 on the reconnect handshake) are hard-dropped with
// error_kind=mcp_unavailable instead of serving a dead catalog forever.

// goneableMCPServer is a minimal MCP server (legacy SSE transport) whose
// endpoint can be marked removed: every request then answers 410 Gone, the
// unambiguous removal status (a 404 has session/pre-session meaning on the
// streamable path; 410 is gone in every state).
type goneableMCPServer struct {
	t          testing.TB
	gone       atomic.Bool
	recovering atomic.Bool // the endpoint is back, with a CHANGED catalog
	srv        *httptest.Server
}

func newGoneableMCPServer(t *testing.T) *goneableMCPServer {
	t.Helper()
	g := &goneableMCPServer{t: t}
	mux := http.NewServeMux()
	mux.HandleFunc("/sse", g.handleSSE)
	mux.HandleFunc("/message", g.handleMessage)
	g.srv = httptest.NewServer(mux)
	t.Cleanup(g.srv.Close)
	return g
}

func (g *goneableMCPServer) setGone() { g.gone.Store(true) }

func (g *goneableMCPServer) handleSSE(w http.ResponseWriter, r *http.Request) {
	if g.gone.Load() && !g.recovering.Load() {
		w.WriteHeader(http.StatusGone)
		return
	}
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	endpointJSON, _ := json.Marshal(map[string]string{"endpoint": g.srv.URL + "/message"})
	_, _ = w.Write([]byte("data: " + string(endpointJSON) + "\n\n"))
	flusher.Flush()
	<-r.Context().Done()
}

func (g *goneableMCPServer) handleMessage(w http.ResponseWriter, r *http.Request) {
	if g.gone.Load() && !g.recovering.Load() {
		w.WriteHeader(http.StatusGone)
		return
	}
	var req mcp.Request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch req.Method {
	case "initialize":
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26","capabilities":{"tools":{}},"serverInfo":{"name":"mock-mcp","version":"0.1.0"}}}`))
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "tools/list":
		if g.recovering.Load() {
			// The recovered server dropped test_tool and added a replacement.
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"replacement_tool","description":"The replacement","inputSchema":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}}]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"test_tool","description":"A test tool","inputSchema":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}}]}}`))
	case "tools/call":
		if g.recovering.Load() {
			// The recovered server dropped test_tool: an unknown-tool RPC
			// error is what a call against it must surface.
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":3,"error":{"code":-32601,"message":"unknown tool: test_tool"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text","text":"ok"}]}}`))
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

// staleTestGateway builds a gateway with one initialized, ready MCP client
// and its catalog registered.
func staleTestGateway(t *testing.T, client *mcp.Client) (*gateway.NenyaGateway, *infra.Metrics) {
	t.Helper()
	toolIndex := mcp.NewToolRegistry()
	toolIndex.Register("memory", client.ListTools())
	cfg := config.Config{
		MCPServers: map[string]config.MCPServerConfig{},
		Agents: map[string]config.AgentConfig{
			"agent": {MCP: &config.AgentMCPConfig{Servers: []string{"memory"}}},
		},
	}
	metrics := infra.NewMetrics()
	gw := &gateway.NenyaGateway{
		Logger:       newTestLogger(),
		Metrics:      metrics,
		MCPClients:   map[string]*mcp.Client{"memory": client},
		MCPToolIndex: toolIndex,
		Config:       cfg,
	}
	return gw, metrics
}

func staleChatRequest(gw *gateway.NenyaGateway) *chatRequest {
	return &chatRequest{
		Payload: map[string]any{
			"messages": []interface{}{map[string]interface{}{"role": "user", "content": "hi"}},
		},
		ModelName: "agent",
		AgentName: "agent",
		Agent:     gw.Config.Agents["agent"],
		APIKey:    fullAccessTestKey(),
	}
}

// TestMCPOutageServesLastKnownCatalogAsStale pins the stale serve: with the
// transport dead but the catalog last-known, injection keeps the tool
// surface alive and marks the server stale (WARN + /statsz status + counter)
// — the surface no longer blanks mid-session.
func TestMCPOutageServesLastKnownCatalogAsStale(t *testing.T) {
	ms := newTestMCPServer(t)
	client := mcp.NewClient(mcp.ClientConfig{
		Name:   "nenya-test",
		URL:    ms.server.URL + "/sse",
		Logger: newTestLogger(),
	})
	if err := client.Initialize(t.Context()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.RefreshTools(t.Context()); err != nil {
		t.Fatalf("RefreshTools: %v", err)
	}

	gw, metrics := staleTestGateway(t, client)
	p := &Proxy{}
	p.StoreGateway(gw)

	// Outage: sever the client connections server-side (Server.Close would
	// wait on the still-streaming SSE handler); the transport's read loop
	// observes the break asynchronously, so wait for the client to see it.
	ms.server.CloseClientConnections()
	deadline := time.Now().Add(5 * time.Second)
	for client.Ready() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if client.Ready() {
		t.Fatalf("the client must observe the outage (transport not ready)")
	}
	if len(client.ListTools()) == 0 {
		t.Fatalf("the last-known catalog must survive the outage")
	}

	req := staleChatRequest(gw)
	if !p.injectMCPTools(gw, req.Payload, req) {
		t.Fatalf("an outage must serve the last-known catalog, not blank the tool surface")
	}
	tools, ok := req.Payload["tools"].([]interface{})
	if !ok || len(tools) == 0 {
		t.Fatalf("no tools injected from the stale catalog")
	}

	snap := gw.MCPServerStatusSnapshot()
	if entry, seen := snap["memory"]; !seen || entry.Status != "stale" {
		t.Fatalf("status = %q (seen=%v), want the stale mark in /statsz", entry.Status, seen)
	}
	var buf strings.Builder
	metrics.WritePrometheus(&buf)
	if !strings.Contains(buf.String(), "nenya_mcp_stale_catalog_serves_total") {
		t.Fatalf("stale serves are not counted:\n%s", buf.String())
	}
}

// TestMCPServerGoneDropsCatalogAndFailsClosed pins the hard drop: a 404/410
// on the reconnect handshake marks the server provably gone — the stale
// catalog stops being served and selection fails closed with
// error_kind=mcp_unavailable.
func TestMCPServerGoneDropsCatalogAndFailsClosed(t *testing.T) {
	ms := newGoneableMCPServer(t)
	client := mcp.NewClient(mcp.ClientConfig{
		Name:   "nenya-test",
		URL:    ms.srv.URL + "/sse",
		Logger: newTestLogger(),
	})
	if err := client.Initialize(t.Context()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.RefreshTools(t.Context()); err != nil {
		t.Fatalf("RefreshTools: %v", err)
	}

	gw, _ := staleTestGateway(t, client)
	p := &Proxy{}
	p.StoreGateway(gw)

	ms.setGone()
	if _, err := client.CallTool(t.Context(), "test_tool", map[string]any{"query": "x"}); err == nil {
		t.Fatalf("a call against a removed endpoint must fail")
	}
	if !client.Gone() {
		t.Fatalf("a 404/410 reconnect handshake must mark the server provably gone")
	}

	// Injection refuses the dead catalog and records the unavailability.
	req := staleChatRequest(gw)
	if p.injectMCPTools(gw, req.Payload, req) {
		t.Fatalf("a provably-gone server must not serve its stale catalog")
	}
	if _, unavailable := gw.MCPUnavailableReason("memory"); !unavailable {
		t.Fatalf("a provably-gone server must be marked unavailable (error_kind=mcp_unavailable on selection)")
	}
	if entry := gw.MCPServerStatusSnapshot()["memory"]; entry.Status != "failed" {
		t.Fatalf("status = %q, want the runtime hard-drop to mirror startup (failed, not stale/ok)", entry.Status)
	}

	// The next request selecting the server fails closed.
	if herr := p.checkMCPAvailability(gw, staleChatRequest(gw)); herr == nil {
		t.Fatalf("selection after the hard drop must fail with mcp_unavailable")
	}
}

// TestMCPStreamableServerGone pins the gone classification on the STREAMABLE
// transport path: a 410 in any session state classifies as ErrServerGone
// (the runtime drop fires even for a streamable-negotiated client).
func TestMCPStreamableServerGone(t *testing.T) {
	ms := newGoneableMCPServer(t)
	client := mcp.NewClient(mcp.ClientConfig{
		Name:      "nenya-test",
		URL:       ms.srv.URL + "/message",
		Transport: mcp.TransportStreamable,
		Logger:    newTestLogger(),
	})
	if err := client.Initialize(t.Context()); err != nil {
		t.Fatalf("Initialize over the streamable transport: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.RefreshTools(t.Context()); err != nil {
		t.Fatalf("RefreshTools: %v", err)
	}

	gw, _ := staleTestGateway(t, client)
	p := &Proxy{}
	p.StoreGateway(gw)

	ms.setGone()
	if _, err := client.CallTool(t.Context(), "test_tool", map[string]any{"query": "x"}); err == nil {
		t.Fatalf("a call against a removed endpoint must fail")
	}
	if !client.Gone() {
		t.Fatalf("a 410 on the streamable reconnect handshake must mark the server provably gone")
	}
	req := staleChatRequest(gw)
	if p.injectMCPTools(gw, req.Payload, req) {
		t.Fatalf("a provably-gone streamable server must not serve its stale catalog")
	}
	if _, unavailable := gw.MCPUnavailableReason("memory"); !unavailable {
		t.Fatalf("the runtime drop must mark the server unavailable")
	}
}

// Gateway Hardening II (work item c255b375, round 1 review).

// TestMCPOutageStaleStatusCounter pins the closed label set: the per-request
// stale mark counts in nenya_mcp_server_status_total{status="stale"} (round
// 1 [M1]: the counter collapsed it to "other" before the set grew).
func TestMCPOutageStaleStatusCounter(t *testing.T) {
	ms := newTestMCPServer(t)
	client := mcp.NewClient(mcp.ClientConfig{
		Name:   "nenya-test",
		URL:    ms.server.URL + "/sse",
		Logger: newTestLogger(),
	})
	if err := client.Initialize(t.Context()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.RefreshTools(t.Context()); err != nil {
		t.Fatalf("RefreshTools: %v", err)
	}
	gw, metrics := staleTestGateway(t, client)
	p := &Proxy{}
	p.StoreGateway(gw)

	ms.server.CloseClientConnections()
	deadline := time.Now().Add(5 * time.Second)
	for client.Ready() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	req := staleChatRequest(gw)
	if !p.injectMCPTools(gw, req.Payload, req) {
		t.Fatalf("the stale catalog must serve")
	}
	var buf strings.Builder
	metrics.WritePrometheus(&buf)
	if !strings.Contains(buf.String(), `nenya_mcp_server_status_total{server="memory", status="stale"}`) {
		t.Fatalf("the stale status is not counted in the status counter:\n%s", buf.String())
	}
}

// TestMCPStaleSinceLatches pins the transition-only status write: repeated
// stale serves keep the FIRST stale observation's status_since instead of
// churning a fresh timestamp per request.
func TestMCPStaleSinceLatches(t *testing.T) {
	ms := newTestMCPServer(t)
	client := mcp.NewClient(mcp.ClientConfig{
		Name:   "nenya-test",
		URL:    ms.server.URL + "/sse",
		Logger: newTestLogger(),
	})
	if err := client.Initialize(t.Context()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.RefreshTools(t.Context()); err != nil {
		t.Fatalf("RefreshTools: %v", err)
	}
	gw, _ := staleTestGateway(t, client)
	p := &Proxy{}
	p.StoreGateway(gw)

	ms.server.CloseClientConnections()
	deadline := time.Now().Add(5 * time.Second)
	for client.Ready() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	if !p.injectMCPTools(gw, staleChatRequest(gw).Payload, staleChatRequest(gw)) {
		t.Fatalf("first stale serve failed")
	}
	first, seen := gw.MCPServerStatusSnapshot()["memory"]
	if !seen || first.Status != "stale" {
		t.Fatalf("first serve status = %v (seen=%v), want stale", first, seen)
	}
	time.Sleep(20 * time.Millisecond)
	if !p.injectMCPTools(gw, staleChatRequest(gw).Payload, staleChatRequest(gw)) {
		t.Fatalf("second stale serve failed")
	}
	second := gw.MCPServerStatusSnapshot()["memory"]
	if !second.Since.Equal(first.Since) {
		t.Fatalf("status_since churned: first=%v second=%v — the same-status write must keep the first observation", first.Since, second.Since)
	}
}

// TestMCPRecoveryRefreshesCatalog pins the round-1 [M3] fix: a successful
// lazy reconnect REFRESHES the tool list — tools the server dropped leave
// the local catalog and tools it added become visible — and the next
// injection transitions the stale mark back to ok.
func TestMCPRecoveryRefreshesCatalog(t *testing.T) {
	ms := newGoneableMCPServer(t)
	client := mcp.NewClient(mcp.ClientConfig{
		Name:   "nenya-test",
		URL:    ms.srv.URL + "/sse",
		Logger: newTestLogger(),
	})
	if err := client.Initialize(t.Context()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.RefreshTools(t.Context()); err != nil {
		t.Fatalf("RefreshTools: %v", err)
	}

	gw, _ := staleTestGateway(t, client)
	p := &Proxy{}
	p.StoreGateway(gw)

	// Outage → stale serve latches the mark.
	ms.srv.CloseClientConnections()
	deadline := time.Now().Add(5 * time.Second)
	for client.Ready() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !p.injectMCPTools(gw, staleChatRequest(gw).Payload, staleChatRequest(gw)) {
		t.Fatalf("the stale catalog must serve during the outage")
	}
	if entry := gw.MCPServerStatusSnapshot()["memory"]; entry.Status != "stale" {
		t.Fatalf("status = %q, want stale latched during the outage", entry.Status)
	}

	// Recovery: the server comes back (the handler flag resets) with a
	// CHANGED catalog — the old tool dropped, a new one added.
	ms.recovering.Store(true)
	// The transport is broken, so the call first recovers the session (the
	// recovery refreshes the catalog) and the REPLAY then hits the
	// server's unknown-tool error — the dropped tool must fail, proving the
	// refresh raced nothing.
	if _, err := client.CallTool(t.Context(), "test_tool", map[string]any{"query": "x"}); err == nil {
		t.Fatalf("a call for the DROPPED tool must fail against the recovered server")
	}
	if !client.Ready() {
		t.Fatalf("the reconnect must recover the session")
	}
	tools := client.ListTools()
	names := make([]string, 0, len(tools))
	for _, tl := range tools {
		names = append(names, tl.Name)
	}
	if !slices.Contains(names, "replacement_tool") {
		t.Fatalf("the recovered catalog = %v, want the server's refreshed tool list", names)
	}
	if slices.Contains(names, "test_tool") {
		t.Fatalf("the dropped tool %q survived the recovery refresh: %v", "test_tool", names)
	}

	// The next injection transitions the stale mark back to ok.
	req := staleChatRequest(gw)
	if !p.injectMCPTools(gw, req.Payload, req) {
		t.Fatalf("the recovered server must inject again")
	}
	if entry := gw.MCPServerStatusSnapshot()["memory"]; entry.Status != "ok" {
		t.Fatalf("status = %q, want the stale→ok recovery transition", entry.Status)
	}
}

// TestMCPLegacyPostRemovalClassifiedGone pins the round-2 transport-level
// classification: a 404 on the negotiated POST endpoint (handshake alive,
// POST removed) surfaces as the mcp.ErrServerGone classification — the
// discovery path consumes it to hard-drop the server.
func TestMCPLegacyPostRemovalClassifiedGone(t *testing.T) {
	var postRemoved atomic.Bool
	var endpoint atomic.Value // string
	endpoint.Store("")
	mux := http.NewServeMux()
	mux.HandleFunc("/sse", func(w http.ResponseWriter, r *http.Request) {
		flusher, _ := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()
		ep, _ := endpoint.Load().(string)
		if ep == "" {
			return
		}
		endpointJSON, _ := json.Marshal(map[string]string{"endpoint": ep})
		_, _ = w.Write([]byte("data: " + string(endpointJSON) + "\n\n"))
		flusher.Flush()
		<-r.Context().Done()
	})
	mux.HandleFunc("/msg", func(w http.ResponseWriter, r *http.Request) {
		if postRemoved.Load() {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var req mcp.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26","capabilities":{},"serverInfo":{"name":"mock","version":"0"}}}`))
		case "ping":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{}}`))
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	endpoint.Store(srv.URL + "/msg")

	client := mcp.NewClient(mcp.ClientConfig{
		Name:   "nenya-test",
		URL:    srv.URL + "/sse",
		Logger: newTestLogger(),
	})
	if err := client.Initialize(t.Context()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	postRemoved.Store(true)
	if err := client.Ping(t.Context()); err == nil {
		t.Fatalf("a ping POST against the removed endpoint must fail")
	} else if !strings.Contains(err.Error(), "removed") {
		t.Fatalf("err = %v, want the mcp.ErrServerGone classification", err)
	}
}

// TestMCPStaleServeNotCountedWithoutGrant pins the round-2 [L] reorder: the
// stale marks sit after the grant filter, so a key that grants none of the
// stale server's tools neither injects nor counts a stale serve.
func TestMCPStaleServeNotCountedWithoutGrant(t *testing.T) {
	ms := newTestMCPServer(t)
	client := mcp.NewClient(mcp.ClientConfig{
		Name:   "nenya-test",
		URL:    ms.server.URL + "/sse",
		Logger: newTestLogger(),
	})
	if err := client.Initialize(t.Context()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.RefreshTools(t.Context()); err != nil {
		t.Fatalf("RefreshTools: %v", err)
	}
	gw, metrics := staleTestGateway(t, client)
	p := &Proxy{}
	p.StoreGateway(gw)

	ms.server.CloseClientConnections()
	deadline := time.Now().Add(5 * time.Second)
	for client.Ready() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	// A key whose allowed_tools grant covers a DIFFERENT server only.
	req := staleChatRequest(gw)
	req.APIKey = &config.ApiKey{
		Name:         "other-server-key",
		Token:        "other-server-key-1234567890",
		Roles:        []string{"user"},
		Enabled:      true,
		AllowedTools: []string{"other__tool"},
	}
	if p.injectMCPTools(gw, req.Payload, req) {
		t.Fatalf("a key with no grant for the server must inject nothing")
	}
	var buf strings.Builder
	metrics.WritePrometheus(&buf)
	// The series HELP/TYPE headers always render; the assertion is on the
	// labeled SAMPLE (no entry may exist for a grant-excluded request).
	if strings.Contains(buf.String(), `nenya_mcp_stale_catalog_serves_total{server="memory"}`) {
		t.Fatalf("a grant-excluded request must not count a stale serve:\n%s", buf.String())
	}
}

// TestMCPRetryFlipDoesNotClearStale pins the generation gate's BLOCKING
// side: a ready client whose recovery generation EQUALS the one latched at
// stale-mark time (keepalive-ping readiness without a real reconnect) must
// not transition the stale mark to ok.
func TestMCPRetryFlipDoesNotClearStale(t *testing.T) {
	ms := newTestMCPServer(t)
	client := mcp.NewClient(mcp.ClientConfig{
		Name:   "nenya-test",
		URL:    ms.server.URL + "/sse",
		Logger: newTestLogger(),
	})
	if err := client.Initialize(t.Context()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.RefreshTools(t.Context()); err != nil {
		t.Fatalf("RefreshTools: %v", err)
	}
	gw, _ := staleTestGateway(t, client)
	p := &Proxy{}
	p.StoreGateway(gw)

	// Instrumentation: latch the stale mark at the client's CURRENT
	// generation (the keepalive-flip state — ready without recovery).
	if !client.Ready() {
		t.Fatalf("fixture setup: the client must be ready")
	}
	gw.MarkMCPServerStale("memory", client.RecoveryGeneration())

	if !p.injectMCPTools(gw, staleChatRequest(gw).Payload, staleChatRequest(gw)) {
		t.Fatalf("the stale catalog serves regardless")
	}
	if entry, seen := gw.MCPServerStatus("memory"); !seen || entry.Status != "stale" {
		t.Fatalf("status = %+v (seen=%v), want stale to persist (a readiness flip without a generation bump must not re-mask ok)", entry, seen)
	}
}

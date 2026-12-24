package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nenya/internal/netutil"
	"github.com/nenya/internal/testutil"
)

func newTestLogger() *slog.Logger {
	return testutil.NewTestLogger()
}

type mockMCPServer struct {
	t       *testing.T
	mu      sync.Mutex
	tools   []Tool
	handles map[string]func(map[string]any) *CallToolResult

	// sseConnects counts SSE stream establishments (initial + recoveries).
	sseConnects int
	// brokenSession rejects tools/call POSTs at the HTTP layer until the
	// next "initialize" handshake completes (session-expiry simulation:
	// a server restart issues a fresh session).
	brokenSession bool
	// requireBearer, when set, refuses EVERY MCP HTTP request whose
	// Authorization header is not exactly this bearer with 401 — the
	// stale-credential simulation for the refresh-retry pins (409).
	requireBearer string
	// breakInitialize rejects "initialize" handshakes with 500 until
	// cleared — a NON-auth server failure for the refresh-gate pin.
	breakInitialize bool

	postMux *http.ServeMux
	server  *httptest.Server
}

// ConnectCount reports how many SSE sessions the server has served.
func (ms *mockMCPServer) ConnectCount() int {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return ms.sseConnects
}

// BreakToolCalls makes tools/call POSTs fail at the HTTP layer until the
// next initialize handshake completes, simulating an expired session.
func (ms *mockMCPServer) BreakToolCalls() {
	ms.mu.Lock()
	ms.brokenSession = true
	ms.mu.Unlock()
}

// rejectUnauthorized, when the bearer gate is armed, refuses every MCP
// HTTP request whose Authorization header is not exactly the required
// bearer — the stale-credential simulation for the refresh-retry pins
// (409). Checked FIRST so a rejected connect never counts as served.
func (ms *mockMCPServer) rejectUnauthorized(w http.ResponseWriter, r *http.Request) bool {
	ms.mu.Lock()
	required := ms.requireBearer
	ms.mu.Unlock()
	if required == "" || r.Header.Get("Authorization") == required {
		return false
	}
	http.Error(w, "stale bearer", http.StatusUnauthorized)
	return true
}

// RequireBearer arms the bearer gate at exactly this Authorization
// header value; "" disarms it (the default).
func (ms *mockMCPServer) RequireBearer(bearer string) {
	ms.mu.Lock()
	ms.requireBearer = bearer
	ms.mu.Unlock()
}

// BreakInitialize makes initialize handshakes fail with 500 — a NON-auth
// server failure — until RepairInitialize clears it.
func (ms *mockMCPServer) BreakInitialize() {
	ms.mu.Lock()
	ms.breakInitialize = true
	ms.mu.Unlock()
}

// RepairInitialize clears the non-auth initialize failure.
func (ms *mockMCPServer) RepairInitialize() {
	ms.mu.Lock()
	ms.breakInitialize = false
	ms.mu.Unlock()
}

func newMockMCPServer(t *testing.T) *mockMCPServer {
	t.Helper()
	ms := &mockMCPServer{
		t:       t,
		handles: make(map[string]func(map[string]any) *CallToolResult),
		tools: []Tool{
			{
				Name:        "test_tool",
				Description: "A test tool",
				InputSchema: InputSchema{
					Type: "object",
					Properties: map[string]any{
						"query": map[string]any{"type": "string", "description": "search query"},
						"limit": map[string]any{"type": "integer", "description": "max results"},
					},
					Required: []string{"query"},
				},
			},
			{
				Name:        "status_tool",
				Description: "Returns status",
				InputSchema: InputSchema{Type: "object", Properties: map[string]any{}},
			},
		},
	}

	ms.handles["test_tool"] = func(args map[string]any) *CallToolResult {
		query, _ := args["query"].(string)
		return &CallToolResult{
			Content: []ContentBlock{{Type: "text", Text: fmt.Sprintf("result for: %s", query)}},
		}
	}
	ms.handles["status_tool"] = func(args map[string]any) *CallToolResult {
		return &CallToolResult{
			Content: []ContentBlock{{Type: "text", Text: "all systems operational"}},
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/sse", ms.handleSSE)
	mux.HandleFunc("/message", ms.handleMessage)
	ms.postMux = mux

	ms.server = httptest.NewServer(ms.postMux)
	t.Cleanup(func() { ms.server.Close() })

	return ms
}

func (ms *mockMCPServer) handleSSE(w http.ResponseWriter, r *http.Request) {
	if ms.rejectUnauthorized(w, r) {
		return
	}
	ms.mu.Lock()
	ms.sseConnects++
	ms.mu.Unlock()

	flusher, ok := w.(http.Flusher)
	if !ok {
		// Errorf, not Fatalf: handlers run on non-test goroutines.
		ms.t.Error("mock server: response writer not a flusher")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	endpointURL := ms.server.URL + "/message"
	endpointJSON, _ := json.Marshal(map[string]string{"endpoint": endpointURL})
	_, _ = fmt.Fprintf(w, "data: %s\n\n", endpointJSON)
	flusher.Flush()

	<-r.Context().Done()
}

func (ms *mockMCPServer) handleMessage(w http.ResponseWriter, r *http.Request) {
	if ms.rejectUnauthorized(w, r) {
		return
	}
	var req Request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON-RPC", http.StatusBadRequest)
		return
	}

	switch req.Method {
	case "initialize":
		ms.mu.Lock()
		broken := ms.breakInitialize
		if !broken {
			// A fresh handshake means the server restarted with a new
			// session: tool calls work again (clears the expiry
			// simulation).
			ms.brokenSession = false
		}
		ms.mu.Unlock()
		if broken {
			http.Error(w, "initialize exploded", http.StatusInternalServerError)
			return
		}

		result := InitializeResult{
			ProtocolVersion: "2025-03-26",
			Capabilities:    ServerCapabilities{Tools: &ToolsCapability{}},
			ServerInfo:      ImplementationInfo{Name: "mock-mcp", Version: "0.1.0"},
		}
		ms.writeRPCResponse(w, req.ID, result)

	case "ping":
		ms.writeRPCResponse(w, req.ID, map[string]string{"status": "ok"})

	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
		_, _ = fmt.Fprint(w, "{}")

	case "tools/list":
		ms.mu.Lock()
		tools := ms.tools
		ms.mu.Unlock()
		ms.writeRPCResponse(w, req.ID, ListToolsResult{Tools: tools})

	case "tools/call":
		ms.mu.Lock()
		if ms.brokenSession {
			ms.mu.Unlock()
			// Session-expiry simulation: reject at the HTTP layer so the
			// transport treats the session as broken.
			http.Error(w, "session expired", http.StatusNotFound)
			return
		}
		ms.mu.Unlock()

		var params CallToolParams
		paramsBytes, _ := json.Marshal(req.Params)
		if err := json.Unmarshal(paramsBytes, &params); err != nil {
			ms.writeRPCError(w, req.ID, ErrCodeInvalidParams, "invalid params")
			return
		}

		ms.mu.Lock()
		handler, ok := ms.handles[params.Name]
		ms.mu.Unlock()

		if !ok {
			ms.writeRPCError(w, req.ID, ErrCodeMethodNotFound, "unknown tool: "+params.Name)
			return
		}

		result := handler(params.Arguments)
		ms.writeRPCResponse(w, req.ID, result)

	default:
		ms.writeRPCError(w, req.ID, ErrCodeMethodNotFound, "unknown method: "+req.Method)
	}
}

func (ms *mockMCPServer) writeRPCResponse(w http.ResponseWriter, id any, result any) {
	resp := Response{
		JSONRPC: JSONRPCVersion2,
		ID:      id,
		Result:  result,
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		ms.t.Errorf("failed to encode response: %v", err)
	}
}

func (ms *mockMCPServer) writeRPCError(w http.ResponseWriter, id any, code int, message string) {
	resp := Response{
		JSONRPC: JSONRPCVersion2,
		ID:      id,
		Error:   &Error{Code: code, Message: message},
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		ms.t.Errorf("failed to encode response: %v", err)
	}
}

func TestHTTPTransport_Connect(t *testing.T) {
	mock := newMockMCPServer(t)

	transport := NewHTTPTransport(TransportConfig{
		URL:    mock.server.URL + "/sse",
		Logger: newTestLogger(),
	})

	err := transport.Connect(t.Context())
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}

	if !transport.Ready() {
		t.Fatal("expected transport to be ready after Connect")
	}

	expected := mock.server.URL + "/message"
	if got := transport.SessionEndpoint(); got != expected {
		t.Fatalf("SessionEndpoint = %q, want %q", got, expected)
	}

	_ = transport.Close()
}

func TestHTTPTransport_Connect_InvalidURL(t *testing.T) {
	transport := NewHTTPTransport(TransportConfig{
		URL:    "://invalid-url",
		Logger: newTestLogger(),
	})

	err := transport.Connect(t.Context())
	if err == nil {
		t.Fatal("expected error for invalid URL")
	}
}

func TestHTTPTransport_Connect_ServerUnavailable(t *testing.T) {
	transport := NewHTTPTransport(TransportConfig{
		URL:            "http://127.0.0.1:1/sse",
		ConnectTimeout: 1 * time.Second,
		Logger:         newTestLogger(),
	})

	err := transport.Connect(t.Context())
	if err == nil {
		t.Fatal("expected error for unavailable server")
	}
}

func TestHTTPTransport_Close(t *testing.T) {
	mock := newMockMCPServer(t)

	transport := NewHTTPTransport(TransportConfig{
		URL:    mock.server.URL + "/sse",
		Logger: newTestLogger(),
	})

	if err := transport.Connect(t.Context()); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}

	_ = transport.Close()

	if transport.Ready() {
		t.Fatal("expected transport to not be ready after Close")
	}
}

func TestHTTPTransport_Close_Idempotent(t *testing.T) {
	mock := newMockMCPServer(t)

	transport := NewHTTPTransport(TransportConfig{
		URL:    mock.server.URL + "/sse",
		Logger: newTestLogger(),
	})

	if err := transport.Connect(t.Context()); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}

	_ = transport.Close()
	_ = transport.Close()

	if transport.Ready() {
		t.Fatal("expected transport to not be ready after double Close")
	}
}

func TestHTTPTransport_SendRequest_Initialize(t *testing.T) {
	mock := newMockMCPServer(t)

	transport := NewHTTPTransport(TransportConfig{
		URL:    mock.server.URL + "/sse",
		Logger: newTestLogger(),
	})

	if err := transport.Connect(t.Context()); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer func() { _ = transport.Close() }()

	params := InitializeParams{
		ProtocolVersion: "2025-03-26",
		Capabilities:    ClientCapabilities{},
		ClientInfo:      ImplementationInfo{Name: "nenya-test", Version: "0.0.1"},
	}

	resp, err := transport.SendRequest(t.Context(), "initialize", params)
	if err != nil {
		t.Fatalf("SendRequest failed: %v", err)
	}

	resultMap, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T", resp.Result)
	}

	if serverInfo, ok := resultMap["serverInfo"].(map[string]any); ok {
		if name, _ := serverInfo["name"].(string); name != "mock-mcp" {
			t.Fatalf("serverInfo.name = %q, want %q", name, "mock-mcp")
		}
	}
}

func TestHTTPTransport_SendRequest_ToolsList(t *testing.T) {
	mock := newMockMCPServer(t)

	transport := NewHTTPTransport(TransportConfig{
		URL:    mock.server.URL + "/sse",
		Logger: newTestLogger(),
	})

	if err := transport.Connect(t.Context()); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer func() { _ = transport.Close() }()

	resp, err := transport.SendRequest(t.Context(), "tools/list", nil)
	if err != nil {
		t.Fatalf("SendRequest failed: %v", err)
	}

	resultMap, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T", resp.Result)
	}

	toolsRaw, ok := resultMap["tools"].([]any)
	if !ok {
		t.Fatal("expected tools array in result")
	}
	if len(toolsRaw) != 2 {
		t.Fatalf("expected 2 tools, got %d", len(toolsRaw))
	}
}

func TestHTTPTransport_SendRequest_ToolCall(t *testing.T) {
	mock := newMockMCPServer(t)

	transport := NewHTTPTransport(TransportConfig{
		URL:    mock.server.URL + "/sse",
		Logger: newTestLogger(),
	})

	if err := transport.Connect(t.Context()); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer func() { _ = transport.Close() }()

	params := CallToolParams{
		Name:      "test_tool",
		Arguments: map[string]any{"query": "hello world"},
	}

	resp, err := transport.SendRequest(t.Context(), "tools/call", params)
	if err != nil {
		t.Fatalf("SendRequest failed: %v", err)
	}

	resultMap, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T", resp.Result)
	}

	content, ok := resultMap["content"].([]any)
	if !ok {
		t.Fatal("expected content array in result")
	}
	if len(content) != 1 {
		t.Fatalf("expected 1 content block, got %d", len(content))
	}

	block, ok := content[0].(map[string]any)
	if !ok {
		t.Fatal("expected content block to be a map")
	}
	if text, _ := block["text"].(string); text != "result for: hello world" {
		t.Fatalf("text = %q, want %q", text, "result for: hello world")
	}
}

func TestHTTPTransport_SendRequest_ErrorResponse(t *testing.T) {
	mock := newMockMCPServer(t)

	transport := NewHTTPTransport(TransportConfig{
		URL:    mock.server.URL + "/sse",
		Logger: newTestLogger(),
	})

	if err := transport.Connect(t.Context()); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer func() { _ = transport.Close() }()

	params := CallToolParams{
		Name: "nonexistent_tool",
	}

	resp, err := transport.SendRequest(t.Context(), "tools/call", params)
	if err == nil {
		t.Fatal("expected error for unknown tool")
	}
	if resp != nil && resp.Error == nil {
		t.Fatal("expected error object in response")
	}
	if resp != nil && resp.Error.Code != ErrCodeMethodNotFound {
		t.Fatalf("error code = %d, want %d", resp.Error.Code, ErrCodeMethodNotFound)
	}
}

func TestHTTPTransport_SendRequest_NotConnected(t *testing.T) {
	transport := NewHTTPTransport(TransportConfig{
		URL:    "http://127.0.0.1:1/sse",
		Logger: newTestLogger(),
	})

	_, err := transport.SendRequest(t.Context(), "ping", nil)
	if err != ErrTransportNotReady {
		t.Fatalf("expected ErrTransportNotReady, got %v", err)
	}
}

func TestHTTPTransport_SendRequest_AfterClose(t *testing.T) {
	mock := newMockMCPServer(t)

	transport := NewHTTPTransport(TransportConfig{
		URL:    mock.server.URL + "/sse",
		Logger: newTestLogger(),
	})

	if err := transport.Connect(t.Context()); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	_ = transport.Close()

	_, err := transport.SendRequest(t.Context(), "ping", nil)
	if err != ErrTransportClosed {
		t.Fatalf("expected ErrTransportClosed, got %v", err)
	}
}

func TestHTTPTransport_SendNotification(t *testing.T) {
	mock := newMockMCPServer(t)

	transport := NewHTTPTransport(TransportConfig{
		URL:    mock.server.URL + "/sse",
		Logger: newTestLogger(),
	})

	if err := transport.Connect(t.Context()); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer func() { _ = transport.Close() }()

	err := transport.SendNotification(t.Context(), "notifications/initialized", nil)
	if err != nil {
		t.Fatalf("SendNotification failed: %v", err)
	}
}

func TestHTTPTransport_SendNotification_NotConnected(t *testing.T) {
	transport := NewHTTPTransport(TransportConfig{
		URL:    "http://127.0.0.1:1/sse",
		Logger: newTestLogger(),
	})

	err := transport.SendNotification(t.Context(), "notifications/initialized", nil)
	if err != ErrTransportNotReady {
		t.Fatalf("expected ErrTransportNotReady, got %v", err)
	}
}

func TestHTTPTransport_Defaults(t *testing.T) {
	cfg := TransportConfig{URL: "http://localhost/sse"}
	cfg.setDefaults()

	if cfg.Logger == nil {
		t.Fatal("Logger = nil, want a discard default")
	}
	if cfg.ConnectTimeout != 10*time.Second {
		t.Fatalf("ConnectTimeout = %v, want 10s", cfg.ConnectTimeout)
	}
	if cfg.RequestTimeout != 30*time.Second {
		t.Fatalf("RequestTimeout = %v, want 30s", cfg.RequestTimeout)
	}
	if cfg.IdleTimeout != 60*time.Second {
		t.Fatalf("IdleTimeout = %v, want 60s", cfg.IdleTimeout)
	}
}

func TestHTTPTransport_HeadersPassed(t *testing.T) {
	mock := newMockMCPServer(t)

	transport := NewHTTPTransport(TransportConfig{
		URL:    mock.server.URL + "/sse",
		Logger: newTestLogger(),
		Headers: map[string]string{
			"X-Custom-Auth": "[REDACTED]",
			"X-Request-Id":  "req-123",
		},
	})

	if err := transport.Connect(t.Context()); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer func() { _ = transport.Close() }()

	resp, err := transport.SendRequest(t.Context(), "ping", nil)
	if err != nil {
		t.Fatalf("SendRequest failed: %v", err)
	}

	resultMap, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T", resp.Result)
	}
	if status, _ := resultMap["status"].(string); status != "ok" {
		t.Fatalf("status = %q, want %q", status, "ok")
	}
}

type proxyMockMCPServer struct {
	t      *testing.T
	sseCh  chan sseOutgoing
	server *httptest.Server
}

type sseOutgoing struct {
	data string
}

func newProxyMockMCPServer(t *testing.T) *proxyMockMCPServer {
	t.Helper()
	pm := &proxyMockMCPServer{
		t:     t,
		sseCh: make(chan sseOutgoing, 64),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/sse", pm.handleSSE)
	mux.HandleFunc("/message", pm.handleMessage)
	pm.server = httptest.NewServer(mux)
	t.Cleanup(func() { pm.server.Close() })

	return pm
}

func (pm *proxyMockMCPServer) handleSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		// Errorf, not Fatalf: handlers run on non-test goroutines.
		pm.t.Error("proxy mock: response writer not a flusher")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	endpointURL := pm.server.URL + "/message"
	_, _ = fmt.Fprintf(w, "event: endpoint\ndata: %s\n\n", endpointURL)
	flusher.Flush()

	for {
		select {
		case <-r.Context().Done():
			return
		case msg := <-pm.sseCh:
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", msg.data)
			flusher.Flush()
		}
	}
}

func (pm *proxyMockMCPServer) handleMessage(w http.ResponseWriter, r *http.Request) {
	var req Request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON-RPC", http.StatusBadRequest)
		return
	}

	switch req.Method {
	case "initialize":
		result := InitializeResult{
			ProtocolVersion: "2025-03-26",
			Capabilities:    ServerCapabilities{Tools: &ToolsCapability{}},
			ServerInfo:      ImplementationInfo{Name: "proxy-mock", Version: "0.1.0"},
		}
		resp := Response{JSONRPC: JSONRPCVersion2, ID: req.ID, Result: result}
		respBytes, _ := json.Marshal(resp)
		pm.sseCh <- sseOutgoing{data: string(respBytes)}

	case "tools/list":
		resp := Response{
			JSONRPC: JSONRPCVersion2,
			ID:      req.ID,
			Result: ListToolsResult{Tools: []Tool{
				{
					Name:        "proxy_tool",
					Description: "A proxy tool",
					InputSchema: InputSchema{Type: "object", Properties: map[string]any{
						"query": map[string]any{"type": "string"},
					}},
				},
			}},
		}
		respBytes, _ := json.Marshal(resp)
		pm.sseCh <- sseOutgoing{data: string(respBytes)}

	case "tools/call":
		var params CallToolParams
		paramsBytes, _ := json.Marshal(req.Params)
		if err := json.Unmarshal(paramsBytes, &params); err != nil {
			pm.t.Errorf("failed to unmarshal params: %v", err)
			return
		}
		resp := Response{
			JSONRPC: JSONRPCVersion2,
			ID:      req.ID,
			Result: &CallToolResult{
				Content: []ContentBlock{{Type: "text", Text: fmt.Sprintf("proxy result for: %s", params.Name)}},
			},
		}
		respBytes, _ := json.Marshal(resp)
		pm.sseCh <- sseOutgoing{data: string(respBytes)}

	case "ping":
		resp := Response{JSONRPC: JSONRPCVersion2, ID: req.ID, Result: map[string]string{"status": "ok"}}
		respBytes, _ := json.Marshal(resp)
		pm.sseCh <- sseOutgoing{data: string(respBytes)}

	case "notifications/initialized":
	default:
		resp := Response{
			JSONRPC: JSONRPCVersion2,
			ID:      req.ID,
			Error:   &Error{Code: ErrCodeMethodNotFound, Message: "unknown method"},
		}
		respBytes, _ := json.Marshal(resp)
		pm.sseCh <- sseOutgoing{data: string(respBytes)}
	}

	w.WriteHeader(http.StatusAccepted)
	_, _ = fmt.Fprint(w, "Accepted")
}

func TestHTTPTransport_ProxyMode_Initialize(t *testing.T) {
	proxy := newProxyMockMCPServer(t)

	transport := NewHTTPTransport(TransportConfig{
		URL:    proxy.server.URL + "/sse",
		Logger: newTestLogger(),
	})

	if err := transport.Connect(t.Context()); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer func() { _ = transport.Close() }()

	params := InitializeParams{
		ProtocolVersion: "2025-03-26",
		Capabilities:    ClientCapabilities{},
		ClientInfo:      ImplementationInfo{Name: "nenya-test", Version: "0.0.1"},
	}

	resp, err := transport.SendRequest(t.Context(), "initialize", params)
	if err != nil {
		t.Fatalf("SendRequest failed: %v", err)
	}

	resultMap, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T", resp.Result)
	}

	if serverInfo, ok := resultMap["serverInfo"].(map[string]any); ok {
		if name, _ := serverInfo["name"].(string); name != "proxy-mock" {
			t.Fatalf("serverInfo.name = %q, want %q", name, "proxy-mock")
		}
	}
}

func TestHTTPTransport_ProxyMode_ToolsList(t *testing.T) {
	proxy := newProxyMockMCPServer(t)

	transport := NewHTTPTransport(TransportConfig{
		URL:    proxy.server.URL + "/sse",
		Logger: newTestLogger(),
	})

	if err := transport.Connect(t.Context()); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer func() { _ = transport.Close() }()

	resp, err := transport.SendRequest(t.Context(), "tools/list", nil)
	if err != nil {
		t.Fatalf("SendRequest failed: %v", err)
	}

	resultMap, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T", resp.Result)
	}

	toolsRaw, ok := resultMap["tools"].([]any)
	if !ok {
		t.Fatal("expected tools array in result")
	}
	if len(toolsRaw) != 1 {
		t.Fatalf("expected 1 tool, got %d", len(toolsRaw))
	}
}

func TestHTTPTransport_ProxyMode_ToolCall(t *testing.T) {
	proxy := newProxyMockMCPServer(t)

	transport := NewHTTPTransport(TransportConfig{
		URL:    proxy.server.URL + "/sse",
		Logger: newTestLogger(),
	})

	if err := transport.Connect(t.Context()); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer func() { _ = transport.Close() }()

	params := CallToolParams{
		Name:      "proxy_tool",
		Arguments: map[string]any{"query": "test"},
	}

	resp, err := transport.SendRequest(t.Context(), "tools/call", params)
	if err != nil {
		t.Fatalf("SendRequest failed: %v", err)
	}

	if resp.Error != nil {
		t.Fatalf("unexpected error: %v", resp.Error)
	}

	resultMap, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T", resp.Result)
	}

	content, ok := resultMap["content"].([]any)
	if !ok {
		t.Fatal("expected content array in result")
	}
	if len(content) != 1 {
		t.Fatalf("expected 1 content block, got %d", len(content))
	}
}

func TestHTTPTransport_ProxyMode_Ping(t *testing.T) {
	proxy := newProxyMockMCPServer(t)

	transport := NewHTTPTransport(TransportConfig{
		URL:    proxy.server.URL + "/sse",
		Logger: newTestLogger(),
	})

	if err := transport.Connect(t.Context()); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer func() { _ = transport.Close() }()

	resp, err := transport.SendRequest(t.Context(), "ping", nil)
	if err != nil {
		t.Fatalf("SendRequest failed: %v", err)
	}

	resultMap, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T", resp.Result)
	}
	if status, _ := resultMap["status"].(string); status != "ok" {
		t.Fatalf("status = %q, want %q", status, "ok")
	}
}

// TestHTTPTransport_Connect_AuthRejected pins the NENYA-183 classification: a
// server refusing the configured credential (401/403) is reported as
// ErrAuthRejected so the gateway can fail closed instead of silently serving
// without the server's tools.
func TestHTTPTransport_Connect_AuthRejected(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
			}))
			defer server.Close()

			transport := NewHTTPTransport(TransportConfig{
				URL:            server.URL + "/sse",
				ConnectTimeout: 2 * time.Second,
				Logger:         newTestLogger(),
			})
			err := transport.Connect(t.Context())
			if err == nil {
				t.Fatal("expected an error for a refused credential")
			}
			if !errors.Is(err, ErrAuthRejected) {
				t.Fatalf("expected ErrAuthRejected, got %v", err)
			}
		})
	}
}

// TestHTTPTransport_Connect_RefusesCrossOriginRedirect pins the redirect
// policy: the configured credential is re-sent on every hop, so a redirect to
// a different origin must be refused rather than followed (NENYA-183). The
// refusal surfaces as a failed connect (the client retries the refused hop
// until the connect timeout), so the assertion is that the redirect TARGET
// never received the credential.
func TestHTTPTransport_Connect_RefusesCrossOriginRedirect(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/sse", http.StatusFound)
	}))
	defer redirector.Close()

	transport := NewHTTPTransport(TransportConfig{
		URL:            redirector.URL + "/sse",
		ConnectTimeout: 500 * time.Millisecond,
		Logger:         newTestLogger(),
	})
	if err := transport.Connect(t.Context()); err == nil {
		t.Fatal("expected the cross-origin redirect to be refused")
	}
	if hits := targetHits.Load(); hits != 0 {
		t.Fatalf("the redirect target received %d requests; the credential must never leave the configured origin", hits)
	}
}

// TestHTTPTransport_Connect_RefusesRedirectChainCap pins the hop cap: a server
// that keeps redirecting to itself is refused rather than followed
// indefinitely (NENYA-183).
func TestHTTPTransport_Connect_RefusesRedirectChainCap(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Redirect(w, r, r.URL.Path, http.StatusFound)
	}))
	defer server.Close()

	transport := NewHTTPTransport(TransportConfig{
		URL:            server.URL + "/sse",
		ConnectTimeout: 500 * time.Millisecond,
		Logger:         newTestLogger(),
	})
	if err := transport.Connect(t.Context()); err == nil {
		t.Fatal("expected the redirect chain to be refused")
	}
	// Each attempt may follow at most netutil.DefaultMaxRedirects hops;
	// allow one extra request for the hop that trips the cap.
	if got := hits.Load(); got > netutil.DefaultMaxRedirects+1 {
		t.Fatalf("redirect chain followed %d times; the policy caps the hops at %d", got, netutil.DefaultMaxRedirects)
	}
}
